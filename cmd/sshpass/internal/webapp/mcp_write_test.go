package webapp

import (
	"errors"
	"strings"
	"testing"

	sshpass "github.com/chuccp/win-sshpass"
)

func newMCPWriteTestApp(t *testing.T, files *fakeWebFileSystem) (*webApp, string) {
	t.Helper()
	provider := &fakeFileClient{fakeWebExecutor: &fakeWebExecutor{}, files: files}
	app, _ := newWebTestApp(t, provider, nil)
	app.auto = &sshpass.Config{Host: "example.com"}
	return app, initMCPTransferSession(t, app)
}

func TestMCPSftpWriteReplacesDestinationViaTemporaryFile(t *testing.T) {
	files := &fakeWebFileSystem{}
	app, sessionID := newMCPWriteTestApp(t, files)
	out := callMCPCommandToolForTest(t, app, sessionID, "sftp_write", map[string]any{
		"path":    "/home/root/file.txt",
		"content": "new contents",
	})
	if out.IsError {
		t.Fatalf("sftp_write error: %s", out.Text)
	}
	if !strings.HasPrefix(files.created, "/home/root/.win-sshpass-upload-") || !strings.HasSuffix(files.created, ".tmp") {
		t.Fatalf("sftp_write did not stage a temp file: %q", files.created)
	}
	if files.replacedFrom != files.created || files.replacedTo != "/home/root/file.txt" || files.createdBuf.String() != "new contents" {
		t.Fatalf("sftp_write staging/replace = created:%q from:%q to:%q content:%q", files.created, files.replacedFrom, files.replacedTo, files.createdBuf.String())
	}
}

func TestMCPSftpWriteFailureKeepsDestination(t *testing.T) {
	files := &fakeWebFileSystem{replaceErr: errors.New("rename failed")}
	app, sessionID := newMCPWriteTestApp(t, files)
	out := callMCPCommandToolForTest(t, app, sessionID, "sftp_write", map[string]any{
		"path":    "/home/root/file.txt",
		"content": "new contents",
	})
	if !out.IsError || !strings.Contains(out.Text, "cannot finalize file write") {
		t.Fatalf("sftp_write result = %+v, want finalize error", out)
	}
	if len(files.removed) != 1 || files.removed[0] != files.created {
		t.Fatalf("cleanup = %v, want only temp path %q", files.removed, files.created)
	}
}

func TestMCPSftpWriteAcceptsMoreThanWebJSONBodyLimit(t *testing.T) {
	files := &fakeWebFileSystem{}
	app, sessionID := newMCPWriteTestApp(t, files)
	content := strings.Repeat("x", 2<<20)
	out := callMCPCommandToolForTest(t, app, sessionID, "sftp_write", map[string]any{
		"path":    "/home/root/large.txt",
		"content": content,
	})
	if out.IsError {
		t.Fatalf("sftp_write 2 MiB content error: %s", out.Text)
	}
	if files.createdBuf.Len() != len(content) {
		t.Fatalf("sftp_write staged %d bytes, want %d", files.createdBuf.Len(), len(content))
	}
}

func TestMCPSftpWriteRequiresContentAndKnownEncoding(t *testing.T) {
	for name, arguments := range map[string]map[string]any{
		"missing content":  {"path": "/home/root/file.txt"},
		"null content":     {"path": "/home/root/file.txt", "content": nil},
		"unknown encoding": {"path": "/home/root/file.txt", "content": "x", "encoding": "rot13"},
	} {
		t.Run(name, func(t *testing.T) {
			files := &fakeWebFileSystem{}
			app, sessionID := newMCPWriteTestApp(t, files)
			out := callMCPCommandToolForTest(t, app, sessionID, "sftp_write", arguments)
			if !out.IsError {
				t.Fatalf("sftp_write accepted invalid arguments: %+v", out)
			}
			if files.created != "" || files.replacedTo != "" {
				t.Fatalf("invalid sftp_write touched the filesystem: created=%q replaced=%q", files.created, files.replacedTo)
			}
		})
	}
}
