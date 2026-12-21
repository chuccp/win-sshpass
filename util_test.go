package sshpass

import (
	"fmt"
	"strings"
	"testing"
)

type testExitStatusError struct {
	code int
}

func (e testExitStatusError) Error() string {
	return "remote command failed"
}

func (e testExitStatusError) ExitStatus() int {
	return e.code
}

func TestExitCodeFromError(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", testExitStatusError{code: 7})

	code, ok := ExitCodeFromError(err)
	if !ok {
		t.Fatal("expected exit status error to be detected")
	}
	if code != 7 {
		t.Fatalf("code = %d, want 7", code)
	}
}

func TestExitCodeFromErrorNotMatched(t *testing.T) {
	code, ok := ExitCodeFromError(fmt.Errorf("plain error"))
	if ok {
		t.Fatal("should not match plain error")
	}
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
}

func TestCleanRemotePath(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"double slash prefix", "//tmp/file", "/tmp/file"},
		{"normal path", "/home/user/file.txt", "/home/user/file.txt"},
		{"single slash", "/tmp/file", "/tmp/file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CleanRemotePath(tt.input)
			if err != nil {
				t.Fatalf("CleanRemotePath(%q) error = %v", tt.input, err)
			}
			if got != tt.want {
				t.Errorf("CleanRemotePath(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCleanRemotePathWindowsError(t *testing.T) {
	// A Windows-style local path (Git Bash conversion) should return an error
	// instead of terminating the process.
	_, err := CleanRemotePath("C:/Users/someone/tmp/file")
	if err == nil {
		t.Fatal("expected error for Windows-looking remote path")
	}
}

func TestParseUserHostPath(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantUser string
		wantHost string
		wantPath string
	}{
		{"simple", "root@host:/tmp/file", "root", "host", "/tmp/file"},
		{"no path", "root@host", "root", "host", ""},
		{"ipv6", "root@[::1]:/tmp", "root", "[::1]", "/tmp"},
		{"ipv6 no path", "root@[2001:db8::1]", "root", "[2001:db8::1]", ""},
		{"no at sign", "host:path", "", "", ""},
		{"empty", "", "", "", ""},
		{"@ at start", "@host:path", "", "", ""},
		{"ipv6 with path no trailing", "user@[::1]:/var/log", "user", "[::1]", "/var/log"},
		{"user host with colon in path", "root@host:/a:b", "root", "host", "/a:b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			user, host, p := ParseUserHostPath(tt.input)
			if user != tt.wantUser {
				t.Errorf("user = %q, want %q", user, tt.wantUser)
			}
			if host != tt.wantHost {
				t.Errorf("host = %q, want %q", host, tt.wantHost)
			}
			if p != tt.wantPath {
				t.Errorf("path = %q, want %q", p, tt.wantPath)
			}
		})
	}
}

func TestJoinArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"multiple", []string{"a", "b", "c"}, "a b c"},
		{"single", []string{"only"}, "only"},
		{"empty", []string{}, ""},
		{"with flags", []string{"-la", "/tmp"}, "-la /tmp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := JoinArgs(tt.args); got != tt.want {
				t.Errorf("JoinArgs(%v) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "ls -la /tmp", "'ls -la /tmp'"},
		{"empty", "", "''"},
		{"embedded single quote", "echo 'hi'", `'echo '\''hi'\'''`},
		{"double quotes untouched", `echo "a b"`, `'echo "a b"'`},
		{"newlines preserved", "echo a\necho b", "'echo a\necho b'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ShellQuote(tt.in); got != tt.want {
				t.Errorf("ShellQuote(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestBackgroundCommand(t *testing.T) {
	const cmd = "cd /app && ./server > /tmp/server.log 2>&1"
	got := BackgroundCommand(cmd)

	// The original command must be passed through shell-quoted, once per branch.
	quoted := ShellQuote(cmd)
	if n := strings.Count(got, quoted); n != 2 {
		t.Errorf("command should appear quoted in both branches, got %d occurrences:\n%s", n, got)
	}
	// setsid branch first, nohup fallback (for systems without setsid, e.g. macOS).
	if !strings.Contains(got, "if command -v setsid >/dev/null 2>&1; then setsid sh -c ") {
		t.Errorf("missing setsid branch:\n%s", got)
	}
	if !strings.Contains(got, "else nohup sh -c ") {
		t.Errorf("missing nohup fallback:\n%s", got)
	}
	if !strings.HasSuffix(got, "& fi") {
		t.Errorf("wrapped command should end with a background job inside the if, got:\n%s", got)
	}
	// Every stream redirected, so the SSH channel can reach EOF and the client
	// returns instead of waiting for the service to exit.
	if n := strings.Count(got, "</dev/null >/dev/null 2>&1 &"); n != 2 {
		t.Errorf("both branches must redirect stdin/stdout/stderr, got %d:\n%s", n, got)
	}
}

func TestBackgroundCommandEscapesQuotes(t *testing.T) {
	got := BackgroundCommand("echo 'hi' > /tmp/out")
	if !strings.Contains(got, `'echo '\''hi'\'' > /tmp/out'`) {
		t.Errorf("embedded single quote not escaped:\n%s", got)
	}
}

func TestSplitPaths(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []string
		wantErr bool
	}{
		{"single path", "/tmp/file.txt", []string{"/tmp/file.txt"}, false},
		{"comma separated", "/a.txt,/b.txt", []string{"/a.txt", "/b.txt"}, false},
		{"space separated simple", "a.txt b.txt", []string{"a.txt", "b.txt"}, false},
		{"space separated with slash errors", "/a.txt /b.txt", nil, true},
		{"comma with spaces trimmed", " a.txt , b.txt ", []string{"a.txt", "b.txt"}, false},
		{"comma trailing empty", "a.txt,,b.txt", []string{"a.txt", "b.txt"}, false},
		{"empty string", "", nil, true},
		{"whitespace only", "   \t", nil, true},
		{"comma only", ",", nil, true},
		{"commas and whitespace only", " , ,, ", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SplitPaths(tt.input, "local")
			if (err != nil) != tt.wantErr {
				t.Fatalf("SplitPaths() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if len(got) != len(tt.want) {
					t.Fatalf("SplitPaths() = %v, want %v", got, tt.want)
				}
				for i := range got {
					if got[i] != tt.want[i] {
						t.Errorf("SplitPaths()[%d] = %q, want %q", i, got[i], tt.want[i])
					}
				}
			}
		})
	}
}
