package arguments

import (
	"strings"
	"testing"
)

func TestDetectCommandTypeOnlyUsesLeadingCommand(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want CommandType
	}{
		{name: "empty defaults to ssh", args: nil, want: CommandSSH},
		{name: "scp subcommand", args: []string{"scp", "file.txt", "user@example.com:/tmp/"}, want: CommandSCP},
		{name: "rsync subcommand", args: []string{"rsync", "-avz", "./", "user@example.com:/backup/"}, want: CommandRsync},
		{name: "ssh command containing scp stays ssh", args: []string{"ssh", "user@example.com", "scp", "file.txt"}, want: CommandSSH},
		{name: "plain remote command containing rsync stays ssh", args: []string{"ssh", "user@example.com", "rsync", "--version"}, want: CommandSSH},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DetectCommandType(tt.args); got != tt.want {
				t.Fatalf("DetectCommandType(%v) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestParseSSHArgs(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantUser    string
		wantHost    string
		wantPort    string
		wantKeyPath string
		wantCmd     string
	}{
		{
			name:     "user@host",
			args:     []string{"ssh", "root@1.2.3.4"},
			wantUser: "root", wantHost: "1.2.3.4",
			wantPort: "", wantKeyPath: "", wantCmd: "",
		},
		{
			name:     "user@host with command",
			args:     []string{"ssh", "deploy@example.com", "ls", "-la"},
			wantUser: "deploy", wantHost: "example.com",
			wantPort: "", wantKeyPath: "", wantCmd: "ls -la",
		},
		{
			name:     "custom port",
			args:     []string{"ssh", "-p", "2222", "root@host"},
			wantUser: "root", wantHost: "host",
			wantPort: "2222", wantKeyPath: "", wantCmd: "",
		},
		{
			name:     "identity file",
			args:     []string{"ssh", "-i", "/key", "root@host"},
			wantUser: "root", wantHost: "host",
			wantPort: "", wantKeyPath: "/key", wantCmd: "",
		},
		{
			name:     "skip -o option",
			args:     []string{"ssh", "-o", "StrictHostKeyChecking=no", "root@host"},
			wantUser: "root", wantHost: "host",
			wantPort: "", wantKeyPath: "", wantCmd: "",
		},
		{
			name:     "skip -v flag",
			args:     []string{"ssh", "-v", "root@host"},
			wantUser: "root", wantHost: "host",
			wantPort: "", wantKeyPath: "", wantCmd: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, cmd := ParseSSHArgs(tt.args)
			if cfg.User != tt.wantUser {
				t.Errorf("User = %q, want %q", cfg.User, tt.wantUser)
			}
			if cfg.Host != tt.wantHost {
				t.Errorf("Host = %q, want %q", cfg.Host, tt.wantHost)
			}
			if cfg.Port != tt.wantPort {
				t.Errorf("Port = %q, want %q", cfg.Port, tt.wantPort)
			}
			if cfg.KeyPath != tt.wantKeyPath {
				t.Errorf("KeyPath = %q, want %q", cfg.KeyPath, tt.wantKeyPath)
			}
			if cmd != tt.wantCmd {
				t.Errorf("Cmd = %q, want %q", cmd, tt.wantCmd)
			}
		})
	}
}

func TestParseSCPArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantUser string
		wantHost string
		wantPort string
		wantNArg int // number of scp args remaining
	}{
		{
			name:     "upload file",
			args:     []string{"scp", "file.txt", "root@host:/tmp/"},
			wantUser: "root", wantHost: "host", wantPort: "", wantNArg: 2,
		},
		{
			name:     "with -P port",
			args:     []string{"scp", "-P", "2222", "file.txt", "root@host:/tmp/"},
			wantUser: "root", wantHost: "host", wantPort: "2222", wantNArg: 2,
		},
		{
			name:     "with -r flag skipped",
			args:     []string{"scp", "-r", "dir/", "root@host:/tmp/"},
			wantUser: "root", wantHost: "host", wantPort: "", wantNArg: 2,
		},
		{
			name:     "with -q and -C flags skipped",
			args:     []string{"scp", "-q", "-C", "file.txt", "root@host:/tmp/"},
			wantUser: "root", wantHost: "host", wantPort: "", wantNArg: 2,
		},
		{
			name:     "with -i key",
			args:     []string{"scp", "-i", "/key", "file.txt", "root@host:/tmp/"},
			wantUser: "root", wantHost: "host", wantPort: "", wantNArg: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, scpArgs := ParseSCPArgs(tt.args)
			if cfg.User != tt.wantUser {
				t.Errorf("User = %q, want %q", cfg.User, tt.wantUser)
			}
			if cfg.Host != tt.wantHost {
				t.Errorf("Host = %q, want %q", cfg.Host, tt.wantHost)
			}
			if cfg.Port != tt.wantPort {
				t.Errorf("Port = %q, want %q", cfg.Port, tt.wantPort)
			}
			if len(scpArgs) != tt.wantNArg {
				t.Errorf("len(scpArgs) = %d, want %d, args=%v", len(scpArgs), tt.wantNArg, scpArgs)
			}
		})
	}
}

func TestParseRsyncArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantUser string
		wantHost string
		wantPort string
	}{
		{
			name:     "upload",
			args:     []string{"rsync", "-avz", "./", "root@host:/backup/"},
			wantUser: "root", wantHost: "host", wantPort: "",
		},
		{
			name:     "with -e ssh",
			args:     []string{"rsync", "-e", "ssh", "./", "root@host:/backup/"},
			wantUser: "root", wantHost: "host", wantPort: "",
		},
		{
			name:     "with --rsh=ssh",
			args:     []string{"rsync", "--rsh=ssh", "./", "root@host:/backup/"},
			wantUser: "root", wantHost: "host", wantPort: "",
		},
		{
			name:     "with --port=2222",
			args:     []string{"rsync", "--port=2222", "./", "root@host:/backup/"},
			wantUser: "root", wantHost: "host", wantPort: "2222",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := ParseRsyncArgs(tt.args)
			if cfg.User != tt.wantUser {
				t.Errorf("User = %q, want %q", cfg.User, tt.wantUser)
			}
			if cfg.Host != tt.wantHost {
				t.Errorf("Host = %q, want %q", cfg.Host, tt.wantHost)
			}
			if cfg.Port != tt.wantPort {
				t.Errorf("Port = %q, want %q", cfg.Port, tt.wantPort)
			}
		})
	}
}

func TestParseSCPArgsContent(t *testing.T) {
	// Verify the scpArgs slice content, not just length.
	cfg, scpArgs := ParseSCPArgs([]string{"scp", "-r", "-P", "2222", "file.txt", "dir/", "root@host:/tmp/"})
	_ = cfg
	// -r and -P should be stripped; file.txt, dir/, root@host:/tmp/ remain.
	want := []string{"file.txt", "dir/", "root@host:/tmp/"}
	if len(scpArgs) != len(want) {
		t.Fatalf("scpArgs = %v, want %v", scpArgs, want)
	}
	for i, a := range scpArgs {
		if a != want[i] {
			t.Errorf("scpArgs[%d] = %q, want %q", i, a, want[i])
		}
	}
}

func TestParseRemotePathArg(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantUser   string
		wantHost   string
		wantPath   string
		wantRemote bool
	}{
		{
			name:       "user host path",
			input:      "root@example.com:/tmp/file",
			wantUser:   "root",
			wantHost:   "example.com",
			wantPath:   "/tmp/file",
			wantRemote: true,
		},
		{
			name:       "host path without user",
			input:      "example.com:/tmp/file",
			wantHost:   "example.com",
			wantPath:   "/tmp/file",
			wantRemote: true,
		},
		{
			name:       "IPv6 with user",
			input:      "root@[::1]:/tmp/file",
			wantUser:   "root",
			wantHost:   "[::1]",
			wantPath:   "/tmp/file",
			wantRemote: true,
		},
		{
			name:       "IPv6 without user",
			input:      "[::1]:/tmp/file",
			wantHost:   "[::1]",
			wantPath:   "/tmp/file",
			wantRemote: true,
		},
		{
			name:       "colon in remote path",
			input:      "host:/tmp/a:b",
			wantHost:   "host",
			wantPath:   "/tmp/a:b",
			wantRemote: true,
		},
		{
			name:       "at-sign in remote path without user",
			input:      "host:/tmp/archive@2026.tar",
			wantHost:   "host",
			wantPath:   "/tmp/archive@2026.tar",
			wantRemote: true,
		},
		{
			name:  "Windows local path",
			input: `C:\Users\cao\file.txt`,
		},
		{
			name:  "Windows local path with slash",
			input: "C:/Users/cao/file.txt",
		},
		{
			name:  "local path",
			input: "./file.txt",
		},
		{
			name:  "missing bracket",
			input: "root@[::1/tmp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			user, host, remotePath, ok := ParseRemotePathArg(tt.input)
			if ok != tt.wantRemote {
				t.Fatalf("parseRemotePathArg(%q) remote = %v, want %v", tt.input, ok, tt.wantRemote)
			}
			if user != tt.wantUser {
				t.Errorf("user = %q, want %q", user, tt.wantUser)
			}
			if host != tt.wantHost {
				t.Errorf("host = %q, want %q", host, tt.wantHost)
			}
			if remotePath != tt.wantPath {
				t.Errorf("remotePath = %q, want %q", remotePath, tt.wantPath)
			}
		})
	}
}

func TestParseTransferArgsBareHost(t *testing.T) {
	t.Run("scp", func(t *testing.T) {
		cfg, args := ParseSCPArgs([]string{"scp", "file.txt", "example.com:/tmp/"})
		if cfg.Host != "example.com" {
			t.Errorf("Host = %q, want example.com", cfg.Host)
		}
		if cfg.User != "" {
			t.Errorf("User = %q, want empty so ApplyUserDefault can supply root", cfg.User)
		}
		if len(args) != 2 {
			t.Errorf("scp args = %v, want two transfer operands", args)
		}
	})

	t.Run("rsync IPv6", func(t *testing.T) {
		cfg, args := ParseRsyncArgs([]string{"rsync", "-avz", "./", "[::1]:/backup/"})
		if cfg.Host != "[::1]" {
			t.Errorf("Host = %q, want [::1]", cfg.Host)
		}
		if cfg.User != "" {
			t.Errorf("User = %q, want empty so ApplyUserDefault can supply root", cfg.User)
		}
		if len(args) != 3 {
			t.Errorf("rsync args = %v, want three transfer arguments", args)
		}
	})
}

func TestParseRsyncArgsContent(t *testing.T) {
	cfg, rsyncArgs := ParseRsyncArgs([]string{"rsync", "-avz", "-e", "ssh", "--port=2222", "./", "root@host:/backup/"})
	_ = cfg
	// -e ssh and --port=2222 should be stripped; -avz, ./, root@host:/backup/ remain.
	want := []string{"-avz", "./", "root@host:/backup/"}
	if len(rsyncArgs) != len(want) {
		t.Fatalf("rsyncArgs = %v, want %v", rsyncArgs, want)
	}
	for i, a := range rsyncArgs {
		if a != want[i] {
			t.Errorf("rsyncArgs[%d] = %q, want %q", i, a, want[i])
		}
	}
}

func TestParseRsyncArgsStrictRejectsUnsupportedOption(t *testing.T) {
	args := []string{"rsync", "-av", "--exclude", ".git", "host:/srv/data/", "./backup/"}
	_, parsed, err := ParseRsyncArgsStrict(args)
	if err == nil || !strings.Contains(err.Error(), `unsupported rsync option "--exclude"`) {
		t.Fatalf("ParseRsyncArgsStrict error = %v, parsed operands=%v", err, parsed)
	}
	if _, operands := ParseRsyncArgs(args); len(operands) != 0 {
		t.Fatalf("legacy ParseRsyncArgs returned operands for unsupported args: %v", operands)
	}
}

func TestSSHArgsUserExplicit(t *testing.T) {
	if SSHArgsUserExplicit([]string{"ssh", "root@host", "whoami"}) != true {
		t.Error("explicit user@host not reported")
	}
	if SSHArgsUserExplicit([]string{"ssh", "host", "whoami"}) {
		t.Error("bare host incorrectly reported as explicit user")
	}
	if SSHArgsUserExplicit([]string{"ssh", "-p", "2222", "host", "echo", "a@b"}) {
		t.Error("command argument containing @ incorrectly reported as explicit user")
	}
}

func TestParseSSHArgsStrictHandlesPreHostOptions(t *testing.T) {
	cfg, cmd, err := ParseSSHArgsStrict([]string{"ssh", "-l", "deploy", "example.com", "id"})
	if err != nil {
		t.Fatalf("ParseSSHArgsStrict error: %v", err)
	}
	if cfg.User != "deploy" || cfg.Host != "example.com" || cmd != "id" {
		t.Fatalf("login option parse = User:%q Host:%q cmd:%q", cfg.User, cfg.Host, cmd)
	}
	cfg, cmd, err = ParseSSHArgsStrict([]string{"ssh", "-p2222", "-i/key/id_ed25519", "-lops", "root@host", "whoami"})
	if err != nil {
		t.Fatalf("ParseSSHArgsStrict attached options error: %v", err)
	}
	if cfg.Port != "2222" || cfg.KeyPath != "/key/id_ed25519" || cfg.User != "root" || cfg.Host != "host" || cmd != "whoami" {
		t.Fatalf("attached option parse = %+v cmd=%q", cfg, cmd)
	}
	if _, _, err := ParseSSHArgsStrict([]string{"ssh", "-J", "bastion", "root@host"}); err == nil || !strings.Contains(err.Error(), `unsupported ssh option "-J"`) {
		t.Fatalf("unsupported option error = %v", err)
	}
}

func TestParseSSHArgsStrictHandlesSupportedAndUnsupportedDashO(t *testing.T) {
	cfg, _, err := ParseSSHArgsStrict([]string{"ssh", "-o", "StrictHostKeyChecking=yes", "-o", "Port=2200", "root@host"})
	if err != nil {
		t.Fatalf("ParseSSHArgsStrict supported -o error: %v", err)
	}
	if !cfg.StrictHostKey || !cfg.StrictHostKeySet || cfg.Port != "2200" {
		t.Fatalf("-o settings not applied: %+v", cfg)
	}
	if _, _, err := ParseSSHArgsStrict([]string{"ssh", "-o", "ProxyJump=bastion", "root@host"}); err == nil {
		t.Fatal("unsupported -o ProxyJump was silently accepted")
	}
	if _, _, err := ParseSSHArgsStrict([]string{"ssh", "-o", "StrictHostKeyChecking=accept-new", "root@host"}); err == nil {
		t.Fatal("unsupported StrictHostKeyChecking value was silently accepted")
	}
}

func TestParseSSHArgsWithConfiguredHostTreatsBareWordsAsCommand(t *testing.T) {
	cfg, cmd, err := ParseSSHArgsWithConfiguredHost([]string{"ssh", "-l", "deploy", "-p2222", "ls -la"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "" || cfg.User != "deploy" || cfg.Port != "2222" || cmd != "ls -la" {
		t.Fatalf("configured-host parse = %+v cmd=%q", cfg, cmd)
	}
	if !SSHArgsUserExplicit([]string{"ssh", "-l", "deploy", "ls -la"}) {
		t.Fatal("bare command somehow cleared explicit user")
	}
}

func TestParseSSHArgsIPv6(t *testing.T) {
	cfg, cmd := ParseSSHArgs([]string{"ssh", "root@[::1]", "whoami"})
	if cfg.User != "root" || cfg.Host != "[::1]" {
		t.Errorf("User=%q Host=%q, want root/[::1]", cfg.User, cfg.Host)
	}
	if cmd != "whoami" {
		t.Errorf("cmd = %q, want whoami", cmd)
	}
}

func TestParseSSHArgsCommandOnly(t *testing.T) {
	// Args without user@host — command only after host is found.
	cfg, cmd := ParseSSHArgs([]string{"ssh", "root@host", "ls", "-la", "/tmp"})
	if cfg.Host != "host" {
		t.Errorf("Host = %q, want host", cfg.Host)
	}
	if cmd != "ls -la /tmp" {
		t.Errorf("cmd = %q, want %q", cmd, "ls -la /tmp")
	}
}

func TestParseSSHArgsArgumentsAfterHostAreRemoteCommand(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantHost    string
		wantPort    string
		wantKeyPath string
		wantCmd     string
	}{
		{
			name:     "at-sign command token does not replace host",
			args:     []string{"ssh", "deploy@configured.example", "user@example.com"},
			wantHost: "configured.example", wantCmd: "user@example.com",
		},
		{
			name:     "port-looking command argument",
			args:     []string{"ssh", "configured.example", "-p", "2222"},
			wantHost: "configured.example", wantCmd: "-p 2222",
		},
		{
			name:     "identity-looking command argument",
			args:     []string{"ssh", "configured.example", "-i", "key"},
			wantHost: "configured.example", wantCmd: "-i key",
		},
		{
			name:     "verbose-looking command argument",
			args:     []string{"ssh", "configured.example", "-v"},
			wantHost: "configured.example", wantCmd: "-v",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, cmd := ParseSSHArgs(tt.args)
			if cfg.Host != tt.wantHost {
				t.Errorf("Host = %q, want %q", cfg.Host, tt.wantHost)
			}
			if cfg.Port != tt.wantPort {
				t.Errorf("Port = %q, want %q", cfg.Port, tt.wantPort)
			}
			if cfg.KeyPath != tt.wantKeyPath {
				t.Errorf("KeyPath = %q, want %q", cfg.KeyPath, tt.wantKeyPath)
			}
			if cmd != tt.wantCmd {
				t.Errorf("command = %q, want %q", cmd, tt.wantCmd)
			}
		})
	}
}

func TestParseSSHArgsBareHost(t *testing.T) {
	t.Run("bare host name", func(t *testing.T) {
		cfg, cmd := ParseSSHArgs([]string{"ssh", "esxi"})
		if cfg.Host != "esxi" {
			t.Errorf("Host = %q, want esxi", cfg.Host)
		}
		if cfg.User != "root" {
			t.Errorf("User = %q, want root (default)", cfg.User)
		}
		if cmd != "" {
			t.Errorf("cmd = %q, want empty", cmd)
		}
	})
	t.Run("bare host name with command", func(t *testing.T) {
		cfg, cmd := ParseSSHArgs([]string{"ssh", "esxi", "uname", "-a"})
		if cfg.Host != "esxi" {
			t.Errorf("Host = %q, want esxi", cfg.Host)
		}
		if cmd != "uname -a" {
			t.Errorf("cmd = %q, want %q", cmd, "uname -a")
		}
	})
	t.Run("user@host wins over bare token order", func(t *testing.T) {
		cfg, _ := ParseSSHArgs([]string{"ssh", "root@192.168.249.249", "ls"})
		if cfg.Host != "192.168.249.249" || cfg.User != "root" {
			t.Errorf("User=%q Host=%q, want root/192.168.249.249", cfg.User, cfg.Host)
		}
	})
	t.Run("token with whitespace is not a host", func(t *testing.T) {
		cfg, _ := ParseSSHArgs([]string{"ssh", "uname -a"})
		if cfg.Host != "" {
			t.Errorf("Host = %q, want empty (command, not a host)", cfg.Host)
		}
	})
	t.Run("flag-like token is not a host", func(t *testing.T) {
		cfg, _ := ParseSSHArgs([]string{"ssh", "-unknown"})
		if cfg.Host != "" {
			t.Errorf("Host = %q, want empty (flag, not a host)", cfg.Host)
		}
	})
}

func TestParseSSHArgsBackground(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		wantBackground bool
		wantCmd        string
	}{
		{
			name:    "flag absent",
			args:    []string{"ssh", "root@1.2.3.4", "./server"},
			wantCmd: "./server",
		},
		{
			name:           "--bg before host",
			args:           []string{"ssh", "--bg", "root@1.2.3.4", "./server"},
			wantBackground: true, wantCmd: "./server",
		},
		{
			name:           "-bg shorthand after host",
			args:           []string{"ssh", "root@1.2.3.4", "-bg", "./server"},
			wantBackground: true, wantCmd: "./server",
		},
		{
			name:           "--bg with -o and -p options",
			args:           []string{"ssh", "-o", "StrictHostKeyChecking=no", "-p", "2222", "--bg", "root@1.2.3.4", "cd /app && ./svc > /tmp/svc.log 2>&1"},
			wantBackground: true, wantCmd: "cd /app && ./svc > /tmp/svc.log 2>&1",
		},
		{
			name:    "flag-like text inside the command is untouched",
			args:    []string{"ssh", "root@1.2.3.4", "echo --bg"},
			wantCmd: "echo --bg",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, cmd := ParseSSHArgs(tt.args)
			if cfg.Background != tt.wantBackground {
				t.Errorf("Background = %v, want %v", cfg.Background, tt.wantBackground)
			}
			if cmd != tt.wantCmd {
				t.Errorf("command = %q, want %q", cmd, tt.wantCmd)
			}
			if cfg.Host != "1.2.3.4" {
				t.Errorf("Host = %q, want 1.2.3.4", cfg.Host)
			}
		})
	}
}
