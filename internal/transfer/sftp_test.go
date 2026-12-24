package transfer

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/pkg/sftp"
)

func TestProgressWriterCountsAndCallbacks(t *testing.T) {
	var calls []struct {
		desc  string
		sent  int64
		total int64
	}
	fn := func(desc string, sent, total int64) {
		calls = append(calls, struct {
			desc  string
			sent  int64
			total int64
		}{desc, sent, total})
	}

	var underlying bytes.Buffer
	pw := &progressWriter{w: &underlying, desc: "uploading", total: 100, fn: fn}

	n, err := pw.Write([]byte("hello"))
	if err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if n != 5 {
		t.Errorf("wrote %d bytes, want 5", n)
	}
	if underlying.String() != "hello" {
		t.Errorf("underlying = %q, want hello", underlying.String())
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 callback, got %d", len(calls))
	}
	if calls[0].sent != 5 || calls[0].total != 100 || calls[0].desc != "uploading" {
		t.Errorf("callback = %+v, want sent=5 total=100 desc=uploading", calls[0])
	}

	// Second write accumulates.
	pw.Write([]byte(" world"))
	if len(calls) != 2 {
		t.Fatalf("expected 2 callbacks, got %d", len(calls))
	}
	if calls[1].sent != 11 {
		t.Errorf("second callback sent = %d, want 11", calls[1].sent)
	}
}

func TestProgressWriterNilCallbackNoPanic(t *testing.T) {
	var underlying bytes.Buffer
	pw := &progressWriter{w: &underlying, total: 100, fn: nil}
	_, err := pw.Write([]byte("data"))
	if err != nil {
		t.Fatalf("write with nil fn should not error: %v", err)
	}
}

func TestProgressReaderCountsAndCallbacks(t *testing.T) {
	var lastSent int64
	fn := func(desc string, sent, total int64) {
		lastSent = sent
	}

	source := bytes.NewReader([]byte("abcdefghij")) // 10 bytes
	pr := &progressReader{r: source, desc: "downloading", total: 10, fn: fn}

	buf := make([]byte, 4)
	n, _ := pr.Read(buf)
	if n != 4 {
		t.Errorf("read %d bytes, want 4", n)
	}
	if lastSent != 4 {
		t.Errorf("lastSent = %d, want 4", lastSent)
	}

	n, _ = pr.Read(buf)
	if lastSent != 8 {
		t.Errorf("lastSent = %d, want 8 (accumulated)", lastSent)
	}
}

func TestTimeoutWriterCallsReset(t *testing.T) {
	var resetCount int
	reset := func() { resetCount++ }

	var underlying bytes.Buffer
	tw := &timeoutWriter{w: &underlying, reset: reset}

	tw.Write([]byte("data"))
	if resetCount != 1 {
		t.Errorf("reset called %d times, want 1", resetCount)
	}
}

func TestTimeoutWriterNilResetNoPanic(t *testing.T) {
	var underlying bytes.Buffer
	tw := &timeoutWriter{w: &underlying, reset: nil}
	_, err := tw.Write([]byte("data"))
	if err != nil {
		t.Fatalf("write with nil reset should not error: %v", err)
	}
}

func TestTimeoutReaderCallsReset(t *testing.T) {
	var resetCount int
	reset := func() { resetCount++ }

	source := bytes.NewReader([]byte("data"))
	tr := &timeoutReader{r: source, reset: reset}

	buf := make([]byte, 4)
	tr.Read(buf)
	if resetCount != 1 {
		t.Errorf("reset called %d times, want 1", resetCount)
	}
}

func TestProgressWriterWriteError(t *testing.T) {
	// A writer that always errors.
	errWriter := &errWriter{err: errors.New("disk full")}
	pw := &progressWriter{w: errWriter, fn: func(string, int64, int64) {}}
	_, err := pw.Write([]byte("data"))
	if err == nil {
		t.Fatal("expected error from underlying writer")
	}
	if err.Error() != "disk full" {
		t.Errorf("err = %v, want disk full", err)
	}
}

// errWriter is a test helper that always returns an error on Write.
type errWriter struct{ err error }

func (w *errWriter) Write(p []byte) (int, error) {
	return 0, w.err
}

func TestProgressReaderReadError(t *testing.T) {
	source := &errReader{err: errors.New("read failed")}
	pr := &progressReader{r: source, fn: func(string, int64, int64) {}}
	_, err := pr.Read(make([]byte, 4))
	if err == nil {
		t.Fatal("expected error from underlying reader")
	}
}

// errReader is a test helper that always returns an error on Read.
type errReader struct{ err error }

func (r *errReader) Read(p []byte) (int, error) {
	return 0, r.err
}

// Ensure progressWriter/progressReader implement io.Writer/io.Reader.
func TestProgressTypesImplementIO(t *testing.T) {
	var _ io.Writer = (*progressWriter)(nil)
	var _ io.Reader = (*progressReader)(nil)
	var _ io.Writer = (*timeoutWriter)(nil)
	var _ io.Reader = (*timeoutReader)(nil)
}

func newTestSFTPClient(t *testing.T) (*sftp.Client, string) {
	t.Helper()
	root := t.TempDir()
	serverConn, clientConn := net.Pipe()
	server, err := sftp.NewServer(serverConn, sftp.WithServerWorkingDirectory(root))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = server.Serve()
	}()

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

func TestUploadSingleFileResume(t *testing.T) {
	client, root := newTestSFTPClient(t)
	content := []byte("0123456789abcdef")
	local := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(local, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "remote.bin"), content[:7], 0o644); err != nil {
		t.Fatal(err)
	}

	if err := uploadSingleFile(client, local, "remote.bin", nil, nil, true); err != nil {
		t.Fatalf("uploadSingleFile failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "remote.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("remote content = %q, want %q", got, content)
	}
}

func TestUploadSingleFileResumeTruncatesOversizedDestination(t *testing.T) {
	client, root := newTestSFTPClient(t)
	content := []byte("new")
	local := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(local, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "remote.bin"), []byte("stale destination is longer"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := uploadSingleFile(client, local, "remote.bin", nil, nil, true); err != nil {
		t.Fatalf("uploadSingleFile failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "remote.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("remote content = %q, want %q", got, content)
	}
}

func TestDownloadSingleFileResume(t *testing.T) {
	client, root := newTestSFTPClient(t)
	content := []byte("0123456789abcdef")
	if err := os.WriteFile(filepath.Join(root, "remote.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "download.bin")
	if err := os.WriteFile(local, content[:6], 0o644); err != nil {
		t.Fatal(err)
	}

	if err := downloadSingleFile(client, "remote.bin", local, nil, nil, true); err != nil {
		t.Fatalf("downloadSingleFile failed: %v", err)
	}
	got, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("local content = %q, want %q", got, content)
	}
}

func TestDownloadSingleFileResumeTruncatesOversizedDestination(t *testing.T) {
	client, root := newTestSFTPClient(t)
	content := []byte("remote")
	if err := os.WriteFile(filepath.Join(root, "remote.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "download.bin")
	if err := os.WriteFile(local, []byte("stale local data is longer"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := downloadSingleFile(client, "remote.bin", local, nil, nil, true); err != nil {
		t.Fatalf("downloadSingleFile failed: %v", err)
	}
	got, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("local content = %q, want %q", got, content)
	}
}

func TestUploadSingleFileResumeDoesNotTrustSizeOrPrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		local  string
		remote string
	}{
		{"equal size different content", "AAAA", "BBBB"},
		{"different prefix", "AAAA", "BB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, root := newTestSFTPClient(t)
			local := filepath.Join(t.TempDir(), "source.bin")
			if err := os.WriteFile(local, []byte(tc.local), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "remote.bin"), []byte(tc.remote), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := uploadSingleFile(client, local, "remote.bin", nil, nil, true); err != nil {
				t.Fatalf("uploadSingleFile failed: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(root, "remote.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.local {
				t.Errorf("remote content = %q, want %q", got, tc.local)
			}
		})
	}
}

func TestDownloadSingleFileResumeDoesNotTrustSizeOrPrefix(t *testing.T) {
	client, root := newTestSFTPClient(t)
	if err := os.WriteFile(filepath.Join(root, "remote.bin"), []byte("REMOTE"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, existing := range []string{"WRONG!", "WR"} {
		local := filepath.Join(t.TempDir(), "download.bin")
		if err := os.WriteFile(local, []byte(existing), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := downloadSingleFile(client, "remote.bin", local, nil, nil, true); err != nil {
			t.Fatalf("downloadSingleFile failed: %v", err)
		}
		got, err := os.ReadFile(local)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "REMOTE" {
			t.Errorf("local content after resume from %q = %q, want REMOTE", existing, got)
		}
	}
}

func TestUploadDownloadDirectoryRoundTrip(t *testing.T) {
	client, root := newTestSFTPClient(t)
	source := filepath.Join(t.TempDir(), "package")
	if err := os.MkdirAll(filepath.Join(source, "nested", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := []byte("directory payload")
	if err := os.WriteFile(filepath.Join(source, "nested", "file.txt"), want, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := uploadDirectory(client, source, "remote", nil, nil, false); err != nil {
		t.Fatalf("uploadDirectory failed: %v", err)
	}
	remoteFile := filepath.Join(root, "remote", "package", "nested", "file.txt")
	got, err := os.ReadFile(remoteFile)
	if err != nil {
		t.Fatalf("uploaded file missing: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("uploaded content = %q, want %q", got, want)
	}
	if info, err := os.Stat(filepath.Join(root, "remote", "package", "nested", "empty")); err != nil || !info.IsDir() {
		t.Fatalf("empty directory was not uploaded: info=%v err=%v", info, err)
	}

	destination := t.TempDir()
	if err := downloadDirectory(client, "remote/package", destination, nil, nil, false); err != nil {
		t.Fatalf("downloadDirectory failed: %v", err)
	}
	localFile := filepath.Join(destination, "package", "nested", "file.txt")
	got, err = os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("downloaded content = %q, want %q", got, want)
	}
	if info, err := os.Stat(filepath.Join(destination, "package", "nested", "empty")); err != nil || !info.IsDir() {
		t.Fatalf("empty directory was not downloaded: info=%v err=%v", info, err)
	}
}

func TestSafeLocalJoinRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	inside, err := safeLocalJoin(root, "nested/file.txt")
	if err != nil {
		t.Fatalf("safeLocalJoin for normal path: %v", err)
	}
	if rel, err := filepath.Rel(root, inside); err != nil || rel != filepath.Join("nested", "file.txt") {
		t.Errorf("safeLocalJoin normal path = %q (rel=%q, err=%v)", inside, rel, err)
	}
	for _, rel := range []string{"../victim.txt", "../../victim.txt", "nested/../../victim.txt"} {
		if _, err := safeLocalJoin(root, rel); err == nil {
			t.Errorf("safeLocalJoin(%q) succeeded, want traversal rejection", rel)
		}
	}
	if runtime.GOOS == "windows" {
		if _, err := safeLocalJoin(root, `..\..\victim.txt`); err == nil {
			t.Error("safeLocalJoin accepted backslash traversal on Windows")
		}
	}
}

func TestEnsureNoLocalReparseRejectsSymlinkInPath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("cannot create symlink on this host: %v", err)
	}
	if err := EnsureNoLocalReparse(root, filepath.Join(link, "file.txt")); err == nil {
		t.Fatal("ensureNoLocalReparse accepted a path through a symlink")
	}
	if err := EnsureNoLocalReparse(root, filepath.Join(root, "missing", "file.txt")); err != nil {
		t.Fatalf("missing path should be allowed for creation: %v", err)
	}
}
