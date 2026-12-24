package webapp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	sshpass "github.com/chuccp/win-sshpass"
)

func TestMCPSftpReadUsesDefaultLimit(t *testing.T) {
	files := &fakeWebFileSystem{contents: bytes.Repeat([]byte("a"), mcpReadDefault+100)}
	provider := &fakeFileClient{fakeWebExecutor: &fakeWebExecutor{}, files: files}
	app, _ := newWebTestApp(t, provider, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	sessionID := initMCPTransferSession(t, app)

	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, mcpToolRequestFor(sessionID, "sftp_read", map[string]any{"path": "/remote/file.txt"}))
	if response.Code != http.StatusOK {
		t.Fatalf("sftp_read HTTP status = %d, body=%s", response.Code, response.Body.String())
	}
	var envelope struct {
		Result struct {
			StructuredContent struct {
				Bytes     int  `json:"bytes"`
				Truncated bool `json:"truncated"`
			} `json:"structuredContent"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Result.IsError {
		t.Fatalf("sftp_read returned an error: %s", response.Body.String())
	}
	if envelope.Result.StructuredContent.Bytes != mcpReadDefault || !envelope.Result.StructuredContent.Truncated {
		t.Fatalf("sftp_read without max_bytes = %+v, want bytes=%d truncated=true", envelope.Result.StructuredContent, mcpReadDefault)
	}
}
