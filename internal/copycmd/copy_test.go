package copycmd

import (
	"errors"
	"os"
	"path/filepath"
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
	statInfo         os.FileInfo
	statErr          error
	uploads          []string
	downloads        []string
	contentUploads   []string
	contentDownloads []string
	closeCount       int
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
func (c *copyTestConn) UploadDirectoryContents(localPath, remotePath string) error {
	c.contentUploads = append(c.contentUploads, localPath+" -> "+remotePath)
	return nil
}
func (c *copyTestConn) DownloadDirectoryContents(remotePath, localPath string) error {
	c.contentDownloads = append(c.contentDownloads, remotePath+" -> "+localPath)
	return nil
}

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

func TestSCPDirectoryUsesCopyDestinationNotExtraBasename(t *testing.T) {
	localDir := t.TempDir()
	conn := &copyTestConn{statErr: os.ErrNotExist}
	opens := 0
	if err := RunSCP(testOpen(conn, &opens), []string{localDir, "host:/tmp/new-copy"}); err != nil {
		t.Fatalf("RunSCP error = %v", err)
	}
	if len(conn.contentUploads) != 1 || conn.contentUploads[0] != localDir+" -> /tmp/new-copy" {
		t.Fatalf("directory upload mapping = %v, want contents into /tmp/new-copy", conn.contentUploads)
	}

	conn = &copyTestConn{statInfo: copyTestInfo{name: "existing", dir: true}}
	opens = 0
	if err := RunSCP(testOpen(conn, &opens), []string{localDir, "host:/tmp/existing"}); err != nil {
		t.Fatalf("RunSCP existing-dir error = %v", err)
	}
	if len(conn.uploads) != 1 || len(conn.contentUploads) != 0 {
		t.Fatalf("existing destination should append basename: uploads=%v contents=%v", conn.uploads, conn.contentUploads)
	}
}

func TestSCPDownloadDirectoryIntoNewTargetCopiesContents(t *testing.T) {
	conn := &copyTestConn{statInfo: copyTestInfo{name: "src", dir: true}}
	localTarget := filepath.Join(t.TempDir(), "logs")
	opens := 0
	if err := RunSCP(testOpen(conn, &opens), []string{"host:/var/log/src", localTarget}); err != nil {
		t.Fatalf("RunSCP error = %v", err)
	}
	if len(conn.contentDownloads) != 1 || conn.contentDownloads[0] != "/var/log/src -> "+localTarget {
		t.Fatalf("directory download mapping = %v", conn.contentDownloads)
	}
}

func TestRsyncTrailingSlashSourceCopiesContents(t *testing.T) {
	localDir := t.TempDir()
	source := localDir + string(os.PathSeparator)
	conn := &copyTestConn{statInfo: copyTestInfo{name: "existing", dir: true}}
	opens := 0
	if err := RunRsync(testOpen(conn, &opens), []string{"-a", source, "host:/srv/dest/"}); err != nil {
		t.Fatalf("RunRsync upload error = %v", err)
	}
	if len(conn.contentUploads) != 1 || conn.contentUploads[0] != source+" -> /srv/dest/" {
		t.Fatalf("trailing-slash upload mapping = %v", conn.contentUploads)
	}

	conn = &copyTestConn{statInfo: copyTestInfo{name: "data", dir: true}}
	opens = 0
	if err := RunRsync(testOpen(conn, &opens), []string{"-a", "host:/srv/data/", "./local/"}); err != nil {
		t.Fatalf("RunRsync download error = %v", err)
	}
	if len(conn.contentDownloads) != 1 || conn.contentDownloads[0] != "/srv/data/ -> ./local/" {
		t.Fatalf("trailing-slash download mapping = %v", conn.contentDownloads)
	}
}

func TestRsyncMultiSourceTrailingSlashStillCopiesContents(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	conn := &copyTestConn{statInfo: copyTestInfo{name: "dest", dir: true}}
	opens := 0
	sources := []string{first + string(os.PathSeparator), second + string(os.PathSeparator)}
	args := append([]string{"-a"}, sources...)
	args = append(args, "host:/srv/dest/")
	if err := RunRsync(testOpen(conn, &opens), args); err != nil {
		t.Fatalf("RunRsync multi-source trailing slash error: %v", err)
	}
	want := []string{sources[0] + " -> /srv/dest/", sources[1] + " -> /srv/dest/"}
	if len(conn.contentUploads) != 2 || conn.contentUploads[0] != want[0] || conn.contentUploads[1] != want[1] {
		t.Fatalf("multi-source trailing-slash mapping = %v, want %v", conn.contentUploads, want)
	}
}
