package api

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chuccp/win-sshpass/internal/config"
	"github.com/chuccp/win-sshpass/internal/connect"
	"github.com/chuccp/win-sshpass/internal/copycmd"
	"github.com/chuccp/win-sshpass/internal/forward"
	"github.com/chuccp/win-sshpass/internal/rzsz"
	"github.com/chuccp/win-sshpass/internal/session"
	"github.com/chuccp/win-sshpass/internal/transfer"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Client is a connected SSH client. It owns a single underlying *ssh.Client
// connection and exposes high-level operations (Exec, Shell, SFTP) configured
// through Options. A Client must be closed with Close when no longer needed.
type Client struct {
	config    *config.Config
	sshClient *ssh.Client

	stdin    io.Reader
	stdout   io.Writer
	stderr   io.Writer
	logger   *slog.Logger
	progress ProgressFunc
	selector FileSelector
	signal   bool
	resume   bool

	// operation-timeout machinery
	resetTimeout func()
	stopTimer    func()
	timedOut     atomic.Bool

	// interrupt-handler cleanup (nil unless WithSignalHandler is used)
	stopSignal func()

	forwardersMu sync.Mutex
	forwarders   []*forward.Forwarder

	// agent-forwarding connection (nil unless AgentForward is enabled)
	agentConn io.Closer

	closeOnce sync.Once
	closeErr  error
}

// NewClient establishes an SSH connection using config and returns a Client
// ready to execute commands, start a shell, or transfer files. Optional
// configuration is applied through opts (see WithStdin, WithStdout,
// WithProgress, WithSignalHandler, etc.).
//
// If config.Timeout > 0, an operation timer is armed that closes the
// underlying connection when the deadline elapses; subsequent Exec/Shell/SFTP
// calls will return an error and TimedOut will report true.
func NewClient(cfg *config.Config, opts ...Option) (*Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}

	c := &Client{
		config: cfg,
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		// progress and selector default to nil: no progress reporting, and
		// rz/sz falls back to a stdin prompt. CLI/embedders inject UI via opts.
	}
	for _, opt := range opts {
		opt(c)
	}

	// Default logger: text-format on the configured stderr stream. This
	// preserves backward behavior (retry/timeout messages on stderr) while
	// allowing embedders to inject a structured logger via WithLogger.
	if c.logger == nil {
		c.logger = slog.New(slog.NewTextHandler(c.stderr, nil))
	}

	var connectDeadline time.Time
	if cfg.Timeout > 0 {
		connectDeadline = time.Now().Add(time.Duration(cfg.Timeout) * time.Second)
	}
	sshClient, err := connect.DialWithLoggerDeadline(cfg, c.logger, connectDeadline)
	if err != nil {
		return nil, err
	}
	c.sshClient = sshClient

	// set up ssh-agent forwarding if requested
	if cfg.AgentForward {
		if conn, err := connect.SetupAgentForwarding(sshClient, c.logger); err == nil {
			c.agentConn = conn
		} else {
			c.logger.Info("ssh-agent forwarding unavailable", "err", err)
		}
	}

	// set up operation timeout (timer resets on each data transfer; closes the
	// connection when it fires).
	timeoutDuration := time.Duration(cfg.Timeout) * time.Second
	if !connectDeadline.IsZero() {
		timeoutDuration = time.Until(connectDeadline)
		if timeoutDuration <= 0 {
			sshClient.Close()
			return nil, fmt.Errorf("operation timed out during connection setup")
		}
	}
	c.resetTimeout, c.stopTimer = setupOperationTimeoutDuration(c.logger, func() {
		c.timedOut.Store(true)
		c.sshClient.Close()
	}, timeoutDuration)

	if c.signal {
		// Register an interrupt handler that closes the connection so the main
		// goroutine unblocks. The returned stop function is invoked by Close to
		// unregister the handler and release the goroutine, preventing leaks in
		// long-running processes that create many clients.
		c.stopSignal = onInterrupt(func() { c.sshClient.Close() })
	}

	return c, nil
}

// Config returns the Config the client was created with.
func (c *Client) Config() *config.Config { return c.config }

// SSHClient returns the underlying *ssh.Client for advanced use. Callers must
// not close it; use Client.Close instead.
func (c *Client) SSHClient() *ssh.Client { return c.sshClient }

// Exec runs a single command on the remote host, streaming I/O through the
// client's configured stdin/stdout/stderr. It returns the command's error, if
// any.
//
// When Config.Background is set (--bg) the command is started detached from the
// session and Exec returns as soon as the remote shell has launched it; such a
// command must redirect its own output to a log if it needs one.
func (c *Client) Exec(cmd string) error {
	if c.config.Background {
		cmd = session.BackgroundCommand(cmd)
	}
	return session.RunCommand(c.sshClient, cmd, session.CommandOptions{
		Stdin:          c.stdin,
		Stdout:         c.stdout,
		Stderr:         c.stderr,
		AgentForwarded: c.agentConn != nil,
	})
}

// ExecCapture runs a command on the remote host and captures stdout and stderr
// into strings instead of streaming them. It is designed for programmatic
// consumption (e.g. JSON output mode) where the caller needs the full output
// before deciding how to present it.
//
// Return values:
//   - stdout: the captured standard output of the command.
//   - stderr: the captured standard error of the command.
//   - exitCode: 0 on success, the remote exit status on non-zero exit, or -1
//     if the session could not be created or the command failed to start.
//   - err: nil for normal exits (including non-zero exit codes); non-nil only
//     for session-creation or connection-level failures.
func (c *Client) ExecCapture(cmd string) (stdout, stderr string, exitCode int, err error) {
	if c.config.Background {
		cmd = session.BackgroundCommand(cmd)
	}
	return session.Capture(c.sshClient, cmd, c.agentConn != nil)
}

// ExecCaptureLimit is ExecCapture with a per-stream memory cap. The trailing
// booleans report whether stdout/stderr exceeded maxBytes.
func (c *Client) ExecCaptureLimit(cmd string, maxBytes int64) (stdout, stderr string, exitCode int, err error, stdoutTruncated, stderrTruncated bool) {
	if c.config.Background {
		cmd = session.BackgroundCommand(cmd)
	}
	return session.CaptureLimit(c.sshClient, cmd, c.agentConn != nil, maxBytes)
}

// Shell starts an interactive remote shell with PTY and terminal-resize
// support. When stdin is a terminal, rz/sz commands not installed on the
// server fall back to SFTP-based transfer via the configured FileSelector.
func (c *Client) Shell() error {
	sh, err := session.NewShell(c.sshClient, session.ShellOptions{
		Stdin:          c.stdin,
		Stdout:         c.stdout,
		Stderr:         c.stderr,
		AgentForwarded: c.agentConn != nil,
	})
	if err != nil {
		return err
	}

	terminal, oldState := sh.Terminal()
	if terminal == nil {
		return sh.Run()
	}

	raw, err := sftp.NewClient(c.sshClient)
	if err != nil {
		return sh.Run()
	}
	files := transfer.New(raw, c.resetTimeout, c.progress, false)
	defer files.Close()

	monitor := rzsz.New(terminal, files, oldState, c.selector, c.stdout, c.stderr, c.logger)
	sh.SetInput(monitor.WrapInput(terminal))
	sh.SetOutput(monitor.WrapOutput(c.stdout))
	return sh.Run()
}

// SFTP opens an SFTP sub-channel over the client's SSH connection and returns
// an *transfer.Client for file uploads/downloads. The returned transfer.Client must be
// closed when done; closing it does not close the underlying SSH connection.
func (c *Client) SFTP() (*transfer.Client, error) {
	return c.SFTPWithProgress(c.progress)
}

// SFTPWithProgress opens an SFTP sub-channel like SFTP, but uses progress for
// this sub-client's uploads and downloads instead of the callback configured
// on the Client. Each sub-client has its own callback, so independent transfers
// on the same SSH connection can report progress separately. A nil progress
// disables progress reporting for the returned sub-client.
func (c *Client) SFTPWithProgress(progress ProgressFunc) (*transfer.Client, error) {
	sftpClient, err := sftp.NewClient(c.sshClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create SFTP client: %w", err)
	}
	return transfer.New(sftpClient, c.resetTimeout, progress, c.resume), nil
}

// LocalForward creates a local port forward over this connection.
func (c *Client) LocalForward(localAddr, remoteAddr string) (*forward.Forwarder, error) {
	f, err := forward.NewLocal(c.sshClient, localAddr, remoteAddr)
	if err != nil {
		return nil, err
	}
	c.forwardersMu.Lock()
	c.forwarders = append(c.forwarders, f)
	c.forwardersMu.Unlock()
	return f, nil
}

// RemoteForward creates a remote port forward over this connection.
func (c *Client) RemoteForward(remoteAddr, localAddr string) (*forward.Forwarder, error) {
	f, err := forward.NewRemote(c.sshClient, remoteAddr, localAddr)
	if err != nil {
		return nil, err
	}
	c.forwardersMu.Lock()
	c.forwarders = append(c.forwarders, f)
	c.forwardersMu.Unlock()
	return f, nil
}

// RunSCP executes scp-compatible transfer arguments through this client.
func RunSCP(c *Client, args []string) error {
	return copycmd.RunSCP(func() (copycmd.FileTransfer, error) { return c.SFTP() }, args)
}

// RunRsync executes rsync-compatible transfer arguments through this client.
func RunRsync(c *Client, args []string) error {
	return copycmd.RunRsync(func() (copycmd.FileTransfer, error) { return c.SFTP() }, args)
}

// Close stops the operation timer and interrupt handler (if any) and closes
// the underlying SSH connection. It is idempotent and safe to call multiple
// times; subsequent calls return the same error as the first.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		if c.stopSignal != nil {
			c.stopSignal()
		}
		if c.stopTimer != nil {
			c.stopTimer()
		}
		// Close the SSH connection before waiting for forwarder shutdown.
		// Remote-forward cancellation uses a wantReply request, which can
		// block forever on a half-open connection; closing the client first
		// makes that request fail immediately.
		if c.sshClient != nil {
			c.closeErr = c.sshClient.Close()
		}
		c.forwardersMu.Lock()
		forwarders := append([]*forward.Forwarder(nil), c.forwarders...)
		c.forwarders = nil
		c.forwardersMu.Unlock()
		for _, f := range forwarders {
			_ = f.Close()
		}
		if c.agentConn != nil {
			c.agentConn.Close()
		}
	})
	return c.closeErr
}

// TimedOut reports whether the operation timeout has fired. When true, the
// most recent Exec/Shell/SFTP error is due to the deadline elapsing.
func (c *Client) TimedOut() bool {
	return c.timedOut.Load()
}
