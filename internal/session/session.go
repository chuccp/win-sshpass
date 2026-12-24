// Package session runs commands and interactive shells over an established SSH
// connection. It does not dial or own the connection.
package session

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/chuccp/win-sshpass/internal/connect"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

// CommandOptions contains the streams and forwarding policy for one command.
type CommandOptions struct {
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	AgentForwarded bool
}

// RunCommand executes cmd over client.
func RunCommand(client *ssh.Client, command string, opts CommandOptions) error {
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}
	defer session.Close()

	session.Stdin = opts.Stdin
	session.Stdout = opts.Stdout
	session.Stderr = opts.Stderr
	if opts.AgentForwarded {
		connect.RequestAgentForwarding(session)
	}
	return session.Run(command)
}

// Capture executes a command with empty stdin and captures its output.
func Capture(client *ssh.Client, command string, agentForwarded bool) (stdout, stderr string, exitCode int, err error) {
	stdout, stderr, exitCode, err, _, _ = CaptureLimit(client, command, agentForwarded, 0)
	return
}

// CaptureLimit is Capture with a per-stream retention limit. Output beyond
// maxBytes is drained and counted but not stored; the two trailing booleans
// report whether stdout/stderr were truncated. maxBytes <= 0 means unlimited.
func CaptureLimit(client *ssh.Client, command string, agentForwarded bool, maxBytes int64) (stdout, stderr string, exitCode int, err error, stdoutTruncated, stderrTruncated bool) {
	session, err := client.NewSession()
	if err != nil {
		return "", "", -1, fmt.Errorf("failed to create session: %w", err), false, false
	}
	defer session.Close()

	outBuf := &cappedBuffer{limit: maxBytes}
	errBuf := &cappedBuffer{limit: maxBytes}
	session.Stdout = outBuf
	session.Stderr = errBuf
	if agentForwarded {
		connect.RequestAgentForwarding(session)
	}
	runErr := session.Run(command)
	stdout = outBuf.String()
	stderr = errBuf.String()
	stdoutTruncated = outBuf.truncated()
	stderrTruncated = errBuf.truncated()

	if runErr != nil {
		if code, ok := ExitCodeFromError(runErr); ok {
			exitCode = code
		} else {
			exitCode = -1
			err = runErr
		}
	}
	return
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int64
	total int64
}

func (b *cappedBuffer) String() string { return b.buf.String() }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	b.total += int64(original)
	if b.limit <= 0 {
		_, _ = b.buf.Write(p)
		return original, nil
	}
	if remaining := b.limit - int64(b.buf.Len()); remaining > 0 {
		if int64(len(p)) > remaining {
			p = p[:remaining]
		}
		_, _ = b.buf.Write(p)
	}
	// Always report the full write so ssh's copy loop keeps draining output.
	return original, nil
}

func (b *cappedBuffer) truncated() bool {
	return b.limit > 0 && b.total > int64(b.buf.Len())
}

// ShellOptions contains the streams for an interactive shell.
type ShellOptions struct {
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	AgentForwarded bool
}

// Shell owns an interactive SSH session and any local terminal state needed to
// run it. The caller may replace its input and output before calling Run.
type Shell struct {
	session        *ssh.Session
	agentForwarded bool
	terminal       *os.File
	terminalFD     int
	terminalState  *term.State
	resizeDone     chan struct{}
	closeOnce      sync.Once
}

// NewShell prepares a shell and requests a PTY when stdin is a terminal.
func NewShell(client *ssh.Client, opts ShellOptions) (*Shell, error) {
	remote, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}
	sh := &Shell{
		session:        remote,
		agentForwarded: opts.AgentForwarded,
	}
	remote.Stdout = opts.Stdout
	remote.Stderr = opts.Stderr

	stdinFile, _ := opts.Stdin.(*os.File)
	if stdinFile == nil || !term.IsTerminal(int(stdinFile.Fd())) {
		remote.Stdin = opts.Stdin
		return sh, nil
	}

	fd := int(stdinFile.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		remote.Close()
		return nil, fmt.Errorf("failed to set raw terminal: %w", err)
	}
	sh.terminal = stdinFile
	sh.terminalFD = fd
	sh.terminalState = oldState

	cols, rows := getTerminalSize(fd)
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := remote.RequestPty("xterm", rows, cols, modes); err != nil {
		sh.Close()
		return nil, fmt.Errorf("failed to request terminal: %w", err)
	}

	sh.resizeDone = make(chan struct{})
	watchTerminalResize(remote, sh.resizeDone, fd)
	remote.Stdin = stdinFile
	return sh, nil
}

// Terminal returns the local terminal and raw-mode state when a PTY was
// requested. It returns nil otherwise.
func (s *Shell) Terminal() (*os.File, *term.State) {
	return s.terminal, s.terminalState
}

// SetInput replaces the stream used as the remote shell's stdin.
func (s *Shell) SetInput(r io.Reader) { s.session.Stdin = r }

// SetOutput replaces the stream used as the remote shell's stdout.
func (s *Shell) SetOutput(w io.Writer) { s.session.Stdout = w }

// Run starts the remote shell and waits for it to finish.
func (s *Shell) Run() error {
	defer s.Close()
	if s.agentForwarded {
		connect.RequestAgentForwarding(s.session)
	}
	if err := s.session.Shell(); err != nil {
		return fmt.Errorf("failed to start shell: %w", err)
	}
	return s.session.Wait()
}

// Close closes the remote channel, stops resize handling, and restores local
// terminal state. It is safe to call more than once.
func (s *Shell) Close() error {
	var err error
	s.closeOnce.Do(func() {
		if s.terminalState != nil {
			err = term.Restore(s.terminalFD, s.terminalState)
		}
		if s.resizeDone != nil {
			close(s.resizeDone)
		}
		if closeErr := s.session.Close(); err == nil {
			err = closeErr
		}
	})
	return err
}

func getTerminalSize(fd int) (int, int) {
	width, height, err := term.GetSize(fd)
	if err != nil || width == 0 || height == 0 {
		return 80, 24
	}
	return width, height
}

func sendWindowChange(remote *ssh.Session, fd int) {
	cols, rows := getTerminalSize(fd)
	_, _ = remote.SendRequest("window-change", false, ssh.Marshal(struct {
		Columns uint32
		Rows    uint32
		Width   uint32
		Height  uint32
	}{uint32(cols), uint32(rows), 0, 0}))
}

func BackgroundCommand(command string) string {
	quoted := shellQuote(command)
	return "if command -v setsid >/dev/null 2>&1; then " +
		"setsid sh -c " + quoted + " </dev/null >/dev/null 2>&1 & " +
		"else nohup sh -c " + quoted + " </dev/null >/dev/null 2>&1 & fi"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type exitStatusError interface {
	error
	ExitStatus() int
}

// ExitCodeFromError extracts a remote command's exit status.
func ExitCodeFromError(err error) (int, bool) {
	var exitErr exitStatusError
	if errors.As(err, &exitErr) {
		return exitErr.ExitStatus(), true
	}
	return 0, false
}
