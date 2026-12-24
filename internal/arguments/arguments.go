package arguments

import (
	"fmt"
	"strings"
	"unicode"

	cfgpkg "github.com/chuccp/win-sshpass/internal/config"
)

// parseRemotePathArg parses a scp/rsync remote path. Unlike
// ParseUserHostPath, the username is optional, matching the CLI's
// "[user@host:]path" syntax. Windows drive paths are treated as local paths.
func ParseRemotePathArg(arg string) (user, host, remotePath string, ok bool) {
	if arg == "" || isWindowsLocalPath(arg) {
		return "", "", "", false
	}

	// Find the first colon outside IPv6 brackets. An '@' only denotes a
	// username when it occurs before that separator; an '@' later in the
	// remote path (for example host:/tmp/archive@2026.tar) is just a filename.
	colon := -1
	inBracket := false
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '[':
			if inBracket {
				return "", "", "", false
			}
			inBracket = true
		case ']':
			if !inBracket {
				return "", "", "", false
			}
			inBracket = false
		case ':':
			if !inBracket {
				colon = i
			}
		}
		if colon >= 0 {
			break
		}
	}
	if colon <= 0 {
		return "", "", "", false
	}
	hostPort := arg[:colon]
	if at := strings.LastIndexByte(hostPort, '@'); at >= 0 {
		if at == 0 {
			return "", "", "", false
		}
		user = hostPort[:at]
		hostPort = hostPort[at+1:]
	}
	if hostPort == "" {
		return "", "", "", false
	}
	if strings.HasPrefix(hostPort, "[") {
		if !strings.HasSuffix(hostPort, "]") || len(hostPort) <= 2 {
			return "", "", "", false
		}
	} else if strings.ContainsAny(hostPort, "[]") {
		return "", "", "", false
	}
	return user, hostPort, arg[colon+1:], true
}

// CommandType represents the command type.
type CommandType int

const (
	CommandSSH   CommandType = iota // ssh session
	CommandSCP                      // scp file transfer
	CommandRsync                    // rsync file transfer
)

// ParseSSHArgs parses ssh-style arguments (user@host or -p port user@host).
// It returns a Config populated from the arguments and any trailing command
// string.
func ParseSSHArgs(args []string) (*cfgpkg.Config, string) {
	config, command, _, _ := parseSSHArgs(args)
	return config, command
}

// ParseSSHArgsStrict is the checked variant of ParseSSHArgs used by the CLI.
// It rejects unsupported options instead of treating their operands as a host.
func ParseSSHArgsStrict(args []string) (*cfgpkg.Config, string, error) {
	config, command, _, err := parseSSHArgsMode(args, true)
	return config, command, err
}

// ParseSSHArgsWithConfiguredHost parses options and a command for an already
// configured host. A bare word is a command here, not a host replacement;
// an explicit user@host token is still accepted as a destination override.
func ParseSSHArgsWithConfiguredHost(args []string) (*cfgpkg.Config, string, error) {
	config, command, _, err := parseSSHArgsMode(args, false)
	return config, command, err
}

// SSHArgsUserExplicit reports whether args contain an explicit user@host
// destination. Bare-host forms inherit the configured username instead of
// overriding it with ParseSSHArgs's default "root".
func SSHArgsUserExplicit(args []string) bool {
	_, _, explicit, _ := parseSSHArgs(args)
	return explicit
}

func parseSSHArgs(args []string) (*cfgpkg.Config, string, bool, error) {
	return parseSSHArgsMode(args, true)
}

func parseSSHArgsMode(args []string, allowBareHost bool) (*cfgpkg.Config, string, bool, error) {
	config := cfgpkg.NewConfig()
	config.Port = "" // clear default; only set if -p is explicitly used
	var command string
	userExplicit := false
	optionsDone := false

	i := 0
	for i < len(args) {
		arg := args[i]
		if config.Host != "" {
			// Once the destination host is known, all remaining arguments are
			// the remote command, matching OpenSSH. --bg is a project-specific
			// extension that may appear before the command.
			if arg == "--bg" || arg == "-bg" {
				config.Background = true
				i++
				continue
			}
			command = JoinArgs(args[i:])
			break
		}
		if arg == "ssh" && !optionsDone {
			// skip the ssh command itself
			i++
			continue
		}
		if !optionsDone && arg == "--" {
			optionsDone = true
			i++
			continue
		}
		if !optionsDone && strings.HasPrefix(arg, "-") && arg != "-" {
			if arg == "--bg" || arg == "-bg" {
				config.Background = true
				i++
				continue
			}
			name, attached := sshOptionName(arg)
			switch name {
			case "-p":
				value, consumed, err := sshOptionValue(args, i, attached, name)
				if err != nil {
					return config, "", userExplicit, err
				}
				config.Port = value
				i += consumed
			case "-i":
				value, consumed, err := sshOptionValue(args, i, attached, name)
				if err != nil {
					return config, "", userExplicit, err
				}
				config.KeyPath = value
				i += consumed
			case "-l":
				value, consumed, err := sshOptionValue(args, i, attached, name)
				if err != nil {
					return config, "", userExplicit, err
				}
				config.User = value
				userExplicit = true
				i += consumed
			case "-o":
				value, consumed, err := sshOptionValue(args, i, attached, name)
				if err != nil {
					return config, "", userExplicit, err
				}
				if err := applySSHOptionValue(config, value, &userExplicit); err != nil {
					return config, "", userExplicit, err
				}
				i += consumed
			case "-v", "-q":
				if attached != "" && name == "-v" && strings.Trim(attached, "v") == "" {
					i++
					continue
				}
				if attached != "" {
					return config, "", userExplicit, fmt.Errorf("unsupported ssh option %q", arg)
				}
				i++
			default:
				return config, "", userExplicit, fmt.Errorf("unsupported ssh option %q", arg)
			}
			continue
		}
		if strings.Contains(arg, "@") {
			// user@host format (supports IPv6)
			parts := strings.SplitN(arg, "@", 2)
			if len(parts) == 2 {
				config.User = parts[0]
				config.Host = parts[1]
				userExplicit = true
			}
			i++
			continue
		}
		// Bare host name, e.g. "ssh esxi": the first token before any user@host
		// is taken as the host and resolved by the OS. Tokens containing
		// whitespace are left alone — they are far more likely to be a command
		// than a host name.
		if optionsDone || !strings.HasPrefix(arg, "-") {
			if !allowBareHost || strings.ContainsAny(arg, " \t") {
				command = JoinArgs(args[i:])
				break
			}
			config.Host = arg
			i++
			continue
		}
		// Unknown option-like tokens before the destination are ignored for
		// compatibility with OpenSSH options that this client handles natively.
		if optionsDone {
			// A multi-word token after "--" is still not a hostname.
			i++
			continue
		}
		i++
	}

	return config, command, userExplicit, nil
}

func applySSHOptionValue(config *cfgpkg.Config, option string, userExplicit *bool) error {
	name, value, ok := strings.Cut(option, "=")
	if !ok {
		return fmt.Errorf("unsupported ssh option -o %q (expected Name=Value)", option)
	}
	name = strings.ToLower(strings.TrimSpace(name))
	value = strings.TrimSpace(value)
	switch name {
	case "stricthostkeychecking":
		switch strings.ToLower(value) {
		case "yes":
			config.StrictHostKey = true
			config.StrictHostKeySet = true
		case "no", "off":
			config.StrictHostKey = false
			config.StrictHostKeySet = true
		default:
			return fmt.Errorf("unsupported StrictHostKeyChecking value %q", value)
		}
	case "port":
		if value == "" {
			return fmt.Errorf("ssh -o Port requires a value")
		}
		config.Port = value
	case "user":
		if value == "" {
			return fmt.Errorf("ssh -o User requires a value")
		}
		config.User = value
		*userExplicit = true
	case "identityfile":
		if value == "" {
			return fmt.Errorf("ssh -o IdentityFile requires a value")
		}
		config.KeyPath = value
	default:
		return fmt.Errorf("unsupported ssh -o option %q", name)
	}
	return nil
}

func sshOptionName(arg string) (name, attached string) {
	if len(arg) >= 2 && arg[0] == '-' {
		// Single-letter SSH options may carry their value attached, e.g. -p2222.
		if len(arg) > 2 && arg[1] != '-' {
			switch arg[1] {
			case 'p', 'i', 'l', 'o', 'v', 'q':
				return arg[:2], arg[2:]
			}
		}
		return arg, ""
	}
	return arg, ""
}

func sshOptionValue(args []string, i int, attached, name string) (string, int, error) {
	if attached != "" {
		return attached, 1, nil
	}
	if i+1 >= len(args) || args[i+1] == "" {
		return "", 0, fmt.Errorf("ssh option %s requires a value", name)
	}
	return args[i+1], 2, nil
}

// ParseSCPArgs parses scp command arguments. It returns a Config populated from
// scp-specific flags and the remaining scp arguments (including any
// user@host:path token).
func ParseSCPArgs(args []string) (*cfgpkg.Config, []string) {
	config := cfgpkg.NewConfig()
	config.User = "" // clear default; only set if user@host:path is found
	config.Port = "" // clear default; only set if -P is explicitly used
	var scpArgs []string

	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "scp" {
			i++
			continue
		}
		if arg == "-P" && i+1 < len(args) {
			// scp uses uppercase -P for port
			config.Port = args[i+1]
			i += 2
			continue
		}
		if arg == "-i" && i+1 < len(args) {
			config.KeyPath = args[i+1]
			i += 2
			continue
		}
		if arg == "-o" && i+1 < len(args) {
			i += 2
			continue
		}
		if arg == "-r" || arg == "-q" || arg == "-C" || arg == "-v" {
			// flags handled natively by SFTP implementation: recursive, quiet, compression, verbose
			i++
			continue
		}
		if user, host, _, ok := ParseRemotePathArg(arg); ok {
			if user != "" {
				config.User = user
			}
			config.Host = host
		}
		scpArgs = append(scpArgs, arg)
		i++
	}

	return config, scpArgs
}

// ParseRsyncArgs parses rsync command arguments. It returns a Config populated
// from rsync-specific flags and the remaining rsync arguments (including any
// user@host:path token).
func ParseRsyncArgs(args []string) (*cfgpkg.Config, []string) {
	config, rsyncArgs, err := ParseRsyncArgsStrict(args)
	if err != nil {
		// The legacy signature has no error return. Return no operands so
		// RunRsync fails cleanly rather than misinterpreting option values as
		// file paths and transferring in the wrong direction.
		return config, nil
	}
	return config, rsyncArgs
}

var rsyncLongNoArgOptions = map[string]struct{}{
	"archive": {}, "verbose": {}, "compress": {}, "recursive": {}, "links": {},
	"perms": {}, "times": {}, "group": {}, "owner": {}, "devices": {}, "specials": {},
	"human-readable": {}, "progress": {},
}

// ParseRsyncArgsStrict is the checked variant of ParseRsyncArgs used by the
// CLI. Only options that this SFTP-backed implementation safely ignores are
// accepted; everything else is rejected instead of treating an option value
// (for example the ".git" in "--exclude .git") as a source operand.
func ParseRsyncArgsStrict(args []string) (*cfgpkg.Config, []string, error) {
	config := cfgpkg.NewConfig()
	config.User = "" // clear default; only set if user@host:path is found
	config.Port = "" // clear default; only set if --port= is explicitly used
	var rsyncArgs []string
	optionsDone := false

	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "rsync" {
			i++
			continue
		}
		if !optionsDone && arg == "--" {
			optionsDone = true
			i++
			continue
		}
		if !optionsDone && strings.HasPrefix(arg, "--") {
			name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
			switch name {
			case "port":
				if !hasValue {
					if i+1 >= len(args) {
						return config, nil, fmt.Errorf("rsync --port requires a value")
					}
					i++
					value = args[i]
				}
				if !isAllDigits(value) {
					return config, nil, fmt.Errorf("invalid rsync port %q", value)
				}
				config.Port = value
			case "rsh":
				if !hasValue {
					if i+1 >= len(args) {
						return config, nil, fmt.Errorf("rsync --rsh requires a value")
					}
					i++
				}
			default:
				if hasValue {
					return config, nil, fmt.Errorf("unsupported rsync option %q", arg)
				}
				if _, ok := rsyncLongNoArgOptions[name]; !ok {
					return config, nil, fmt.Errorf("unsupported rsync option %q", arg)
				}
				rsyncArgs = append(rsyncArgs, arg)
			}
			i++
			continue
		}
		if !optionsDone && strings.HasPrefix(arg, "-") && len(arg) > 1 {
			if arg == "-e" {
				if i+1 >= len(args) {
					return config, nil, fmt.Errorf("rsync -e requires a value")
				}
				i += 2
				continue
			}
			if strings.HasPrefix(arg, "-e") {
				// Attached form, e.g. -essh.
				i++
				continue
			}
			supported := true
			for _, ch := range arg[1:] {
				if !strings.ContainsRune("avzrlptgoDhq", ch) {
					supported = false
					break
				}
			}
			if !supported {
				return config, nil, fmt.Errorf("unsupported rsync option %q", arg)
			}
			rsyncArgs = append(rsyncArgs, arg)
			i++
			continue
		}
		if user, host, _, ok := ParseRemotePathArg(arg); ok {
			if user != "" {
				config.User = user
			}
			config.Host = host
		}
		rsyncArgs = append(rsyncArgs, arg)
		i++
	}

	return config, rsyncArgs, nil
}

// JoinArgs joins command arguments with the spaces used by the existing CLI
// syntax.
func JoinArgs(args []string) string {
	return strings.Join(args, " ")
}

func isWindowsLocalPath(p string) bool {
	if len(p) < 3 {
		return false
	}
	return p[1] == ':' && (p[2] == '/' || p[2] == '\\') &&
		((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z'))
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// ShellQuote wraps s in single quotes for POSIX shells.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SplitPaths splits comma- or space-separated paths.
func SplitPaths(s, name string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("no %s paths provided", name)
	}
	var paths []string
	if strings.Contains(s, ",") {
		for _, p := range strings.Split(s, ",") {
			if p = strings.TrimSpace(p); p != "" {
				paths = append(paths, p)
			}
		}
	} else if strings.Contains(s, " ") {
		for _, p := range strings.Fields(s) {
			if strings.ContainsAny(p, `/\`) {
				return nil, fmt.Errorf("path %q contains a path separator. Please use commas to separate multiple %s paths (e.g., -%s \"./a/file.txt,./b/file.txt\")", p, name, name)
			}
		}
		paths = strings.Fields(s)
	} else {
		paths = []string{s}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no %s paths provided", name)
	}
	return paths, nil
}

// CleanRemotePath normalizes a remote path for SFTP use.
func CleanRemotePath(p string) (string, error) {
	if strings.HasPrefix(p, "//") {
		return p[1:], nil
	}
	if isWindowsLocalPath(p) {
		return "", fmt.Errorf("remote path %q looks like a Windows local path (Git Bash path conversion); use '//' prefix to avoid conversion, e.g. //tmp/file instead of /tmp/file", p)
	}
	return p, nil
}

// ParseUserHostPath parses user@host:path while preserving IPv6 brackets.
func ParseUserHostPath(arg string) (user, host, remotePath string) {
	at := strings.IndexByte(arg, '@')
	if at <= 0 {
		return "", "", ""
	}
	user = arg[:at]
	remainder := arg[at+1:]
	if strings.HasPrefix(remainder, "[") {
		closeBracket := strings.IndexByte(remainder, ']')
		if closeBracket > 0 {
			host = remainder[:closeBracket+1]
			if closeBracket+1 < len(remainder) && remainder[closeBracket+1] == ':' {
				remotePath = remainder[closeBracket+2:]
			}
		}
		return
	}
	if colon := strings.IndexByte(remainder, ':'); colon > 0 {
		return user, remainder[:colon], remainder[colon+1:]
	}
	return user, remainder, ""
}

// DetectCommandType detects the command type from the leading argument.
func DetectCommandType(args []string) CommandType {
	if len(args) == 0 {
		return CommandSSH
	}
	switch args[0] {
	case "scp":
		return CommandSCP
	case "rsync":
		return CommandRsync
	default:
		return CommandSSH
	}
}
