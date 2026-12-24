package transfer

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/chuccp/win-sshpass/internal/operation"
	"github.com/pkg/sftp"
)

type ProgressFunc = operation.ProgressFunc

// Client bundles an SFTP sub-client with the operation-timeout reset hook
// and progress callback so callers can perform uploads/downloads over a
// shared SSH connection managed by a Client.
type Client struct {
	sftpClient   *sftp.Client
	resetTimeout func()
	progress     ProgressFunc
	resume       bool
}

// New wraps an SFTP channel with the transfer settings for this operation.
func New(sftpClient *sftp.Client, resetTimeout func(), progress ProgressFunc, resume bool) *Client {
	return &Client{sftpClient: sftpClient, resetTimeout: resetTimeout, progress: progress, resume: resume}
}

// Close tears down the SFTP sub-client. It does not close the underlying SSH
// connection; the owning Client is responsible for that.
func (c *Client) Close() error {
	return c.sftpClient.Close()
}

// SFTP returns the underlying *sftp.Client for advanced operations not covered
// by Upload/Download.
func (c *Client) SFTP() *sftp.Client {
	return c.sftpClient
}

// Getwd returns the remote working directory.
func (c *Client) Getwd() (string, error) { return c.sftpClient.Getwd() }

// Stat reports whether a remote path exists and is accessible. The rz/sz
// fallback uses it to reject missing files before starting a transfer.
func (c *Client) Stat(remotePath string) error {
	_, err := c.sftpClient.Stat(remotePath)
	return err
}

// StatInfo returns metadata for an existing remote path. Copy commands use it
// to check that a multi-file destination is an existing directory.
func (c *Client) StatInfo(remotePath string) (os.FileInfo, error) {
	return c.sftpClient.Stat(remotePath)
}

// Upload uploads a local file or directory to the remote path.
func (c *Client) Upload(localPath, remotePath string) error {
	return uploadFile(c.sftpClient, localPath, remotePath, c.resetTimeout, c.progress, c.resume)
}

// Download downloads a remote file or directory to the local path.
func (c *Client) Download(remotePath, localPath string) error {
	return downloadFile(c.sftpClient, remotePath, localPath, c.resetTimeout, c.progress, c.resume)
}

// UploadDirectoryContents copies the contents of localDir directly into
// remoteDir. It is the copy-contents form used by scp/rsync destination
// semantics (for example rsync's trailing-slash source).
func (c *Client) UploadDirectoryContents(localDir, remoteDir string) error {
	return uploadDirectoryInto(c.sftpClient, localDir, remoteDir, c.resetTimeout, c.progress, c.resume)
}

// DownloadDirectoryContents copies the contents of remoteDir directly into
// localDir.
func (c *Client) DownloadDirectoryContents(remoteDir, localDir string) error {
	remoteRoot := strings.TrimRight(remoteDir, "/")
	return downloadDirectoryInto(c.sftpClient, remoteRoot, localDir, c.resetTimeout, c.progress, c.resume)
}

// timeoutReader wraps an io.Reader and calls reset on each successful Read.
// This keeps the operation timeout alive as long as data flows from the remote.
type timeoutReader struct {
	r     io.Reader
	reset func()
}

func (tr *timeoutReader) Read(p []byte) (int, error) {
	n, err := tr.r.Read(p)
	if n > 0 && tr.reset != nil {
		tr.reset()
	}
	return n, err
}

// timeoutWriter wraps an io.Writer and calls reset on each successful Write.
// This keeps the operation timeout alive as long as data flows to the remote.
type timeoutWriter struct {
	w     io.Writer
	reset func()
}

func (tw *timeoutWriter) Write(p []byte) (int, error) {
	n, err := tw.w.Write(p)
	if n > 0 && tw.reset != nil {
		tw.reset()
	}
	return n, err
}

// progressWriter wraps an io.Writer, counts bytes written, and invokes the
// progress callback (if set) on every chunk.
type progressWriter struct {
	w     io.Writer
	desc  string
	sent  int64
	total int64
	fn    ProgressFunc
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	n, err := pw.w.Write(p)
	if n > 0 {
		pw.sent += int64(n)
		if pw.fn != nil {
			pw.fn(pw.desc, pw.sent, pw.total)
		}
	}
	return n, err
}

// progressReader wraps an io.Reader, counts bytes read, and invokes the
// progress callback (if set) on every chunk.
type progressReader struct {
	r     io.Reader
	desc  string
	sent  int64
	total int64
	fn    ProgressFunc
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.sent += int64(n)
		if pr.fn != nil {
			pr.fn(pr.desc, pr.sent, pr.total)
		}
	}
	return n, err
}

// uploadFile uploads a file or directory to the remote server.
// resetTimeout is called on each data transfer to keep the operation timeout alive.
func uploadFile(sftpClient *sftp.Client, localPath, remotePath string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	// check if local path is a file or directory
	localInfo, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("failed to get local file info: %w", err)
	}

	if localInfo.IsDir() {
		return uploadDirectory(sftpClient, localPath, remotePath, resetTimeout, progress, resume)
	}
	return uploadSingleFile(sftpClient, localPath, remotePath, resetTimeout, progress, resume)
}

// uploadSingleFile uploads a single file
func uploadSingleFile(sftpClient *sftp.Client, localPath, remotePath string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	// check if remote path is a directory
	remoteFileInfo, err := sftpClient.Stat(remotePath)
	if err == nil && remoteFileInfo.IsDir() {
		remotePath = joinRemotePath(remotePath, localBaseName(localPath))
	} else if err != nil && strings.HasSuffix(remotePath, "/") {
		// path doesn't exist but has trailing slash: treat as directory target
		remotePath = joinRemotePath(remotePath, localBaseName(localPath))
	}

	localFile, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("failed to open local file: %w", err)
	}
	defer localFile.Close()

	// get file size
	fileInfo, err := localFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to get file info: %w", err)
	}
	fileSize := fileInfo.Size()
	desc := fmt.Sprintf("Uploading %s", localBaseName(localPath))

	// ensure remote directory exists
	remoteDir := remoteDirName(remotePath)
	if err := sftpClient.MkdirAll(remoteDir); err != nil {
		return fmt.Errorf("failed to create remote directory: %w", err)
	}

	// determine transfer mode: resume or fresh start
	var offset int64
	var remoteFile *sftp.File
	atomicUpload := true

	if resume {
		if info, statErr := sftpClient.Stat(remotePath); statErr == nil {
			remoteSize := info.Size()
			if remoteSize == fileSize {
				matches, cmpErr := remoteMatchesLocalPrefix(sftpClient, remotePath, localFile, fileSize)
				if cmpErr != nil {
					return fmt.Errorf("failed to verify remote file for resume: %w", cmpErr)
				}
				if matches {
					// Content is identical, not merely the same size.
					if progress != nil {
						progress(desc, fileSize, fileSize)
					}
					return nil
				}
			}
			if remoteSize < fileSize {
				matches, cmpErr := remoteMatchesLocalPrefix(sftpClient, remotePath, localFile, remoteSize)
				if cmpErr != nil {
					return fmt.Errorf("failed to verify remote file prefix for resume: %w", cmpErr)
				}
				if matches {
					// partial file exists and its prefix matches — append.
					atomicUpload = false
					offset = remoteSize
					if _, seekErr := localFile.Seek(offset, io.SeekStart); seekErr != nil {
						return fmt.Errorf("failed to seek local file for resume: %w", seekErr)
					}
					remoteFile, err = sftpClient.OpenFile(remotePath, os.O_WRONLY)
					if err != nil {
						return fmt.Errorf("failed to open remote file for resume: %w", err)
					}
					if _, seekErr := remoteFile.Seek(offset, io.SeekStart); seekErr != nil {
						_ = remoteFile.Close()
						return fmt.Errorf("failed to seek remote file for resume: %w", seekErr)
					}
				}
			}
		}
	}

	tempPath := ""
	if atomicUpload {
		tempPath, err = newRemoteUploadTempPath(remotePath)
		if err != nil {
			return fmt.Errorf("failed to create temporary upload path: %w", err)
		}
		remoteFile, err = sftpClient.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return fmt.Errorf("failed to create remote temporary file: %w", err)
		}
	}
	if tempPath != "" {
		defer func() {
			if tempPath != "" {
				_ = sftpClient.Remove(tempPath)
			}
		}()
	}
	// Declared after the temp cleanup so LIFO defers close the file before
	// removing it; some SFTP servers cannot delete a still-open temp file.
	defer remoteFile.Close()

	// build the write pipeline: progress counter -> timeout reset -> remote file
	var w io.Writer = remoteFile
	if progress != nil {
		progress(desc, offset, fileSize)
		w = &progressWriter{w: remoteFile, desc: desc, sent: offset, total: fileSize, fn: progress}
	}
	remoteWriter := &timeoutWriter{w: w, reset: resetTimeout}
	if _, err := io.Copy(remoteWriter, localFile); err != nil {
		return fmt.Errorf("failed to upload file: %w", err)
	}
	// Close before renaming so all buffered SFTP writes are flushed.
	if err := remoteFile.Close(); err != nil {
		return fmt.Errorf("failed to finalize upload: %w", err)
	}
	if tempPath != "" {
		if err := replaceRemoteFile(sftpClient, tempPath, remotePath); err != nil {
			return fmt.Errorf("failed to replace remote destination: %w", err)
		}
		tempPath = ""
	}

	return nil
}

func newRemoteUploadTempPath(remotePath string) (string, error) {
	var data [12]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return path.Join(path.Dir(remotePath), ".win-sshpass-upload-"+hex.EncodeToString(data[:])+".tmp"), nil
}

// replaceRemoteFile prefers OpenSSH's atomic POSIX rename extension and falls
// back to the standard SFTP rename (which some servers implement atomically).
func replaceRemoteFile(client *sftp.Client, oldPath, newPath string) error {
	return ReplaceFilePreservingMetadata(client, oldPath, newPath)
}

// uploadDirectory uploads an entire directory
func uploadDirectory(sftpClient *sftp.Client, localPath, remotePath string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	// get local directory base name
	localBase := localBaseName(localPath)

	// ensure remote directory exists
	remoteDir := joinRemotePath(remotePath, localBase)
	return uploadDirectoryInto(sftpClient, localPath, remoteDir, resetTimeout, progress, resume)
}

func uploadDirectoryInto(sftpClient *sftp.Client, localPath, remoteDir string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	if err := sftpClient.MkdirAll(remoteDir); err != nil {
		return fmt.Errorf("failed to create remote directory: %w", err)
	}

	// filepath.Walk does not follow a symlink/junction at its root even though
	// uploadFile used os.Stat (which does). Resolve only the root so a link to
	// a directory uploads the directory's contents under the requested name.
	walkRoot := localPath
	if resolved, err := resolveLocalRoot(localPath); err == nil {
		walkRoot = resolved
	}

	// walk local directory
	return filepath.Walk(walkRoot, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// calculate relative path
		relPath, err := filepath.Rel(walkRoot, filePath)
		if err != nil {
			return err
		}

		// convert Windows relative path to Unix style
		relPath = toSlash(relPath)

		// remote full path
		remoteFullPath := joinRemotePath(remoteDir, relPath)

		if info.IsDir() {
			// create remote directory
			return sftpClient.MkdirAll(remoteFullPath)
		}

		// upload file
		return uploadSingleFile(sftpClient, filePath, remoteFullPath, resetTimeout, progress, resume)
	})
}

// resolveLocalRoot follows symlinks and Windows junctions at the root only.
// filepath.EvalSymlinks returns Windows junctions unchanged, so use
// Lstat/Readlink directly (repeated for chained links).
func resolveLocalRoot(localPath string) (string, error) {
	current := localPath
	for i := 0; i < 40; i++ {
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if !isLocalReparse(info) {
			return current, nil
		}
		target, err := os.Readlink(current)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		current = filepath.Clean(target)
	}
	return "", fmt.Errorf("too many symbolic links or junctions at %s", localPath)
}

// downloadFile downloads a file or directory from the remote server.
// resetTimeout is called on each data transfer to keep the operation timeout alive.
func downloadFile(sftpClient *sftp.Client, remotePath, localPath string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	// check if remote path is a file or directory
	remoteInfo, err := sftpClient.Stat(remotePath)
	if err != nil {
		return fmt.Errorf("failed to get remote file info: %w", err)
	}

	if remoteInfo.IsDir() {
		return downloadDirectory(sftpClient, remotePath, localPath, resetTimeout, progress, resume)
	}
	return downloadSingleFile(sftpClient, remotePath, localPath, resetTimeout, progress, resume)
}

// downloadSingleFile downloads a single file
func downloadSingleFile(sftpClient *sftp.Client, remotePath, localPath string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	// check if local path is a directory
	localFileInfo, err := os.Stat(localPath)
	if err == nil && localFileInfo.IsDir() {
		root := localPath
		localPath, err = safeLocalJoin(localPath, remoteBaseName(remotePath))
		if err != nil {
			return fmt.Errorf("unsafe remote path %q: %w", remotePath, err)
		}
		if err := EnsureNoLocalReparse(root, localPath); err != nil {
			return fmt.Errorf("unsafe local destination %q: %w", localPath, err)
		}
	} else if info, lstatErr := os.Lstat(localPath); lstatErr == nil && isLocalReparse(info) {
		return fmt.Errorf("unsafe local destination %q: symbolic links and junctions are not followed", localPath)
	}

	// ensure local directory exists
	localDir := localDirName(localPath)
	if err := os.MkdirAll(localDir, 0755); err != nil {
		return fmt.Errorf("failed to create local directory: %w", err)
	}

	remoteFile, err := sftpClient.Open(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %w", err)
	}
	defer remoteFile.Close()

	// get remote file size
	fileInfo, err := remoteFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to get file info: %w", err)
	}
	fileSize := fileInfo.Size()
	desc := fmt.Sprintf("Downloading %s", remoteBaseName(remotePath))

	// determine transfer mode: resume or fresh start
	var offset int64
	var localFile *os.File

	if resume {
		if info, statErr := os.Stat(localPath); statErr == nil {
			localSize := info.Size()
			if localSize == fileSize {
				matches, cmpErr := remoteMatchesLocalFile(remoteFile, localPath, fileSize)
				if cmpErr != nil {
					return fmt.Errorf("failed to verify local file for resume: %w", cmpErr)
				}
				if matches {
					if progress != nil {
						progress(desc, fileSize, fileSize)
					}
					return nil
				}
				if _, seekErr := remoteFile.Seek(0, io.SeekStart); seekErr != nil {
					return fmt.Errorf("failed to rewind remote file after resume check: %w", seekErr)
				}
				localFile, err = os.Create(localPath)
				if err != nil {
					return fmt.Errorf("failed to reset mismatched local file: %w", err)
				}
			}
			if localSize > fileSize {
				// A stale local file from a longer/older remote file cannot be
				// repaired by appending; recreate it from the remote source.
				localFile, err = os.Create(localPath)
				if err != nil {
					return fmt.Errorf("failed to reset oversized local file: %w", err)
				}
			} else if localSize < fileSize {
				matches, cmpErr := remoteMatchesLocalFile(remoteFile, localPath, localSize)
				if cmpErr != nil {
					return fmt.Errorf("failed to verify local file prefix for resume: %w", cmpErr)
				}
				if matches {
					// partial file exists and its prefix matches — append.
					offset = localSize
					if _, seekErr := remoteFile.Seek(offset, io.SeekStart); seekErr != nil {
						return fmt.Errorf("failed to seek remote file for resume: %w", seekErr)
					}
					localFile, err = os.OpenFile(localPath, os.O_WRONLY|os.O_APPEND, 0644)
					if err != nil {
						return fmt.Errorf("failed to open local file for append: %w", err)
					}
				} else {
					// The partial local file is not a prefix of the remote
					// file. Appending would corrupt it; restart from zero.
					if _, seekErr := remoteFile.Seek(0, io.SeekStart); seekErr != nil {
						return fmt.Errorf("failed to rewind remote file after resume check: %w", seekErr)
					}
					localFile, err = os.Create(localPath)
					if err != nil {
						return fmt.Errorf("failed to reset mismatched local file: %w", err)
					}
				}
			}
		} else {
			// local file does not exist — create fresh
			localFile, err = os.Create(localPath)
			if err != nil {
				return fmt.Errorf("failed to create local file: %w", err)
			}
		}
	} else {
		localFile, err = os.Create(localPath)
		if err != nil {
			return fmt.Errorf("failed to create local file: %w", err)
		}
	}
	defer localFile.Close()

	// build the read pipeline: remote file -> progress counter -> timeout reset
	var r io.Reader = remoteFile
	if progress != nil {
		progress(desc, offset, fileSize)
		r = &progressReader{r: remoteFile, desc: desc, sent: offset, total: fileSize, fn: progress}
	}
	remoteReader := &timeoutReader{r: r, reset: resetTimeout}
	if _, err := io.Copy(localFile, remoteReader); err != nil {
		return fmt.Errorf("failed to download file: %w", err)
	}

	// flush data to disk for reliability
	if err := localFile.Sync(); err != nil {
		return fmt.Errorf("failed to sync file: %w", err)
	}

	return nil
}

func equalReaderPrefix(a, b io.Reader, n int64) (bool, error) {
	bufA := make([]byte, 64<<10)
	bufB := make([]byte, 64<<10)
	for n > 0 {
		chunk := int64(len(bufA))
		if n < chunk {
			chunk = n
		}
		if _, err := io.ReadFull(a, bufA[:chunk]); err != nil {
			return false, err
		}
		if _, err := io.ReadFull(b, bufB[:chunk]); err != nil {
			return false, err
		}
		if !bytes.Equal(bufA[:chunk], bufB[:chunk]) {
			return false, nil
		}
		n -= chunk
	}
	return true, nil
}

func remoteMatchesLocalPrefix(sftpClient *sftp.Client, remotePath string, localFile *os.File, n int64) (bool, error) {
	if n == 0 {
		return true, nil
	}
	if _, err := localFile.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	defer localFile.Seek(0, io.SeekStart)
	remoteFile, err := sftpClient.Open(remotePath)
	if err != nil {
		return false, err
	}
	defer remoteFile.Close()
	return equalReaderPrefix(remoteFile, localFile, n)
}

func remoteMatchesLocalFile(remoteFile *sftp.File, localPath string, n int64) (bool, error) {
	if n == 0 {
		return true, nil
	}
	if _, err := remoteFile.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	localFile, err := os.Open(localPath)
	if err != nil {
		return false, err
	}
	defer localFile.Close()
	return equalReaderPrefix(remoteFile, localFile, n)
}

// downloadDirectory downloads an entire directory
func downloadDirectory(sftpClient *sftp.Client, remotePath, localPath string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	// get remote directory name (trim trailing / to avoid remoteBaseName returning empty string)
	remoteRoot := strings.TrimRight(remotePath, "/")
	remoteBase := ""
	if remoteRoot != "" {
		remoteBase = remoteBaseName(remoteRoot)
	}

	// ensure local directory exists
	localDir := localPath
	var err error
	if remoteBase != "" {
		localDir, err = safeLocalJoin(localPath, remoteBase)
		if err != nil {
			return fmt.Errorf("unsafe remote path %q: %w", remotePath, err)
		}
	}
	return downloadDirectoryInto(sftpClient, remoteRoot, localDir, resetTimeout, progress, resume)
}

func downloadDirectoryInto(sftpClient *sftp.Client, remoteRoot, localDir string, resetTimeout func(), progress ProgressFunc, resume bool) error {
	if err := os.MkdirAll(localDir, 0755); err != nil {
		return fmt.Errorf("failed to create local directory: %w", err)
	}

	// Walkers may return cleaned paths. Clean the root the same way before
	// using it as a prefix, otherwise roots containing "./" or ".." produce
	// nested duplicate local paths.
	if remoteRoot != "" {
		remoteRoot = strings.TrimRight(path.Clean(remoteRoot), "/")
	}
	// ensure remote path ends with / for relative path calculation
	remotePath := remoteRoot + "/"

	// walk remote directory
	walker := sftpClient.Walk(remotePath)
	for walker.Step() {
		if err := walker.Err(); err != nil {
			return err
		}

		remoteFilePath := walker.Path()

		// calculate relative path (remove remote base path)
		relPath := strings.TrimPrefix(remoteFilePath, remotePath)
		if relPath == "" {
			continue
		}

		// Remote names are untrusted: on Windows a backslash in a POSIX remote
		// filename is a path separator locally, so verify the joined path stays
		// under localDir before creating directories or files.
		localFullPath, err := safeLocalJoin(localDir, relPath)
		if err != nil {
			return fmt.Errorf("unsafe remote path %q: %w", remoteFilePath, err)
		}
		if err := EnsureNoLocalReparse(localDir, localFullPath); err != nil {
			return fmt.Errorf("unsafe local destination %q: %w", localFullPath, err)
		}

		info := walker.Stat()
		if info.IsDir() {
			// create local directory
			if err := os.MkdirAll(localFullPath, 0755); err != nil {
				return err
			}
		} else {
			// download file
			if err := downloadSingleFile(sftpClient, remoteFilePath, localFullPath, resetTimeout, progress, resume); err != nil {
				return err
			}
		}
	}

	return nil
}

func joinRemotePath(elems ...string) string { return path.Join(elems...) }

func joinLocalPath(elems ...string) string { return filepath.Join(elems...) }

func safeLocalJoin(root, rel string) (string, error) {
	candidate := joinLocalPath(root, filepath.FromSlash(rel))
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(absRoot, absCandidate)
	if err != nil {
		return "", err
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("path escapes destination directory")
	}
	return candidate, nil
}

// EnsureNoLocalReparse rejects existing symlinks or Windows junction/reparse
// points below root. A lexical containment check alone is insufficient because
// os.MkdirAll/os.Create would follow such an entry outside the destination.
func EnsureNoLocalReparse(root, candidate string) error {
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	absoluteCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absoluteRoot, absoluteCandidate)
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	current := absoluteRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if isLocalReparse(info) {
			return fmt.Errorf("path contains a symbolic link or junction: %s", current)
		}
	}
	return nil
}

func remoteBaseName(p string) string { return path.Base(p) }

func localBaseName(p string) string { return filepath.Base(p) }

func remoteDirName(p string) string { return path.Dir(p) }

func localDirName(p string) string { return filepath.Dir(p) }

func toSlash(p string) string { return filepath.ToSlash(p) }
