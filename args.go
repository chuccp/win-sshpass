package sshpass

import "github.com/chuccp/win-sshpass/internal/arguments"

// CommandType represents the command type.
type CommandType = arguments.CommandType

const (
	// CommandSSH selects an SSH session.
	CommandSSH = arguments.CommandSSH
	// CommandSCP selects scp-compatible transfer.
	CommandSCP = arguments.CommandSCP
	// CommandRsync selects rsync-compatible transfer.
	CommandRsync = arguments.CommandRsync
)

// ParseSSHArgs parses SSH command arguments.
func ParseSSHArgs(args []string) (*Config, string) { return arguments.ParseSSHArgs(args) }

// ParseSSHArgsStrict parses SSH arguments and rejects unsupported options.
func ParseSSHArgsStrict(args []string) (*Config, string, error) {
	return arguments.ParseSSHArgsStrict(args)
}

// ParseSSHArgsWithConfiguredHost parses options and a command when the host is
// already supplied by -h or a config file.
func ParseSSHArgsWithConfiguredHost(args []string) (*Config, string, error) {
	return arguments.ParseSSHArgsWithConfiguredHost(args)
}

// SSHArgsUserExplicit reports whether ssh-style args explicitly specify
// user@host (rather than only a bare host).
func SSHArgsUserExplicit(args []string) bool { return arguments.SSHArgsUserExplicit(args) }

// ParseSCPArgs parses SCP command arguments.
func ParseSCPArgs(args []string) (*Config, []string) { return arguments.ParseSCPArgs(args) }

// ParseRsyncArgs parses rsync command arguments.
func ParseRsyncArgs(args []string) (*Config, []string) { return arguments.ParseRsyncArgs(args) }

// ParseRsyncArgsStrict parses rsync arguments and rejects unsupported options.
func ParseRsyncArgsStrict(args []string) (*Config, []string, error) {
	return arguments.ParseRsyncArgsStrict(args)
}

// DetectCommandType detects the leading command type.
func DetectCommandType(args []string) CommandType { return arguments.DetectCommandType(args) }

// JoinArgs joins arguments with spaces.
func JoinArgs(args []string) string { return arguments.JoinArgs(args) }

func parseRemotePathArg(arg string) (user, host, remotePath string, ok bool) {
	return arguments.ParseRemotePathArg(arg)
}
