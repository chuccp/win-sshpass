package webapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sshpass "github.com/chuccp/win-sshpass"
)

type fakeCommandExitError struct {
	code int
}

func (e *fakeCommandExitError) Error() string {
	return fmt.Sprintf("Process exited with status %d", e.code)
}
func (e *fakeCommandExitError) ExitStatus() int { return e.code }

type fakeMCPAsyncCommand struct {
	waitCh     chan struct{}
	waitErr    error
	mu         sync.Mutex
	closeCount int
}

func newFakeMCPAsyncCommand() *fakeMCPAsyncCommand {
	return &fakeMCPAsyncCommand{waitCh: make(chan struct{})}
}

func (c *fakeMCPAsyncCommand) finish(err error) {
	c.waitErr = err
	close(c.waitCh)
}

func (c *fakeMCPAsyncCommand) Wait() error {
	<-c.waitCh
	return c.waitErr
}

func (c *fakeMCPAsyncCommand) Close() error {
	c.mu.Lock()
	c.closeCount++
	c.mu.Unlock()
	return nil
}

func (c *fakeMCPAsyncCommand) closed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeCount
}

type fakeMCPCommandClient struct {
	*fakeWebExecutor
	mu      sync.Mutex
	started []string
	startFn func(command string, stdout, stderr io.Writer) (webCommand, error)
}

func (c *fakeMCPCommandClient) StartCommand(command string, stdout, stderr io.Writer) (webCommand, error) {
	c.mu.Lock()
	c.started = append(c.started, command)
	fn := c.startFn
	c.mu.Unlock()
	if fn == nil {
		return nil, errors.New("no fake command start function")
	}
	return fn(command, stdout, stderr)
}

func (c *fakeMCPCommandClient) startedCommands() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.started...)
}

type mcpCommandTestOutcome struct {
	IsError  bool
	Text     string
	HasState bool
	State    mcpCommandStatus
}

func callMCPCommandToolForTest(t *testing.T, app *webApp, sessionID, name string, arguments any) mcpCommandTestOutcome {
	t.Helper()
	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, mcpToolRequestFor(sessionID, name, arguments))
	if response.Code != http.StatusOK {
		t.Fatalf("%s HTTP status = %d, body = %s", name, response.Code, response.Body.String())
	}
	var envelope struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			IsError           bool            `json:"isError"`
		} `json:"result"`
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("invalid MCP command tool response %q: %v", response.Body.String(), err)
	}
	if envelope.Error != nil {
		t.Fatalf("unexpected JSON-RPC error: %+v", envelope.Error)
	}
	out := mcpCommandTestOutcome{IsError: envelope.Result.IsError, HasState: len(envelope.Result.StructuredContent) > 0}
	for _, content := range envelope.Result.Content {
		out.Text += content.Text
	}
	if out.HasState {
		if err := json.Unmarshal(envelope.Result.StructuredContent, &out.State); err != nil {
			t.Fatalf("invalid command status %q: %v", envelope.Result.StructuredContent, err)
		}
	}
	return out
}

func waitForCommandStatus(t *testing.T, app *webApp, sessionID, jobID, want string) mcpCommandStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		out := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_status", map[string]any{"job_id": jobID})
		if out.IsError {
			t.Fatalf("ssh_exec_status returned an error: %s", out.Text)
		}
		if out.State.Status == want {
			return out.State
		}
		if time.Now().After(deadline) {
			t.Fatalf("command %s status = %q, want %q (last snapshot: %+v)", jobID, out.State.Status, want, out.State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMCPAsyncCommandToolsListed(t *testing.T) {
	client := &fakeMCPCommandClient{fakeWebExecutor: &fakeWebExecutor{}}
	app, _ := newWebTestApp(t, client, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	sessionID := initMCPTransferSession(t, app)

	request := webRequest(http.MethodPost, "/mcp", mcpRequestFor("tools/list", 2, nil), nil)
	request.Header.Set(mcpSessionHeader, sessionID)
	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d", response.Code)
	}
	body := response.Body.String()
	for _, name := range []string{"ssh_exec", "ssh_exec_async", "ssh_exec_status"} {
		if !strings.Contains(body, `"`+name+`"`) {
			t.Errorf("tools/list does not contain %s: %s", name, body)
		}
	}
}

func TestMCPAsyncCommandStreamsOutputAndReturnsExitCode(t *testing.T) {
	handle := newFakeMCPAsyncCommand()
	var stdout, stderr io.Writer
	client := &fakeMCPCommandClient{
		fakeWebExecutor: &fakeWebExecutor{},
		startFn: func(_ string, out, errOut io.Writer) (webCommand, error) {
			stdout, stderr = out, errOut
			return handle, nil
		},
	}
	app, _ := newWebTestApp(t, client, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	sessionID := initMCPTransferSession(t, app)
	const command = "printf 'out-1\\n'; sleep 1; printf 'out-2\\n'; exit 7"

	start := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_async", map[string]any{"command": command})
	if start.IsError || !start.HasState {
		t.Fatalf("ssh_exec_async result = %+v", start)
	}
	jobID := start.State.JobID
	if jobID == "" || start.State.Command != command || start.State.Status != commandRunning ||
		start.State.ExitCode != nil || start.State.FinishedAt != nil || start.State.Stdout != "" || start.State.Stderr != "" {
		t.Fatalf("initial command snapshot = %+v", start.State)
	}

	if _, err := stdout.Write([]byte("out-1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := stderr.Write([]byte("err-1\n")); err != nil {
		t.Fatal(err)
	}
	running := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_status", map[string]any{"job_id": jobID})
	if running.IsError || running.State.Status != commandRunning || running.State.Stdout != "out-1\n" ||
		running.State.Stderr != "err-1\n" || running.State.ExitCode != nil || running.State.FinishedAt != nil {
		t.Fatalf("in-progress command snapshot = %+v (isError=%v text=%s)", running.State, running.IsError, running.Text)
	}

	if _, err := stdout.Write([]byte("out-2\n")); err != nil {
		t.Fatal(err)
	}
	handle.finish(&fakeCommandExitError{code: 7})
	completed := waitForCommandStatus(t, app, sessionID, jobID, commandCompleted)
	if completed.Stdout != "out-1\nout-2\n" || completed.Stderr != "err-1\n" ||
		completed.ExitCode == nil || *completed.ExitCode != 7 || completed.Error != "" ||
		completed.FinishedAt == nil {
		t.Fatalf("completed command snapshot = %+v", completed)
	}
	if handle.closed() != 1 {
		t.Errorf("command handle close count = %d, want 1", handle.closed())
	}
	if got := client.startedCommands(); len(got) != 1 || got[0] != command {
		t.Errorf("started commands = %v, want [%q]", got, command)
	}

	otherSessionID := initMCPTransferSession(t, app)
	if other := callMCPCommandToolForTest(t, app, otherSessionID, "ssh_exec_status", map[string]any{"job_id": jobID}); !other.IsError || !strings.Contains(other.Text, "command job not found") {
		t.Fatalf("another MCP session could read command job %s: %+v", jobID, other)
	}
}

func TestMCPAsyncCommandFailures(t *testing.T) {
	t.Run("start failure returns a tool error", func(t *testing.T) {
		client := &fakeMCPCommandClient{
			fakeWebExecutor: &fakeWebExecutor{},
			startFn: func(string, io.Writer, io.Writer) (webCommand, error) {
				return nil, errors.New("cannot open exec session")
			},
		}
		app, _ := newWebTestApp(t, client, nil)
		app.auto = &sshpass.Config{Host: "example.com"}
		sessionID := initMCPTransferSession(t, app)
		out := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_async", map[string]any{"command": "whoami"})
		if !out.IsError || !strings.Contains(out.Text, "command failed to start: cannot open exec session") {
			t.Fatalf("start failure result = %+v", out)
		}
	})

	t.Run("session failure preserves partial output", func(t *testing.T) {
		handle := newFakeMCPAsyncCommand()
		var stdout io.Writer
		client := &fakeMCPCommandClient{
			fakeWebExecutor: &fakeWebExecutor{},
			startFn: func(_ string, out, _ io.Writer) (webCommand, error) {
				stdout = out
				return handle, nil
			},
		}
		app, _ := newWebTestApp(t, client, nil)
		app.auto = &sshpass.Config{Host: "example.com"}
		sessionID := initMCPTransferSession(t, app)
		start := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_async", map[string]any{"command": "long-running-command"})
		if start.IsError || !start.HasState {
			t.Fatalf("ssh_exec_async result = %+v", start)
		}
		if _, err := stdout.Write([]byte("partial output\n")); err != nil {
			t.Fatal(err)
		}
		handle.finish(errors.New("connection lost"))
		failed := waitForCommandStatus(t, app, sessionID, start.State.JobID, commandFailed)
		if failed.Error != "connection lost" || failed.Stdout != "partial output\n" || failed.ExitCode != nil || failed.FinishedAt == nil {
			t.Fatalf("failed command snapshot = %+v", failed)
		}
		if handle.closed() != 1 {
			t.Errorf("command handle close count = %d, want 1", handle.closed())
		}
	})

	t.Run("argument validation", func(t *testing.T) {
		client := &fakeMCPCommandClient{fakeWebExecutor: &fakeWebExecutor{}}
		app, _ := newWebTestApp(t, client, nil)
		app.auto = &sshpass.Config{Host: "example.com"}
		sessionID := initMCPTransferSession(t, app)
		if out := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_async", map[string]any{}); !out.IsError || !strings.Contains(out.Text, "command is required") {
			t.Errorf("missing command result = %+v", out)
		}
		if out := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_status", map[string]any{}); !out.IsError || !strings.Contains(out.Text, "job_id is required") {
			t.Errorf("missing job_id result = %+v", out)
		}
		if out := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_status", map[string]any{"job_id": "not-a-job"}); !out.IsError || !strings.Contains(out.Text, "command job not found") {
			t.Errorf("unknown job result = %+v", out)
		}
	})
}

func TestMCPAsyncCommandOutputIsBounded(t *testing.T) {
	handle := newFakeMCPAsyncCommand()
	var stdout, stderr io.Writer
	client := &fakeMCPCommandClient{
		fakeWebExecutor: &fakeWebExecutor{},
		startFn: func(_ string, out, errOut io.Writer) (webCommand, error) {
			stdout, stderr = out, errOut
			return handle, nil
		},
	}
	app, _ := newWebTestApp(t, client, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	sessionID := initMCPTransferSession(t, app)
	start := callMCPCommandToolForTest(t, app, sessionID, "ssh_exec_async", map[string]any{"command": "noisy-command"})
	if start.IsError || !start.HasState {
		t.Fatalf("ssh_exec_async result = %+v", start)
	}

	outPayload := strings.Repeat("o", mcpCommandOutputLimit+321)
	errPayload := strings.Repeat("e", mcpCommandOutputLimit+456)
	if n, err := stdout.Write([]byte(outPayload)); err != nil || n != len(outPayload) {
		t.Fatalf("stdout Write = %d, %v; want %d, nil", n, err, len(outPayload))
	}
	if n, err := stderr.Write([]byte(errPayload)); err != nil || n != len(errPayload) {
		t.Fatalf("stderr Write = %d, %v; want %d, nil", n, err, len(errPayload))
	}
	handle.finish(nil)
	final := waitForCommandStatus(t, app, sessionID, start.State.JobID, commandCompleted)
	if len(final.Stdout) != mcpCommandOutputLimit || final.Stdout != outPayload[:mcpCommandOutputLimit] {
		t.Errorf("stdout length = %d, want capped prefix length %d", len(final.Stdout), mcpCommandOutputLimit)
	}
	if len(final.Stderr) != mcpCommandOutputLimit || final.Stderr != errPayload[:mcpCommandOutputLimit] {
		t.Errorf("stderr length = %d, want capped prefix length %d", len(final.Stderr), mcpCommandOutputLimit)
	}
	if !final.StdoutTruncated || !final.StderrTruncated || final.StdoutBytes != int64(len(outPayload)) || final.StderrBytes != int64(len(errPayload)) {
		t.Errorf("truncation metadata = stdout_bytes:%d stderr_bytes:%d stdout_truncated:%v stderr_truncated:%v",
			final.StdoutBytes, final.StderrBytes, final.StdoutTruncated, final.StderrTruncated)
	}
}
