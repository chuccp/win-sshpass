package webapp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sshpass "github.com/chuccp/win-sshpass"
	transferpkg "github.com/chuccp/win-sshpass/internal/transfer"
)

const (
	transferRunning   = "running"
	transferCompleted = "completed"
	transferFailed    = "failed"

	transferDirectionUpload   = "upload"
	transferDirectionDownload = "download"

	// maxMCPTransferJobs bounds retained transfer history per Web session.
	maxMCPTransferJobs = 100
)

// webTransfer is the narrow upload/download surface used by asynchronous MCP
// jobs. Unlike webFileSystem, which serves the browser file manager, it maps
// directly to the SDK's SFTP transfer client.
type webTransfer interface {
	Upload(localPath, remotePath string) error
	Download(remotePath, localPath string) error
	Stat(remotePath string) (os.FileInfo, error)
	Close() error
}

type webTransferProvider interface {
	OpenTransfer(progress sshpass.ProgressFunc) (webTransfer, error)
}

func (c *sshpassWebClient) OpenTransfer(progress sshpass.ProgressFunc) (webTransfer, error) {
	client, err := c.client.SFTPWithProgress(progress)
	if err != nil {
		return nil, err
	}
	return &sshpassWebTransfer{client: client}, nil
}

type sshpassWebTransfer struct {
	client *sshpass.SFTPClient
}

func (t *sshpassWebTransfer) Upload(localPath, remotePath string) error {
	return t.client.Upload(localPath, remotePath)
}

func (t *sshpassWebTransfer) Download(remotePath, localPath string) error {
	return t.client.Download(remotePath, localPath)
}

func (t *sshpassWebTransfer) Stat(remotePath string) (os.FileInfo, error) {
	return t.client.SFTP().Stat(remotePath)
}

func (t *sshpassWebTransfer) Close() error { return t.client.Close() }

// mcpTransferStatus is the structured result returned by the asynchronous
// transfer tools. Times use RFC 3339 encoding through encoding/json.
type mcpTransferStatus struct {
	JobID            string     `json:"job_id"`
	Direction        string     `json:"direction"`
	Status           string     `json:"status"`
	LocalPath        string     `json:"local_path"`
	RemotePath       string     `json:"remote_path"`
	BytesTransferred int64      `json:"bytes_transferred"`
	TotalBytes       int64      `json:"total_bytes"`
	Percent          int        `json:"percent"`
	Error            string     `json:"error,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

type mcpTransferList struct {
	Transfers []mcpTransferStatus `json:"transfers"`
	Count     int                 `json:"count"`
}

// mcpTransferJob holds one background upload or download. Its immutable path
// fields are set before the worker starts; mutable progress/state is guarded by
// mu and exposed only through snapshot values.
type mcpTransferJob struct {
	mu sync.RWMutex

	id         string
	direction  string
	localPath  string
	remotePath string
	startedAt  time.Time

	status           string
	bytesTransferred int64
	totalBytes       int64
	errMsg           string
	finishedAt       *time.Time
}

func (j *mcpTransferJob) reportProgress(_ string, sent, total int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status != transferRunning {
		return
	}
	if sent < 0 {
		sent = 0
	}
	if total < 0 {
		total = 0
	}
	j.totalBytes = total
	if total > 0 && sent > total {
		sent = total
	}
	j.bytesTransferred = sent
}

func (j *mcpTransferJob) finish(err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status != transferRunning {
		return
	}
	now := time.Now()
	j.finishedAt = &now
	if err != nil {
		j.status = transferFailed
		j.errMsg = err.Error()
		return
	}
	j.status = transferCompleted
	j.bytesTransferred = j.totalBytes
}

func (j *mcpTransferJob) snapshot() mcpTransferStatus {
	j.mu.RLock()
	defer j.mu.RUnlock()
	status := mcpTransferStatus{
		JobID:            j.id,
		Direction:        j.direction,
		Status:           j.status,
		LocalPath:        j.localPath,
		RemotePath:       j.remotePath,
		BytesTransferred: j.bytesTransferred,
		TotalBytes:       j.totalBytes,
		Error:            j.errMsg,
		StartedAt:        j.startedAt,
	}
	if j.status == transferCompleted {
		status.Percent = 100
	} else if j.totalBytes > 0 {
		status.Percent = int(float64(j.bytesTransferred) * 100 / float64(j.totalBytes))
		if status.Percent > 100 {
			status.Percent = 100
		}
	}
	if j.finishedAt != nil {
		finished := *j.finishedAt
		status.FinishedAt = &finished
	}
	return status
}

func newMCPJobID() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

func mcpTransferToolResult(job *mcpTransferJob) mcpToolResult {
	status := job.snapshot()
	data, _ := json.MarshalIndent(status, "", "  ")
	return mcpToolResult{
		Content:           []mcpContent{{Type: "text", Text: string(data)}},
		StructuredContent: status,
	}
}

func (a *webApp) startMCPTransfer(session *webSession, direction string, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		LocalPath  string `json:"local_path"`
		RemotePath string `json:"remote_path"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpToolError("invalid arguments: " + err.Error())
	}
	if strings.TrimSpace(args.LocalPath) == "" || strings.TrimSpace(args.RemotePath) == "" {
		return mcpToolError("local_path and remote_path are required")
	}
	args.LocalPath = expandWebPath(args.LocalPath)

	provider, ok := session.client.(webTransferProvider)
	if !ok {
		return mcpToolError("asynchronous SFTP transfers are unavailable for this connection")
	}

	job := &mcpTransferJob{
		direction:  direction,
		localPath:  args.LocalPath,
		remotePath: args.RemotePath,
		status:     transferRunning,
		startedAt:  time.Now(),
	}
	if direction == transferDirectionUpload {
		info, err := os.Stat(args.LocalPath)
		if err != nil {
			return mcpToolError("cannot stat local file: " + err.Error())
		}
		if !info.Mode().IsRegular() {
			return mcpToolError("local_path must be a regular file")
		}
		job.totalBytes = info.Size()
	}

	id, err := newMCPJobID()
	if err != nil {
		return mcpToolError("failed to create transfer job: " + err.Error())
	}
	job.id = id

	handle, err := provider.OpenTransfer(job.reportProgress)
	if err != nil {
		return mcpToolError("cannot open SFTP transfer: " + err.Error())
	}
	if direction == transferDirectionDownload {
		info, statErr := handle.Stat(args.RemotePath)
		if statErr != nil {
			_ = handle.Close()
			return mcpToolError("cannot stat remote file: " + statErr.Error())
		}
		if !info.Mode().IsRegular() {
			_ = handle.Close()
			return mcpToolError("remote_path must be a regular file")
		}
		job.totalBytes = info.Size()
		if localInfo, statErr := os.Stat(args.LocalPath); statErr == nil && localInfo.IsDir() {
			job.localPath, err = safeMCPLocalJoin(args.LocalPath, path.Base(args.RemotePath))
			if err != nil {
				_ = handle.Close()
				return mcpToolError("unsafe remote path: " + err.Error())
			}
			if err := transferpkg.EnsureNoLocalReparse(args.LocalPath, job.localPath); err != nil {
				_ = handle.Close()
				return mcpToolError("unsafe remote path: " + err.Error())
			}
		}
	} else {
		if remoteInfo, statErr := handle.Stat(args.RemotePath); statErr == nil && remoteInfo != nil && remoteInfo.IsDir() {
			job.remotePath = path.Join(args.RemotePath, filepath.Base(args.LocalPath))
		} else if strings.HasSuffix(args.RemotePath, "/") {
			job.remotePath = path.Join(args.RemotePath, filepath.Base(args.LocalPath))
		}
	}
	session.addTransferJob(job)

	go func() {
		var transferErr error
		if direction == transferDirectionUpload {
			transferErr = handle.Upload(args.LocalPath, job.remotePath)
		} else {
			transferErr = handle.Download(args.RemotePath, job.localPath)
		}
		_ = handle.Close()
		job.finish(transferErr)
	}()

	return mcpTransferToolResult(job)
}

// safeMCPLocalJoin resolves an untrusted remote basename below a local target
// directory. Windows treats backslashes in POSIX remote filenames as path
// separators, so a bare filepath.Join could escape the chosen directory.
func safeMCPLocalJoin(root, name string) (string, error) {
	candidate := filepath.Join(root, name)
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absoluteCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absoluteRoot, absoluteCandidate)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path escapes destination directory")
	}
	return candidate, nil
}

func (a *webApp) mcpTransferStatus(session *webSession, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpToolError("invalid arguments: " + err.Error())
	}
	args.JobID = strings.TrimSpace(args.JobID)
	if args.JobID == "" {
		return mcpToolError("job_id is required")
	}
	job := session.transferJob(args.JobID)
	if job == nil {
		return mcpToolError("transfer job not found")
	}
	return mcpTransferToolResult(job)
}

func (a *webApp) mcpTransferList(session *webSession, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		Status string `json:"status"`
	}
	if trimmed := strings.TrimSpace(string(rawArgs)); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return mcpToolError("invalid arguments: " + err.Error())
		}
	}
	args.Status = strings.ToLower(strings.TrimSpace(args.Status))
	switch args.Status {
	case "", transferRunning, transferCompleted, transferFailed:
	default:
		return mcpToolError("status must be one of: running, completed, failed")
	}

	transfers := session.listTransferStatuses(args.Status)
	result := mcpTransferList{Transfers: transfers, Count: len(transfers)}
	data, _ := json.MarshalIndent(result, "", "  ")
	return mcpToolResult{
		Content:           []mcpContent{{Type: "text", Text: string(data)}},
		StructuredContent: result,
	}
}

func (s *webSession) listTransferStatuses(statusFilter string) []mcpTransferStatus {
	s.jobsMu.Lock()
	order := append([]*mcpTransferJob(nil), s.transferOrder...)
	s.jobsMu.Unlock()
	transfers := make([]mcpTransferStatus, 0, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		status := order[i].snapshot()
		if statusFilter == "" || status.Status == statusFilter {
			transfers = append(transfers, status)
		}
	}
	return transfers
}

func (s *webSession) addTransferJob(job *mcpTransferJob) {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.transferJobs == nil {
		s.transferJobs = make(map[string]*mcpTransferJob)
	}
	if s.transferJobs[job.id] == nil {
		s.transferOrder = append(s.transferOrder, job)
	}
	s.transferJobs[job.id] = job
	for len(s.transferOrder) > maxMCPTransferJobs {
		victim := -1
		for i, candidate := range s.transferOrder {
			if !candidate.isRunning() {
				victim = i
				break
			}
		}
		if victim < 0 {
			break
		}
		delete(s.transferJobs, s.transferOrder[victim].id)
		s.transferOrder = append(s.transferOrder[:victim], s.transferOrder[victim+1:]...)
	}
}

func (s *webSession) transferJob(id string) *mcpTransferJob {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	return s.transferJobs[id]
}
