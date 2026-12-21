package sshpass

import (
	"github.com/chuccp/win-sshpass/internal/arguments"
	"github.com/chuccp/win-sshpass/internal/session"
)

// ShellQuote wraps a value in POSIX-shell single quotes.
func ShellQuote(s string) string { return arguments.ShellQuote(s) }

// BackgroundCommand rewrites a command to start detached from the shell.
func BackgroundCommand(command string) string { return session.BackgroundCommand(command) }

// SplitPaths splits comma- or space-separated local or remote paths.
func SplitPaths(s, name string) ([]string, error) { return arguments.SplitPaths(s, name) }

// CleanRemotePath normalizes a remote path for SFTP.
func CleanRemotePath(p string) (string, error) { return arguments.CleanRemotePath(p) }

// ParseUserHostPath parses user@host:path, including bracketed IPv6 hosts.
func ParseUserHostPath(arg string) (user, host, remotePath string) {
	return arguments.ParseUserHostPath(arg)
}

// ExitCodeFromError extracts a remote command's exit status.
func ExitCodeFromError(err error) (int, bool) {
	return session.ExitCodeFromError(err)
}
