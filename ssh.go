package sshpass

import (
	"github.com/chuccp/win-sshpass/internal/connect"
	"golang.org/x/crypto/ssh"
)

// Dial establishes an SSH connection with the configured authentication,
// retry, timeout, proxy, and host-key behavior.
func Dial(config *Config) (*ssh.Client, error) { return connect.Dial(config) }

// SSHClient is retained as an alias for Dial.
func SSHClient(config *Config) (*ssh.Client, error) { return connect.Dial(config) }
