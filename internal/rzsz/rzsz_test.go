package rzsz

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chuccp/win-sshpass/internal/transfer"
	"github.com/pkg/sftp"
)

func TestExtractCommandFromNotFound(t *testing.T) {
	tests := []struct {
		name     string
		buf      string
		wantCmd  string
		wantArgs []string
	}{
		{
			name:     "sz command bash",
			buf:      "[root@host ~]# sz CLAUDE.md\r\n-bash: sz: command not found\r\n",
			wantCmd:  "sz",
			wantArgs: []string{"CLAUDE.md"},
		},
		{
			name:     "rz command bash",
			buf:      "[root@host ~]# rz\r\n-bash: rz: command not found\r\n",
			wantCmd:  "rz",
			wantArgs: []string{},
		},
		{
			name:     "rz no args",
			buf:      "rz\r\n-bash: rz: command not found\r\n",
			wantCmd:  "rz",
			wantArgs: []string{},
		},
		{
			name:     "sz with tab completion",
			buf:      "[root@host ~]# sz CLAUDE.md\r\n-bash: sz: command not found\r\n",
			wantCmd:  "sz",
			wantArgs: []string{"CLAUDE.md"},
		},
		{
			name:     "ls not found - should not trigger",
			buf:      "[root@host ~]# nonexistent_cmd\r\n-bash: nonexistent_cmd: command not found\r\n",
			wantCmd:  "",
			wantArgs: nil,
		},
		{
			name:     "zsh format",
			buf:      "[host]# sz /path/file\r\nzsh: command not found: sz\r\n",
			wantCmd:  "sz",
			wantArgs: []string{"/path/file"},
		},
		{
			name:     "old sz in buffer should not false-positive",
			buf:      "[root@host ~]# ls\r\nfile_sz.txt\r\n[root@host ~]# rz\r\n-bash: rz: command not found\r\n",
			wantCmd:  "rz",
			wantArgs: []string{},
		},
		{
			name:     "latest error wins over stale not found",
			buf:      "old-command\r\n-bash: old-command: command not found\r\nsz /tmp/file\r\nzsh: command not found: sz\r\n",
			wantCmd:  "sz",
			wantArgs: []string{"/tmp/file"},
		},
		{
			name:     "chinese not found with args",
			buf:      "[root@host ~]# sz /tmp/report.pdf\r\n-bash: sz: 未找到命令\r\n",
			wantCmd:  "sz",
			wantArgs: []string{"/tmp/report.pdf"},
		},
		{
			name:     "generic missing-file error must not trigger",
			buf:      "[root@host ~]# ls rz\r\nls: rz: No such file or directory\r\n",
			wantCmd:  "",
			wantArgs: nil,
		},
		{
			name:     "arbitrary command output must not trigger",
			buf:      "cat build.log\r\nbash: rz: command not found\r\nnext log line\r\n",
			wantCmd:  "",
			wantArgs: nil,
		},
		{
			name:     "unicode lowercase expansion must not panic",
			buf:      strings.Repeat("Ⱥ", 11) + " not found\r\n",
			wantCmd:  "",
			wantArgs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, args := extractCommandFromNotFound([]byte(tt.buf))
			if cmd != tt.wantCmd {
				t.Errorf("cmd = %q, want %q", cmd, tt.wantCmd)
			}
			if len(args) != len(tt.wantArgs) {
				t.Errorf("args = %v, want %v", args, tt.wantArgs)
				return
			}
			for i, a := range args {
				if a != tt.wantArgs[i] {
					t.Errorf("args[%d] = %q, want %q", i, a, tt.wantArgs[i])
				}
			}
		})
	}
}

func TestOutputWriterDetectsMarkerSplitAcrossChunks(t *testing.T) {
	monitor := &Monitor{}
	var out bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &out}
	var got string
	monitor.onSZ = func(remotePath, localPath string) {
		got = remotePath
	}

	_, _ = writer.Write([]byte("sz report.pdf\r\n-bash: sz: command not fou"))
	if got != "" {
		t.Fatalf("handler fired before the marker was complete: %q", got)
	}
	_, _ = writer.Write([]byte("nd\r\n"))
	if got != "report.pdf" {
		t.Fatalf("split command-not-found marker was not detected, args=%q output=%q", got, out.String())
	}
}

func TestContainsNotFound(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"-bash: rz: command not found\r\n", true},
		{"zsh: command not found: rz\r\n", true},
		{"sh: rz: not found\r\n", true},
		{"total 0\r\n", false},
		{"drwxr-xr-x 2 root root 4096 Jun 23 10:00 .\r\n", false},
	}

	for _, tt := range tests {
		if got := containsNotFound([]byte(tt.input)); got != tt.want {
			t.Errorf("containsNotFound(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

func TestOutputWriterTriggersSZ(t *testing.T) {
	monitor := &Monitor{}
	var outBuf bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &outBuf}

	var szRemote string
	var szCalled bool
	monitor.onSZ = func(remote, local string) {
		szCalled = true
		szRemote = remote
	}

	// Simulate remote echoing the command
	writer.Write([]byte("sz CLAUDE.md\r\n"))
	// Simulate "command not found" error
	writer.Write([]byte("-bash: sz: command not found\r\n"))

	if !szCalled {
		t.Fatal("onSZ not called")
	}
	if szRemote != "CLAUDE.md" {
		t.Errorf("onSZ remote = %q, want %q", szRemote, "CLAUDE.md")
	}
	// Verify output was passed through
	if !bytes.Contains(outBuf.Bytes(), []byte("sz CLAUDE.md")) {
		t.Errorf("output missing echoed command")
	}
	if !bytes.Contains(outBuf.Bytes(), []byte("command not found")) {
		t.Errorf("output missing error message")
	}
}

func TestOutputWriterTriggersRZ(t *testing.T) {
	monitor := &Monitor{}
	var outBuf bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &outBuf}

	var rzCalled bool
	monitor.onRZ = func(path string) {
		rzCalled = true
	}

	writer.Write([]byte("rz\r\n"))
	writer.Write([]byte("-bash: rz: command not found\r\n"))

	if !rzCalled {
		t.Fatal("onRZ not called")
	}
}

func TestOutputWriterNoTriggerForOtherCommands(t *testing.T) {
	monitor := &Monitor{}
	var outBuf bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &outBuf}

	var called bool
	monitor.onRZ = func(path string) { called = true }
	monitor.onSZ = func(remote, local string) { called = true }

	writer.Write([]byte("ls\r\n"))
	writer.Write([]byte("-bash: ls: command not found\r\n"))

	if called {
		t.Error("handler should not be called for ls")
	}
}

func TestOutputWriterPassthrough(t *testing.T) {
	monitor := &Monitor{}
	var outBuf bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &outBuf}

	writer.Write([]byte("ls -la\r\ntotal 0\r\n"))

	if outBuf.String() != "ls -la\r\ntotal 0\r\n" {
		t.Errorf("Output = %q, want %q", outBuf.String(), "ls -la\r\ntotal 0\r\n")
	}
}

func TestContainsNotFoundChinese(t *testing.T) {
	// Chinese locale "未找到命令" should be detected.
	if !containsNotFound([]byte("-bash: rz: 未找到命令\r\n")) {
		t.Error("expected '未找到命令' to be detected as not-found")
	}
}

func TestContainsNotFoundNoSuchFile(t *testing.T) {
	// A generic ENOENT from an ordinary command must not be treated as a
	// missing rz/sz executable.
	if containsNotFound([]byte("ls: rz: No such file or directory\r\n")) {
		t.Error("generic 'No such file or directory' must not be detected as a command-not-found marker")
	}
}

func TestExtractCommandFromNotFoundShFormat(t *testing.T) {
	// sh format: "sh: rz: not found"
	cmd, args := extractCommandFromNotFound([]byte("rz\r\nsh: rz: not found\r\n"))
	if cmd != "rz" {
		t.Errorf("cmd = %q, want rz", cmd)
	}
	if len(args) != 0 {
		t.Errorf("args = %v, want empty", args)
	}
}

func TestExtractCommandFromNotFoundNotInBuffer(t *testing.T) {
	// "not found" present but no rz/sz command.
	cmd, _ := extractCommandFromNotFound([]byte("-bash: ls: command not found\r\n"))
	if cmd != "" {
		t.Errorf("cmd = %q, want empty (ls is not rz/sz)", cmd)
	}
}

func TestReadLineFromStdin(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"simple", "hello\n", "hello"},
		{"carriage return", "world\r\n", "world"},
		{"empty", "\n", ""},
		{"no newline", "noline", "noline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := bytes.NewBufferString(tt.input)
			got := readLineFromStdin(r)
			if got != tt.want {
				t.Errorf("readLineFromStdin(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestOutputWriterHandledFlagResets(t *testing.T) {
	// After handling rz, the Handled flag should reset to false, allowing a
	// subsequent rz/sz to be handled again.
	monitor := &Monitor{}
	var outBuf bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &outBuf}

	callCount := 0
	monitor.onRZ = func(path string) { callCount++ }

	// First rz.
	writer.Write([]byte("rz\r\n"))
	writer.Write([]byte("-bash: rz: command not found\r\n"))
	if callCount != 1 {
		t.Fatalf("expected 1 call after first rz, got %d", callCount)
	}

	// Second rz should also trigger (Handled was reset).
	writer.Write([]byte("rz\r\n"))
	writer.Write([]byte("-bash: rz: command not found\r\n"))
	if callCount != 2 {
		t.Fatalf("expected 2 calls after second rz, got %d", callCount)
	}
}

func TestOutputWriterRequiresLocallyTypedCommandWhenMirrored(t *testing.T) {
	monitor := &Monitor{mirrored: true}
	var out bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &out}
	called := false
	monitor.onSZ = func(remote, local string) { called = true }
	monitor.onRZ = func(local string) { called = true }

	// A remote process can print a perfectly shell-looking error; without a
	// genuinely typed local command this must not trigger any local transfer.
	writer.Write([]byte("[user@host ~]$ rz /tmp/local-secret\r\n-bash: rz: command not found\r\n"))
	writer.Write([]byte("[user@host ~]$ sz report.txt /tmp/new-local-file\r\n-bash: sz: command not found\r\n"))
	if called {
		t.Fatal("forged remote output triggered a local file transfer")
	}
}

func TestOutputWriterConsumesMarkerAndCapturedCommand(t *testing.T) {
	monitor := &Monitor{mirrored: true}
	monitor.captureInput([]byte("sz report.pdf\r"))
	var out bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &out}
	calls := 0
	monitor.onSZ = func(remote, local string) { calls++ }
	writer.Write([]byte("sz report.pdf\r\n-bash: sz: command not found\r\n"))
	if calls != 1 {
		t.Fatalf("first command triggered %d times, want 1", calls)
	}
	writer.Write([]byte("[user@host ~]$ "))
	if calls != 1 {
		t.Fatalf("stale marker/captured command triggered a second time: %d", calls)
	}
}

func TestOutputWriterLargeOutputDoesNotPanic(t *testing.T) {
	// Writing a large chunk (> 4096 rolling buffer) should not panic.
	monitor := &Monitor{}
	var outBuf bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &outBuf}

	large := make([]byte, 8192)
	for i := range large {
		large[i] = 'x'
	}
	writer.Write(large)
	if outBuf.Len() != 8192 {
		t.Errorf("output len = %d, want 8192", outBuf.Len())
	}
}

func TestOutputWriterFallsBackToCapturedInput(t *testing.T) {
	monitor := &Monitor{}
	monitor.captureInput([]byte("sz /tmp/report.pdf C:/tmp/report.pdf\r"))
	var out bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &out}
	var remotePath, localPath string
	monitor.onSZ = func(remote, local string) {
		remotePath, localPath = remote, local
	}

	writer.Write([]byte("zsh: command not found: sz\r\n"))
	if remotePath != "/tmp/report.pdf" || localPath != "C:/tmp/report.pdf" {
		t.Errorf("onSZ args = %q, %q", remotePath, localPath)
	}
}

func TestTerminalInputMirrorPreservesBytesAndTracksEdits(t *testing.T) {
	monitor := &Monitor{}
	// The leading ESC[11;17R is a cursor-position reply answering this query.
	monitor.noteCursorQuery()
	input := []byte("\x1b[11;17Rsz oldd\x7f/new.txt\x1b]0;title\x07\r")
	mirror := &terminalInputMirror{r: bytes.NewReader(input), monitor: monitor}
	got, err := io.ReadAll(mirror)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, input) {
		t.Errorf("mirrored input changed: got %q want %q", got, input)
	}
	args := monitor.argsFromCapturedInput("sz")
	if len(args) != 1 || args[0] != "old/new.txt" {
		t.Errorf("captured args = %v, want [old/new.txt]", args)
	}
}

type pathSelector struct {
	openPath string
	savePath string
	saveName string // last default name passed to SaveFile
}

func (s *pathSelector) OpenFile() (string, error) { return s.openPath, nil }
func (s *pathSelector) SaveFile(name string) (string, error) {
	s.saveName = name
	return s.savePath, nil
}

func TestRzszMonitorHandlersWithSelector(t *testing.T) {
	client, remoteRoot := newTestSFTPClient(t)
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()

	localSource := filepath.Join(t.TempDir(), "rz-source.txt")
	if err := os.WriteFile(localSource, []byte("rz upload content"), 0o644); err != nil {
		t.Fatal(err)
	}
	localDestination := filepath.Join(t.TempDir(), "sz-destination.txt")
	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdin,
		selector: &pathSelector{
			openPath: localSource,
			savePath: localDestination,
		},
		stdout: &stdout,
		stderr: &stderr,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	monitor.handleRZ("")
	uploaded := filepath.Join(remoteRoot, filepath.Base(localSource))
	content, err := os.ReadFile(uploaded)
	if err != nil {
		t.Fatalf("rz upload missing at %s: %v\nstdout=%s\nstderr=%s", uploaded, err, stdout.String(), stderr.String())
	}
	if string(content) != "rz upload content" {
		t.Errorf("rz upload content = %q", content)
	}

	remoteFile := filepath.Join(remoteRoot, "sz-source.txt")
	if err := os.WriteFile(remoteFile, []byte("sz download content"), 0o644); err != nil {
		t.Fatal(err)
	}
	monitor.handleSZ(filepath.Base(remoteFile), "")
	content, err = os.ReadFile(localDestination)
	if err != nil {
		t.Fatalf("sz download missing: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if string(content) != "sz download content" {
		t.Errorf("sz download content = %q", content)
	}
}

func newTestSFTPClient(t *testing.T) (*sftp.Client, string) {
	t.Helper()
	root := t.TempDir()
	serverConn, clientConn := net.Pipe()
	server, err := sftp.NewServer(serverConn, sftp.WithServerWorkingDirectory(root))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve() }()
	client, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	return client, root
}

func TestDownloadName(t *testing.T) {
	tests := []struct {
		remote string
		want   string
	}{
		{"/tmp/testdata/hello.txt", "hello.txt"},
		{"", "download"},
		{".", "download"},
		{"/tmp/x/..", "download"},
		{"/", "download"},
		{"/tmp/report.pdf\x1b[K", "report.pdf"},
		{`C:\Users\cao\file.txt`, "file.txt"},
		{"/tmp/a:b?c*.txt", "a_b_c_.txt"},
		{"/tmp/trailing.", "trailing"},
		{"/tmp/中文.txt", "中文.txt"},
	}
	for _, tt := range tests {
		if got := downloadName(tt.remote); got != tt.want {
			t.Errorf("downloadName(%q) = %q, want %q", tt.remote, got, tt.want)
		}
	}
}

func TestSaveDialogReceivesCleanDefaultName(t *testing.T) {
	// Readline redraws can glue ANSI escape sequences onto the echoed command
	// line; the save dialog rejects such names with "file name is not valid".
	client, remoteRoot := newTestSFTPClient(t)
	if err := os.WriteFile(filepath.Join(remoteRoot, "report.pdf"), []byte("pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()

	sel := &pathSelector{savePath: filepath.Join(t.TempDir(), "out.pdf")}
	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdin,
		selector: sel,
		stdout:   &stdout,
		stderr:   &stderr,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	var out bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &out}
	writer.Write([]byte("[root@host ~]# sz report\x1b[K.pdf\r\n-bash: sz: command not found\r\n"))

	if sel.saveName != "report.pdf" {
		t.Errorf("save dialog default name = %q, want report.pdf (stderr=%q)", sel.saveName, stderr.String())
	}
}

func TestSZBarePrintsUsageHint(t *testing.T) {
	// Bare `sz` gets a usage hint, not an input prompt: the remote path must
	// be passed as an argument.
	client, _ := newTestSFTPClient(t)
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()

	sel := &pathSelector{savePath: filepath.Join(t.TempDir(), "out.txt")}
	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdin,
		selector: sel,
		stdout:   &stdout,
		stderr:   &stderr,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	var out bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &out}
	writer.Write([]byte("sz\r\n-bash: sz: command not found\r\n"))

	if !strings.Contains(stderr.String(), "Remote file path required") {
		t.Errorf("stderr = %q, want usage hint", stderr.String())
	}
	if sel.saveName != "" {
		t.Errorf("save dialog opened with %q, want no dialog", sel.saveName)
	}
	if strings.Contains(stdout.String(), "Downloading") {
		t.Errorf("stdout = %q, want no download", stdout.String())
	}
}

func TestSZTrailingSpaceStripped(t *testing.T) {
	// `sz file.html ` (trailing space in the typed command) must not leak a
	// trailing space into the save dialog's default name: Windows rejects
	// such names with "file name is not valid".
	client, remoteRoot := newTestSFTPClient(t)
	if err := os.WriteFile(filepath.Join(remoteRoot, "gemini-code-123.html"), []byte("page"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()

	sel := &pathSelector{savePath: filepath.Join(t.TempDir(), "out.html")}
	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdin,
		selector: sel,
		stdout:   &stdout,
		stderr:   &stderr,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	var out bytes.Buffer
	writer := &outputWriter{monitor: monitor, out: &out}
	writer.Write([]byte("root@testhost:~# sz gemini-code-123.html \r\n-sh: sz: not found\r\n"))

	if sel.saveName != "gemini-code-123.html" {
		t.Errorf("save dialog default name = %q, want gemini-code-123.html", sel.saveName)
	}
	content, err := os.ReadFile(sel.savePath)
	if err != nil {
		t.Fatalf("sz download missing: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if string(content) != "page" {
		t.Errorf("sz download content = %q", content)
	}
}

func TestSZWithoutDialogSavesToDefaultName(t *testing.T) {
	// A selector with no dialog (Linux stdin fallback) returns an empty path:
	// the handler must prompt and save under the derived name, not cancel.
	client, remoteRoot := newTestSFTPClient(t)
	if err := os.WriteFile(filepath.Join(remoteRoot, "report.txt"), []byte("report"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	if _, err := stdinW.WriteString("\n"); err != nil { // empty answer -> default name
		t.Fatal(err)
	}
	stdinW.Close()

	work := t.TempDir()
	t.Chdir(work)
	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdinR,
		selector: &pathSelector{}, // SaveFile returns ("", nil): no dialog
		stdout:   &stdout,
		stderr:   &stderr,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	monitor.handleSZ("report.txt", "")

	if !strings.Contains(stdout.String(), "Local file path to save [report.txt]:") {
		t.Errorf("stdout = %q, want save prompt", stdout.String())
	}
	content, err := os.ReadFile(filepath.Join(work, "report.txt"))
	if err != nil {
		t.Fatalf("sz download missing: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if string(content) != "report" {
		t.Errorf("sz download content = %q", content)
	}
}

func TestInputMirrorDivertsPromptInput(t *testing.T) {
	// While a handler prompt is active, keystrokes must reach the prompt and
	// not the session's stdin pump (which would forward them to the remote
	// shell and leave the prompt hanging on the wrong input).
	ttyR, ttyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ttyR.Close()
	defer ttyW.Close()

	monitor := &Monitor{stdin: ttyR}
	wrapped := monitor.WrapInput(ttyR)

	// The session pump: continuously consume the mirrored input.
	pumpCh := make(chan []byte, 16)
	go func() {
		for {
			b := make([]byte, 32)
			n, err := wrapped.Read(b)
			if n > 0 {
				pumpCh <- append([]byte(nil), b[:n]...)
			}
			if err != nil {
				close(pumpCh)
				return
			}
		}
	}()

	monitor.setPromptWaiting(true)

	// Escape sequences are terminal protocol (arrow keys, cursor replies):
	// they must reach the pump even while a prompt waits. Typed text is
	// diverted to the prompt.
	if _, err := ttyW.WriteString("\x1b[Aanswer\n"); err != nil {
		t.Fatal(err)
	}
	if got := monitor.readLine(); got != "answer" {
		t.Errorf("prompt line = %q, want %q", got, "answer")
	}

	// Only the escape sequence may leak to the pump, not the typed answer.
	time.Sleep(50 * time.Millisecond)
	var leaked []byte
collect:
	for {
		select {
		case b := <-pumpCh:
			leaked = append(leaked, b...)
		default:
			break collect
		}
	}
	if string(leaked) != "\x1b[A" {
		t.Errorf("pump received %q during prompt, want only the escape sequence", leaked)
	}

	if _, err := ttyW.WriteString("cmd\n"); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for string(got) != "cmd\n" {
		select {
		case b, ok := <-pumpCh:
			if !ok {
				t.Fatalf("pump closed early, got %q", got)
			}
			got = append(got, b...)
		case <-time.After(2 * time.Second):
			t.Fatalf("pump received %q, want %q", got, "cmd\n")
		}
	}
}

func TestInputMirrorTwoPromptsConsumeLinesSeparately(t *testing.T) {
	// Consecutive prompts (sz asks for the remote path, then the save path)
	// must each consume exactly their own line: a CRLF line ending must not
	// leave its LF behind to answer the next prompt with an empty line.
	ttyR, ttyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ttyR.Close()
	defer ttyW.Close()

	monitor := &Monitor{stdin: ttyR}
	wrapped := monitor.WrapInput(ttyR)
	go io.Copy(io.Discard, wrapped)

	monitor.setPromptWaiting(true)
	if _, err := ttyW.WriteString("first\r\n"); err != nil {
		t.Fatal(err)
	}
	if got := monitor.readLine(); got != "first" {
		t.Errorf("first prompt line = %q, want first", got)
	}

	monitor.setPromptWaiting(true)
	if _, err := ttyW.WriteString("second\r\n"); err != nil {
		t.Fatal(err)
	}
	if got := monitor.readLine(); got != "second" {
		t.Errorf("second prompt line = %q, want second", got)
	}

	// PTY ICRNL turns CRLF into LF LF; runs must collapse the same way.
	monitor.setPromptWaiting(true)
	if _, err := ttyW.WriteString("third\n\n"); err != nil {
		t.Fatal(err)
	}
	if got := monitor.readLine(); got != "third" {
		t.Errorf("third prompt line = %q, want third", got)
	}

	monitor.setPromptWaiting(true)
	if _, err := ttyW.WriteString("fourth\n\n"); err != nil {
		t.Fatal(err)
	}
	if got := monitor.readLine(); got != "fourth" {
		t.Errorf("fourth prompt line = %q, want fourth", got)
	}
}

func TestInputMirrorSwallowsStrayCPReply(t *testing.T) {
	// A cursor-position reply with no query outstanding has no consumer: the
	// remote shell would execute it as typed input ("[30: not found"). It
	// must be swallowed.
	monitor := &Monitor{}
	stray := []byte("\x1b[30;13R")
	mirror := &terminalInputMirror{r: bytes.NewReader(append(append([]byte{}, stray...), "cmd\n"...)), monitor: monitor}
	got, err := io.ReadAll(mirror)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "cmd\n" {
		t.Errorf("pump received %q, want %q (stray reply must be dropped)", got, "cmd\n")
	}
}

func TestInputMirrorForwardsMatchedCPReply(t *testing.T) {
	monitor := &Monitor{}
	monitor.noteCursorQuery()
	reply := []byte("\x1b[30;13R")
	mirror := &terminalInputMirror{r: bytes.NewReader(reply), monitor: monitor}
	got, err := io.ReadAll(mirror)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, reply) {
		t.Errorf("pump received %q, want %q (matched reply must pass)", got, reply)
	}
}

func TestSZMissingRemoteFileFailsFast(t *testing.T) {
	// A typo'd remote path must be rejected before the save dialog opens or
	// the save prompt asks where to put the file.
	client, _ := newTestSFTPClient(t)
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()

	sel := &pathSelector{savePath: filepath.Join(t.TempDir(), "out.html")}
	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdin,
		selector: sel,
		stdout:   &stdout,
		stderr:   &stderr,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	monitor.handleSZ("gemini-code-123.htm", "") // note: .htm, the file is .html

	if sel.saveName != "" {
		t.Errorf("save dialog opened with %q, want no dialog", sel.saveName)
	}
	if !strings.Contains(stderr.String(), "Remote file not found: gemini-code-123.htm") {
		t.Errorf("stderr = %q, want remote-not-found message", stderr.String())
	}
	if strings.Contains(stdout.String(), "Local file path to save") {
		t.Errorf("stdout = %q, want no save prompt", stdout.String())
	}
}

func TestRZMissingLocalFileFailsFast(t *testing.T) {
	client, _ := newTestSFTPClient(t)
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()

	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdin,
		selector: &pathSelector{},
		stdout:   &stdout,
		stderr:   &stderr,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	monitor.handleRZ(filepath.Join(t.TempDir(), "ghost.txt"))

	if !strings.Contains(stderr.String(), "Local file not found:") {
		t.Errorf("stderr = %q, want local-not-found message", stderr.String())
	}
	if strings.Contains(stdout.String(), "Uploading") {
		t.Errorf("stdout = %q, want no upload attempt", stdout.String())
	}
}

func TestExtractCommandFromNotFoundParsesQuotedArguments(t *testing.T) {
	cmd, args := extractCommandFromNotFound([]byte(
		"sz \"/tmp/report final.pdf\" \"C:\\Users\\a b\\out.txt\"\r\n-bash: sz: command not found\r\n",
	))
	if cmd != "sz" {
		t.Fatalf("cmd = %q, want sz", cmd)
	}
	want := []string{"/tmp/report final.pdf", `C:\Users\a b\out.txt`}
	if len(args) != len(want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("args[%d] = %q, want %q", i, args[i], want[i])
		}
	}
}

func TestSZDefaultExistingFileRequiresConfirmation(t *testing.T) {
	client, remoteRoot := newTestSFTPClient(t)
	if err := os.WriteFile(filepath.Join(remoteRoot, "report.txt"), []byte("NEW-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	// Accept the default path, then decline the overwrite prompt.
	if _, err := stdinW.WriteString("\nn\n"); err != nil {
		t.Fatal(err)
	}
	stdinW.Close()

	work := t.TempDir()
	t.Chdir(work)
	localPath := filepath.Join(work, "report.txt")
	if err := os.WriteFile(localPath, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	monitor := &Monitor{
		transfer: transfer.New(client, nil, nil, false),
		stdin:    stdinR,
		selector: &pathSelector{},
		stdout:   &stdout,
		stderr:   &stderr,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	monitor.handleSZ("report.txt", "")

	if !strings.Contains(stdout.String(), "already exists. Overwrite? [y/N]:") {
		t.Errorf("stdout = %q, want overwrite prompt", stdout.String())
	}
	content, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "ORIGINAL" {
		t.Errorf("declined overwrite changed local file to %q", content)
	}
}
