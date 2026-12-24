package connect

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chuccp/win-sshpass/internal/config"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Dial creates an SSH client connection with automatic retry on transient
// failures. It honors the Config's authentication methods (private key and/or
// password), host key verification, connect timeout, and retry settings.
//
// Diagnostic messages (retry attempts, backoff delays) are logged via a
// text-format slog.Logger writing to os.Stderr. Use NewClient with WithLogger
// to inject a custom structured logger.
func Dial(cfg *config.Config) (*ssh.Client, error) {
	return DialWithLogger(cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

// DialWithLogger is the implementation of Dial that logs retry/backoff messages via the
// given logger, so NewClient can honor WithLogger for diagnostic output.
func DialWithLogger(cfg *config.Config, logger *slog.Logger) (*ssh.Client, error) {
	return DialWithLoggerDeadline(cfg, logger, time.Time{})
}

// DialWithLoggerDeadline is DialWithLogger with an absolute overall deadline
// (zero means unbounded). The deadline covers every retry attempt and backoff.
func DialWithLoggerDeadline(cfg *config.Config, logger *slog.Logger, deadline time.Time) (*ssh.Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	var authMethods []ssh.AuthMethod

	// use private key authentication first
	if cfg.KeyPath != "" {
		key, err := os.ReadFile(config.ExpandHomePath(cfg.KeyPath))
		if err != nil {
			return nil, fmt.Errorf("failed to read private key: %w", err)
		}

		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			hint := ""
			if strings.Contains(err.Error(), "passphrase") || strings.Contains(err.Error(), "encrypted") || strings.Contains(err.Error(), "password protected") {
				hint = " (key is passphrase-protected; this tool does not support encrypted private keys)"
			}
			return nil, fmt.Errorf("failed to parse private key: %w%s", err, hint)
		}

		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}

	// use ssh-agent if requested (auto-detected when no key or password is provided)
	if cfg.UseAgent {
		if method, closer, err := agentAuthMethod(); err == nil {
			authMethods = append(authMethods, method)
			defer closer.Close() // agent connection only needed during handshake
		} else {
			logger.Info("ssh-agent unavailable", "err", err)
		}
	}

	// add password authentication if available (as fallback or primary).
	// HasPassword also covers an explicitly empty password (-p ''), which is
	// the correct credential for servers that have no password set.
	if cfg.HasPassword() {
		authMethods = append(authMethods, ssh.Password(cfg.Password))
		// keyboard-interactive fallback: some servers (PAM-based, Cisco, etc.)
		// reject the "password" method and only accept "keyboard-interactive".
		// Since the user already provided a password, we answer the challenge
		// with the same value — no extra interaction needed.
		authMethods = append(authMethods, ssh.KeyboardInteractive(
			func(name, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = cfg.Password
				}
				return answers, nil
			},
		))
	}

	if len(authMethods) == 0 {
		return nil, fmt.Errorf("no authentication method available (password, key, or ssh-agent required)")
	}

	// set host key verification callback
	var hostKeyCallback ssh.HostKeyCallback
	if cfg.StrictHostKey {
		// use known_hosts file for verification
		knownHostsPath := getKnownHostsPath()
		callback, err := knownhosts.New(knownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read known_hosts file (%s): %w\nhint: connect to the server manually first to add the host key", knownHostsPath, err)
		}
		hostKeyCallback = callback
	} else {
		// ignore host key verification (default)
		hostKeyCallback = ssh.InsecureIgnoreHostKey()
	}

	sshConfig := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
	}

	attempts := max(1, cfg.Retries)

	// Strip IPv6 brackets if present — ParseUserHostPath and ParseSSHArgs store
	// IPv6 hosts as "[::1]" (with brackets), but net.JoinHostPort adds its own
	// brackets, so without stripping we'd get "[[::1]]:22" which is invalid.
	host := strings.TrimSuffix(strings.TrimPrefix(cfg.Host, "["), "]")
	address := net.JoinHostPort(host, cfg.Port)
	var lastErr error

	for i := 0; i < attempts; i++ {
		if i > 0 {
			// exponential backoff: 2s, 4s, 8s, 16s, then capped at 30s
			shift := i - 1
			if shift > 4 {
				shift = 4
			}
			delay := time.Duration(1<<shift) * 2 * time.Second
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			logger.Info("retrying connection", "attempt", i+1, "total", attempts, "delay", delay)
			if !deadline.IsZero() {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					return nil, fmt.Errorf("connection setup timed out")
				}
				if delay >= remaining {
					time.Sleep(remaining)
					return nil, fmt.Errorf("connection setup timed out")
				}
			}
			time.Sleep(delay)
		}

		attemptDeadline := time.Time{}
		if cfg.ConnectTimeout > 0 {
			attemptDeadline = time.Now().Add(time.Duration(cfg.ConnectTimeout) * time.Second)
		}
		if !deadline.IsZero() && (attemptDeadline.IsZero() || deadline.Before(attemptDeadline)) {
			attemptDeadline = deadline
		}
		client, err := dialAndHandshakeDeadline(address, sshConfig, attemptDeadline, cfg.ProxyURL)
		if err == nil {
			return client, nil
		}

		lastErr = err

		// do not retry authentication failures
		if isAuthError(err) {
			return nil, err
		}
	}

	return nil, fmt.Errorf("connection failed after %d attempts: %w", attempts, lastErr)
}

// dialAndHandshake performs a single TCP dial + SSH handshake. When proxyURL
// is non-empty, the TCP connection is tunneled through the specified proxy
// (SOCKS4/5 or HTTP CONNECT) before the SSH handshake begins.
func dialAndHandshake(address string, sshConfig *ssh.ClientConfig, connectTimeout int, proxyURL string) (*ssh.Client, error) {
	var deadline time.Time
	if connectTimeout > 0 {
		deadline = time.Now().Add(time.Duration(connectTimeout) * time.Second)
	}
	return dialAndHandshakeDeadline(address, sshConfig, deadline, proxyURL)
}

func dialAndHandshakeDeadline(address string, sshConfig *ssh.ClientConfig, deadline time.Time, proxyURL string) (*ssh.Client, error) {
	var conn net.Conn
	var err error
	if proxyURL != "" {
		conn, err = proxyDialDeadline(proxyURL, address, deadline)
	} else {
		ctx := context.Background()
		if !deadline.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
		var dialer net.Dialer
		conn, err = dialer.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}

	// Use the one deadline computed for the entire attempt (DNS, proxy
	// negotiation, TCP connect, and SSH handshake), then clear it for the
	// long-lived session.
	if !deadline.IsZero() {
		conn.SetDeadline(deadline)
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, address, sshConfig)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("ssh handshake failed: %w", err)
	}
	// clear deadline so the connection can live for the session duration
	conn.SetDeadline(time.Time{})
	return ssh.NewClient(sshConn, chans, reqs), nil
}

// isAuthError checks if an error is an unrecoverable authentication failure.
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "unable to authenticate") ||
		strings.Contains(s, "no supported methods remain") ||
		strings.Contains(s, "unexpected message type 51 (expected 60)") ||
		strings.Contains(s, "too many authentication failures") ||
		strings.Contains(s, "authentication failed")
}

// getKnownHostsPath returns the known_hosts file path
func getKnownHostsPath() string {
	// use environment variable if set
	if path := os.Getenv("SSH_KNOWN_HOSTS"); path != "" {
		return path
	}

	// Windows default path: %USERPROFILE%\.ssh\known_hosts
	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = os.Getenv("USERPROFILE")
	}
	return filepath.Join(homeDir, ".ssh", "known_hosts")
}
