package webapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sshpass "github.com/chuccp/win-sshpass"
)

type fakeTransferHandle struct {
	mu         sync.Mutex
	progress   sshpass.ProgressFunc
	statInfo   os.FileInfo
	statErr    error
	uploadFn   func(localPath, remotePath string, progress sshpass.ProgressFunc) error
	downloadFn func(remotePath, localPath string, progress sshpass.ProgressFunc) error
	opens      int
	closeCount int
	uploads    int
	downloads  int
	lastLocal  string
	lastRemote string
}

func (h *fakeTransferHandle) Upload(localPath, remotePath string) error {
	h.mu.Lock()
	h.uploads++
	h.lastLocal = localPath
	h.lastRemote = remotePath
	fn := h.uploadFn
	progress := h.progress
	h.mu.Unlock()
	return fn(localPath, remotePath, progress)
}

func (h *fakeTransferHandle) Download(remotePath, localPath string) error {
	h.mu.Lock()
	h.downloads++
	h.lastLocal = localPath
	h.lastRemote = remotePath
	fn := h.downloadFn
	progress := h.progress
	h.mu.Unlock()
	return fn(remotePath, localPath, progress)
}

func (h *fakeTransferHandle) Stat(string) (os.FileInfo, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.statInfo, h.statErr
}

func (h *fakeTransferHandle) Close() error {
	h.mu.Lock()
	h.closeCount++
	h.mu.Unlock()
	return nil
}

type fakeMCPTransferClient struct {
	*fakeFileClient
	handle  *fakeTransferHandle
	openErr error
}

func (c *fakeMCPTransferClient) OpenTransfer(progress sshpass.ProgressFunc) (webTransfer, error) {
	if c.openErr != nil {
		return nil, c.openErr
	}
	c.handle.mu.Lock()
	c.handle.progress = progress
	c.handle.opens++
	c.handle.mu.Unlock()
	return c.handle, nil
}

func newFakeMCPTransferClient() (*fakeMCPTransferClient, *fakeTransferHandle) {
	handle := &fakeTransferHandle{
		uploadFn: func(string, string, sshpass.ProgressFunc) error {
			return errors.New("unexpected upload in test")
		},
		downloadFn: func(string, string, sshpass.ProgressFunc) error {
			return errors.New("unexpected download in test")
		},
	}
	return &fakeMCPTransferClient{
		fakeFileClient: &fakeFileClient{fakeWebExecutor: &fakeWebExecutor{}},
		handle:         handle,
	}, handle
}

func initMCPTransferSession(t *testing.T, app *webApp) string {
	t.Helper()
	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, webRequest(http.MethodPost, "/mcp", mcpRequestFor("initialize", 1, map[string]any{
		"protocolVersion": mcpProtocolVersion,
	}), nil))
	if response.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body = %s", response.Code, response.Body.String())
	}
	sessionID := response.Header().Get(mcpSessionHeader)
	if sessionID == "" {
		t.Fatal("initialize did not return an Mcp-Session-Id")
	}
	return sessionID
}

type mcpToolTestOutcome struct {
	IsError  bool
	Text     string
	HasState bool
	State    mcpTransferStatus
}

func decodeMCPToolTestOutcome(t *testing.T, body []byte) mcpToolTestOutcome {
	t.Helper()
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
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("invalid MCP tool response %q: %v", body, err)
	}
	if envelope.Error != nil {
		t.Fatalf("unexpected JSON-RPC error: %+v", envelope.Error)
	}
	out := mcpToolTestOutcome{IsError: envelope.Result.IsError, HasState: len(envelope.Result.StructuredContent) > 0}
	for _, content := range envelope.Result.Content {
		out.Text += content.Text
	}
	if out.HasState {
		if err := json.Unmarshal(envelope.Result.StructuredContent, &out.State); err != nil {
			t.Fatalf("invalid transfer status %q: %v", envelope.Result.StructuredContent, err)
		}
	}
	return out
}

func mcpToolRequestFor(sessionID, name string, arguments any) *http.Request {
	request := webRequest(http.MethodPost, "/mcp", mcpRequestFor("tools/call", 2, map[string]any{
		"name":      name,
		"arguments": arguments,
	}), nil)
	request.Header.Set(mcpSessionHeader, sessionID)
	return request
}

func callMCPToolForTest(t *testing.T, app *webApp, sessionID, name string, arguments any) mcpToolTestOutcome {
	t.Helper()
	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, mcpToolRequestFor(sessionID, name, arguments))
	if response.Code != http.StatusOK {
		t.Fatalf("%s HTTP status = %d, body = %s", name, response.Code, response.Body.String())
	}
	return decodeMCPToolTestOutcome(t, response.Body.Bytes())
}

func waitForTransferStatus(t *testing.T, app *webApp, sessionID, jobID, want string) mcpTransferStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		out := callMCPToolForTest(t, app, sessionID, "sftp_transfer_status", map[string]any{"job_id": jobID})
		if out.IsError {
			t.Fatalf("sftp_transfer_status returned an error: %s", out.Text)
		}
		if out.State.Status == want {
			return out.State
		}
		if time.Now().After(deadline) {
			t.Fatalf("transfer %s status = %q, want %q (last snapshot: %+v)", jobID, out.State.Status, want, out.State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMCPAsyncTransferToolsListed(t *testing.T) {
	client, _ := newFakeMCPTransferClient()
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
	for _, name := range []string{"sftp_upload", "sftp_download", "sftp_transfer_status"} {
		if !strings.Contains(body, `"`+name+`"`) {
			t.Errorf("tools/list does not contain %s: %s", name, body)
		}
	}
}

func TestMCPAsyncUploadProgressAndCompletion(t *testing.T) {
	client, handle := newFakeMCPTransferClient()
	localPath := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(localPath, []byte("upload payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	const remotePath = "/tmp/remote/payload.bin"

	entered := make(chan struct{})
	release := make(chan struct{})
	handle.uploadFn = func(gotLocal, gotRemote string, progress sshpass.ProgressFunc) error {
		if gotLocal != localPath || gotRemote != remotePath {
			return errors.New("unexpected upload paths")
		}
		progress("Uploading payload.bin", 5, 14)
		close(entered)
		<-release
		return nil
	}

	app, _ := newWebTestApp(t, client, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	sessionID := initMCPTransferSession(t, app)

	startCh := make(chan []byte, 1)
	go func() {
		response := httptest.NewRecorder()
		app.Handler().ServeHTTP(response, mcpToolRequestFor(sessionID, "sftp_upload", map[string]any{
			"local_path":  localPath,
			"remote_path": remotePath,
		}))
		startCh <- response.Body.Bytes()
	}()
	var startBody []byte
	select {
	case startBody = <-startCh:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("sftp_upload did not return while the transfer was blocked")
	}
	start := decodeMCPToolTestOutcome(t, startBody)
	if start.IsError || !start.HasState {
		t.Fatalf("sftp_upload result = %+v", start)
	}
	jobID := start.State.JobID
	if jobID == "" || start.State.Direction != transferDirectionUpload || start.State.LocalPath != localPath ||
		start.State.RemotePath != remotePath || start.State.TotalBytes != 14 {
		t.Fatalf("sftp_upload snapshot = %+v", start.State)
	}
	if start.State.Status != transferRunning {
		t.Fatalf("sftp_upload status while blocked = %q, want running", start.State.Status)
	}

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("upload worker did not start")
	}
	running := callMCPToolForTest(t, app, sessionID, "sftp_transfer_status", map[string]any{"job_id": jobID})
	if running.IsError || running.State.Status != transferRunning || running.State.BytesTransferred != 5 ||
		running.State.TotalBytes != 14 || running.State.Percent != 35 || running.State.FinishedAt != nil {
		t.Fatalf("in-progress snapshot = %+v (isError=%v text=%s)", running.State, running.IsError, running.Text)
	}

	// A job is scoped to the MCP session that started it.
	otherSessionID := initMCPTransferSession(t, app)
	if other := callMCPToolForTest(t, app, otherSessionID, "sftp_transfer_status", map[string]any{"job_id": jobID}); !other.IsError {
		t.Fatalf("another MCP session could read transfer job %s: %+v", jobID, other)
	}

	close(release)
	completed := waitForTransferStatus(t, app, sessionID, jobID, transferCompleted)
	if completed.BytesTransferred != 14 || completed.TotalBytes != 14 || completed.Percent != 100 ||
		completed.Error != "" || completed.FinishedAt == nil {
		t.Fatalf("completed snapshot = %+v", completed)
	}
	handle.mu.Lock()
	uploads, downloads, closes := handle.uploads, handle.downloads, handle.closeCount
	handle.mu.Unlock()
	if uploads != 1 || downloads != 0 || closes != 1 {
		t.Errorf("calls uploads=%d downloads=%d closes=%d, want 1, 0, 1", uploads, downloads, closes)
	}
}

func TestMCPAsyncDownloadFailureIsReported(t *testing.T) {
	client, handle := newFakeMCPTransferClient()
	handle.statInfo = fakeFileInfo{name: "remote.bin", size: 200, mode: 0o644}
	handle.downloadFn = func(_ string, _ string, progress sshpass.ProgressFunc) error {
		progress("Downloading remote.bin", 80, 200)
		return errors.New("simulated disk full")
	}
	localPath := filepath.Join(t.TempDir(), "download.bin")

	app, _ := newWebTestApp(t, client, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	sessionID := initMCPTransferSession(t, app)

	start := callMCPToolForTest(t, app, sessionID, "sftp_download", map[string]any{
		"remote_path": "/remote/remote.bin",
		"local_path":  localPath,
	})
	if start.IsError || !start.HasState || start.State.Direction != transferDirectionDownload ||
		start.State.TotalBytes != 200 || start.State.JobID == "" {
		t.Fatalf("sftp_download result = %+v", start)
	}
	failed := waitForTransferStatus(t, app, sessionID, start.State.JobID, transferFailed)
	if failed.Error != "simulated disk full" || failed.BytesTransferred != 80 || failed.Percent != 40 ||
		failed.FinishedAt == nil || failed.TotalBytes != 200 {
		t.Fatalf("failed snapshot = %+v", failed)
	}
	handle.mu.Lock()
	downloads, closes, gotLocal, gotRemote := handle.downloads, handle.closeCount, handle.lastLocal, handle.lastRemote
	handle.mu.Unlock()
	if downloads != 1 || closes != 1 || gotLocal != localPath || gotRemote != "/remote/remote.bin" {
		t.Errorf("download calls=%d closes=%d local=%q remote=%q", downloads, closes, gotLocal, gotRemote)
	}
}

func TestMCPAsyncTransferRejectsInvalidPaths(t *testing.T) {
	t.Run("upload missing local file", func(t *testing.T) {
		client, handle := newFakeMCPTransferClient()
		app, _ := newWebTestApp(t, client, nil)
		app.auto = &sshpass.Config{Host: "example.com"}
		sessionID := initMCPTransferSession(t, app)
		out := callMCPToolForTest(t, app, sessionID, "sftp_upload", map[string]any{
			"local_path":  filepath.Join(t.TempDir(), "missing.bin"),
			"remote_path": "/remote/missing.bin",
		})
		if !out.IsError || !strings.Contains(out.Text, "cannot stat local file") {
			t.Fatalf("missing local upload result = %+v", out)
		}
		handle.mu.Lock()
		opens := handle.opens
		handle.mu.Unlock()
		if opens != 0 {
			t.Errorf("OpenTransfer calls = %d, want 0 before local validation", opens)
		}
	})

	t.Run("download directory", func(t *testing.T) {
		client, handle := newFakeMCPTransferClient()
		handle.statInfo = fakeFileInfo{name: "remote-dir", dir: true, mode: os.ModeDir | 0o755}
		app, _ := newWebTestApp(t, client, nil)
		app.auto = &sshpass.Config{Host: "example.com"}
		sessionID := initMCPTransferSession(t, app)
		out := callMCPToolForTest(t, app, sessionID, "sftp_download", map[string]any{
			"remote_path": "/remote/remote-dir",
			"local_path":  filepath.Join(t.TempDir(), "out"),
		})
		if !out.IsError || !strings.Contains(out.Text, "regular file") {
			t.Fatalf("directory download result = %+v", out)
		}
		handle.mu.Lock()
		closes := handle.closeCount
		handle.mu.Unlock()
		if closes != 1 {
			t.Errorf("Close calls = %d, want 1 after rejecting remote directory", closes)
		}
		app.sessionsMu.Lock()
		session := app.sessions[sessionID]
		app.sessionsMu.Unlock()
		if session != nil {
			session.jobsMu.Lock()
			jobCount := len(session.transferJobs)
			session.jobsMu.Unlock()
			if jobCount != 0 {
				t.Errorf("rejected transfer created %d jobs", jobCount)
			}
		}
	})

	t.Run("status arguments", func(t *testing.T) {
		client, _ := newFakeMCPTransferClient()
		app, _ := newWebTestApp(t, client, nil)
		app.auto = &sshpass.Config{Host: "example.com"}
		sessionID := initMCPTransferSession(t, app)
		if out := callMCPToolForTest(t, app, sessionID, "sftp_transfer_status", map[string]any{}); !out.IsError || !strings.Contains(out.Text, "job_id is required") {
			t.Errorf("missing job_id result = %+v", out)
		}
		if out := callMCPToolForTest(t, app, sessionID, "sftp_transfer_status", map[string]any{"job_id": "not-a-job"}); !out.IsError || !strings.Contains(out.Text, "transfer job not found") {
			t.Errorf("unknown job result = %+v", out)
		}
	})
}
