package sshpass

import (
	"io"
	"log/slog"

	"github.com/chuccp/win-sshpass/internal/api"
	"github.com/chuccp/win-sshpass/internal/forward"
	"github.com/chuccp/win-sshpass/internal/operation"
	"github.com/chuccp/win-sshpass/internal/transfer"
)

// Client is a connected SSH client.
type Client = api.Client

// SFTPClient is an SFTP subclient over a Client connection.
type SFTPClient = transfer.Client

// Forwarder manages a port-forwarding tunnel.
type Forwarder = forward.Forwarder

// Option configures a Client at construction time.
type Option = api.Option

// ProgressFunc reports transfer progress as byte counts.
type ProgressFunc = operation.ProgressFunc

// FileSelector chooses local files for the rz/sz fallback.
type FileSelector = operation.FileSelector

// NewClient connects and returns a configured Client.
func NewClient(config *Config, opts ...Option) (*Client, error) {
	return api.NewClient(config, opts...)
}

// RunSCP executes scp-compatible transfer arguments.
func RunSCP(c *Client, args []string) error { return api.RunSCP(c, args) }

// RunRsync executes rsync-compatible transfer arguments.
func RunRsync(c *Client, args []string) error { return api.RunRsync(c, args) }

// WithStdin sets the input stream.
func WithStdin(r io.Reader) Option { return api.WithStdin(r) }

// WithStdout sets the output stream.
func WithStdout(w io.Writer) Option { return api.WithStdout(w) }

// WithStderr sets the error stream.
func WithStderr(w io.Writer) Option { return api.WithStderr(w) }

// WithLogger sets the diagnostic logger.
func WithLogger(logger *slog.Logger) Option { return api.WithLogger(logger) }

// WithProgress sets the progress callback.
func WithProgress(fn ProgressFunc) Option { return api.WithProgress(fn) }

// WithFileSelector sets the rz/sz file selector.
func WithFileSelector(selector FileSelector) Option {
	return api.WithFileSelector(selector)
}

// WithSignalHandler enables interrupt handling.
func WithSignalHandler() Option { return api.WithSignalHandler() }

// WithAgentForward enables ssh-agent forwarding.
func WithAgentForward() Option { return api.WithAgentForward() }

// WithResume enables resumable SFTP transfers.
func WithResume() Option { return api.WithResume() }
