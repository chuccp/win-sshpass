package webapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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

func TestSafeMCPLocalJoinRejectsParents(t *testing.T) {
	root := t.TempDir()
	if _, err := safeMCPLocalJoin(root, ".."+string(filepath.Separator)+"escaped.txt"); err == nil {
		t.Fatal("safeMCPLocalJoin accepted a parent traversal")
	}
	if runtime.GOOS == "windows" {
		if _, err := safeMCPLocalJoin(root, `..\escaped.txt`); err == nil {
			t.Fatal("safeMCPLocalJoin accepted a Windows backslash traversal")
		}
	}
	got, err := safeMCPLocalJoin(root, "file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(root, "file.txt") {
		t.Fatalf("safeMCPLocalJoin = %q", got)
	}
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

type mcpTransferListTestOutcome struct {
	IsError  bool
	Text     string
	HasState bool
	List     mcpTransferList
}

func decodeMCPTransferListTestOutcome(t *testing.T, body []byte) mcpTransferListTestOutcome {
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
		t.Fatalf("invalid MCP transfer-list response %q: %v", body, err)
	}
	if envelope.Error != nil {
		t.Fatalf("unexpected JSON-RPC error: %+v", envelope.Error)
	}
	out := mcpTransferListTestOutcome{IsError: envelope.Result.IsError, HasState: len(envelope.Result.StructuredContent) > 0}
	for _, content := range envelope.Result.Content {
		out.Text += content.Text
	}
	if out.HasState {
		if err := json.Unmarshal(envelope.Result.StructuredContent, &out.List); err != nil {
			t.Fatalf("invalid transfer list %q: %v", envelope.Result.StructuredContent, err)
		}
	}
	return out
}

func callMCPTransferListForTest(t *testing.T, app *webApp, sessionID string, arguments any) mcpTransferListTestOutcome {
	t.Helper()
	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, mcpToolRequestFor(sessionID, "sftp_transfer_list", arguments))
	if response.Code != http.StatusOK {
		t.Fatalf("sftp_transfer_list HTTP status = %d, body = %s", response.Code, response.Body.String())
	}
	return decodeMCPTransferListTestOutcome(t, response.Body.Bytes())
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
	for _, name := range []string{"sftp_upload", "sftp_download", "sftp_transfer_status", "sftp_transfer_list"} {
		if !strings.Contains(body, `"`+name+`"`) {
			t.Errorf("tools/list does not contain %s: %s", name, body)
		}
	}
}

func TestMCPAsyncTransferListSortsAndFiltersJobs(t *testing.T) {
	client, _ := newFakeMCPTransferClient()
	app, _ := newWebTestApp(t, client, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	sessionID := initMCPTransferSession(t, app)
	otherSessionID := initMCPTransferSession(t, app)

	empty := callMCPTransferListForTest(t, app, sessionID, nil)
	if empty.IsError || !empty.HasState || empty.List.Count != 0 || len(empty.List.Transfers) != 0 {
		t.Fatalf("empty transfer list = %+v", empty)
	}

	app.sessionsMu.Lock()
	session := app.sessions[sessionID]
	app.sessionsMu.Unlock()
	if session == nil {
		t.Fatal("missing MCP session")
	}
	now := time.Now()
	finished := now.Add(-time.Second)
	failedFinished := now.Add(-500 * time.Millisecond)
	// addTransferJob appends in creation order; the list must return newest first.
	session.addTransferJob(&mcpTransferJob{
		id: "job-running", direction: transferDirectionUpload, localPath: "/local/a", remotePath: "/remote/a",
		status: transferRunning, startedAt: now.Add(-3 * time.Second), bytesTransferred: 25, totalBytes: 100,
	})
	session.addTransferJob(&mcpTransferJob{
		id: "job-completed", direction: transferDirectionDownload, localPath: "/local/b", remotePath: "/remote/b",
		status: transferCompleted, startedAt: now.Add(-2 * time.Second), bytesTransferred: 200, totalBytes: 200,
		finishedAt: &finished,
	})
	session.addTransferJob(&mcpTransferJob{
		id: "job-failed", direction: transferDirectionUpload, localPath: "/local/c", remotePath: "/remote/c",
		status: transferFailed, startedAt: now.Add(-time.Second), bytesTransferred: 40, totalBytes: 100,
		errMsg: "disk full", finishedAt: &failedFinished,
	})

	all := callMCPTransferListForTest(t, app, sessionID, nil)
	if all.IsError || !all.HasState || all.List.Count != 3 || len(all.List.Transfers) != 3 {
		t.Fatalf("full transfer list = %+v", all)
	}
	wantOrder := []string{"job-failed", "job-completed", "job-running"}
	for i, want := range wantOrder {
		if got := all.List.Transfers[i].JobID; got != want {
			t.Errorf("transfer[%d].job_id = %q, want %q (order=%v)", i, got, want, wantOrder)
		}
	}
	if top := all.List.Transfers[0]; top.Status != transferFailed || top.Error != "disk full" || top.Percent != 40 || top.FinishedAt == nil {
		t.Errorf("failed transfer list entry = %+v", top)
	}
	if running := all.List.Transfers[2]; running.Status != transferRunning || running.BytesTransferred != 25 ||
		running.TotalBytes != 100 || running.Percent != 25 || running.FinishedAt != nil {
		t.Errorf("running transfer list entry = %+v", running)
	}

	running := callMCPTransferListForTest(t, app, sessionID, map[string]any{"status": "running"})
	if running.IsError || running.List.Count != 1 || len(running.List.Transfers) != 1 || running.List.Transfers[0].JobID != "job-running" {
		t.Errorf("running filter = %+v", running)
	}
	completed := callMCPTransferListForTest(t, app, sessionID, map[string]any{"status": " COMPLETED "})
	if completed.IsError || completed.List.Count != 1 || completed.List.Transfers[0].JobID != "job-completed" {
		t.Errorf("completed filter = %+v", completed)
	}
	failed := callMCPTransferListForTest(t, app, sessionID, map[string]any{"status": "failed"})
	if failed.IsError || failed.List.Count != 1 || failed.List.Transfers[0].JobID != "job-failed" {
		t.Errorf("failed filter = %+v", failed)
	}
	invalid := callMCPTransferListForTest(t, app, sessionID, map[string]any{"status": "paused"})
	if !invalid.IsError || !strings.Contains(invalid.Text, "status must be one of") {
		t.Errorf("invalid filter = %+v", invalid)
	}

	other := callMCPTransferListForTest(t, app, otherSessionID, map[string]any{})
	if other.IsError || other.List.Count != 0 || len(other.List.Transfers) != 0 {
		t.Errorf("other session transfer list = %+v", other)
	}

	// The arguments field is optional for a no-filter list call.
	request := webRequest(http.MethodPost, "/mcp", mcpRequestFor("tools/call", 8, map[string]any{"name": "sftp_transfer_list"}), nil)
	request.Header.Set(mcpSessionHeader, sessionID)
	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, request)
	noArguments := decodeMCPTransferListTestOutcome(t, response.Body.Bytes())
	if noArguments.IsError || noArguments.List.Count != 3 {
		t.Errorf("list without arguments = %+v", noArguments)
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
