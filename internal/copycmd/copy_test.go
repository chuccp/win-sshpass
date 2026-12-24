package copycmd

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type copyTestInfo struct {
	name string
	dir  bool
}

func (i copyTestInfo) Name() string { return i.name }
func (i copyTestInfo) Size() int64  { return 0 }
func (i copyTestInfo) Mode() os.FileMode {
	if i.dir {
		return os.ModeDir | 0o755
	}
	return 0o644
}
func (i copyTestInfo) ModTime() time.Time { return time.Time{} }
func (i copyTestInfo) IsDir() bool        { return i.dir }
func (i copyTestInfo) Sys() any           { return nil }

type copyTestConn struct {
	statInfo   os.FileInfo
	statErr    error
	uploads    []string
	downloads  []string
	closeCount int
}

func (c *copyTestConn) Upload(localPath, remotePath string) error {
	c.uploads = append(c.uploads, localPath+" -> "+remotePath)
	return nil
}

func (c *copyTestConn) Download(remotePath, localPath string) error {
	c.downloads = append(c.downloads, remotePath+" -> "+localPath)
	return nil
}

func (c *copyTestConn) StatInfo(string) (os.FileInfo, error) { return c.statInfo, c.statErr }
func (c *copyTestConn) Close() error                         { c.closeCount++; return nil }

func testOpen(conn *copyTestConn, opens *int) OpenTransfer {
	return func() (FileTransfer, error) {
		(*opens)++
		return conn, nil
	}
}

func TestRunSCPRejectsMultipleSourcesForNonDirectoryDestination(t *testing.T) {
	conn := &copyTestConn{statErr: os.ErrNotExist}
	opens := 0
	err := RunSCP(testOpen(conn, &opens), []string{"a.txt", "b.txt", "host:/tmp/new-target.txt"})
	if err == nil || !strings.Contains(err.Error(), "must be an existing directory") {
		t.Fatalf("RunSCP error = %v, want existing-directory error", err)
	}
	if len(conn.uploads) != 0 || len(conn.downloads) != 0 {
		t.Fatalf("transfers after rejected multi-source upload: uploads=%v downloads=%v", conn.uploads, conn.downloads)
	}
	if conn.closeCount != 1 {
		t.Errorf("Close calls = %d, want 1", conn.closeCount)
	}
}

func TestRunSCPAllowsMultipleSourcesToExistingDirectory(t *testing.T) {
	conn := &copyTestConn{statInfo: copyTestInfo{name: "upload", dir: true}}
	opens := 0
	if err := RunSCP(testOpen(conn, &opens), []string{"a.txt", "b.txt", "host:/tmp/upload"}); err != nil {
		t.Fatalf("RunSCP error = %v", err)
	}
	if len(conn.uploads) != 2 || len(conn.downloads) != 0 {
		t.Fatalf("transfers = uploads:%v downloads:%v", conn.uploads, conn.downloads)
	}
}

func TestRunSCPRejectsUnsupportedOption(t *testing.T) {
	conn := &copyTestConn{}
	opens := 0
	err := RunSCP(testOpen(conn, &opens), []string{"-c", "aes256-ctr", "host:/tmp/f", "./dest"})
	if err == nil || !strings.Contains(err.Error(), `unsupported scp option "-c"`) {
		t.Fatalf("RunSCP error = %v, want unsupported option error", err)
	}
	if opens != 0 || len(conn.uploads) != 0 || len(conn.downloads) != 0 {
		t.Fatalf("unsupported option caused transfer: opens=%d uploads=%v downloads=%v", opens, conn.uploads, conn.downloads)
	}
}

func TestRunRsyncRejectsExcludeInsteadOfReversingDirection(t *testing.T) {
	conn := &copyTestConn{}
	opens := 0
	err := RunRsync(testOpen(conn, &opens), []string{
		"-av", "--port=2222", "--exclude", ".git", "host:/srv/data/", "./backup/",
	})
	if err == nil || !strings.Contains(err.Error(), `unsupported rsync option "--exclude"`) {
		t.Fatalf("RunRsync error = %v, want unsupported option error", err)
	}
	if opens != 0 || len(conn.uploads) != 0 || len(conn.downloads) != 0 {
		t.Fatalf("unsupported option caused transfer: opens=%d uploads=%v downloads=%v", opens, conn.uploads, conn.downloads)
	}
}

func TestRunRsyncDownloadsRemoteSource(t *testing.T) {
	conn := &copyTestConn{}
	opens := 0
	if err := RunRsync(testOpen(conn, &opens), []string{"-av", "host:/srv/data/", "./backup/"}); err != nil {
		t.Fatalf("RunRsync error = %v", err)
	}
	if len(conn.downloads) != 1 || conn.downloads[0] != "/srv/data/ -> ./backup/" {
		t.Fatalf("downloads = %v, want remote source downloaded to local backup", conn.downloads)
	}
	if len(conn.uploads) != 0 {
		t.Errorf("unexpected uploads = %v", conn.uploads)
	}
}

func TestRunRsyncRejectsMultipleSourcesForNonDirectoryDestination(t *testing.T) {
	conn := &copyTestConn{statErr: errors.New("not found")}
	opens := 0
	err := RunRsync(testOpen(conn, &opens), []string{"a.txt", "b.txt", "host:/srv/new-file"})
	if err == nil || !strings.Contains(err.Error(), "must be an existing directory") {
		t.Fatalf("RunRsync error = %v, want existing-directory error", err)
	}
	if len(conn.uploads) != 0 {
		t.Fatalf("uploads after rejected multi-source upload = %v", conn.uploads)
	}
}
