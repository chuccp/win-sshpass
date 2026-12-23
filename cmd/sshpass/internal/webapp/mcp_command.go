package webapp

import (
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"

	sshpass "github.com/chuccp/win-sshpass"
	"golang.org/x/crypto/ssh"
)

const (
	commandRunning   = "running"
	commandCompleted = "completed"
	commandFailed    = "failed"
)

// webCommand is a command already started on the remote host. Wait blocks
// until it exits; Close releases the SSH session after Wait returns.
type webCommand interface {
	Wait() error
	Close() error
}

type webCommandProvider interface {
	StartCommand(command string, stdout, stderr io.Writer) (webCommand, error)
}

// StartCommand starts a command in a dedicated SSH session and streams its
// output to the supplied writers. It returns as soon as the remote exec request
// has been accepted, without waiting for the process to exit.
func (c *sshpassWebClient) StartCommand(command string, stdout, stderr io.Writer) (webCommand, error) {
	if c.client.Config().Background {
		command = sshpass.BackgroundCommand(command)
	}
	session, err := c.client.SSHClient().NewSession()
	if err != nil {
		return nil, err
	}
	session.Stdout = stdout
	session.Stderr = stderr
	if err := session.Start(command); err != nil {
		_ = session.Close()
		return nil, err
	}
	return &sshpassWebCommand{session: session}, nil
}

type sshpassWebCommand struct {
	session *ssh.Session
}

func (c *sshpassWebCommand) Wait() error  { return c.session.Wait() }
func (c *sshpassWebCommand) Close() error { return c.session.Close() }

// commandOutputBuffer is an io.Writer that can be read safely while the remote
// command is still appending output. String returns a snapshot copy.
type commandOutputBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *commandOutputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.buf = append(b.buf, p...)
	b.mu.Unlock()
	return len(p), nil
}

func (b *commandOutputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

type mcpCommandStatus struct {
	JobID      string     `json:"job_id"`
	Command    string     `json:"command"`
	Status     string     `json:"status"`
	Stdout     string     `json:"stdout"`
	Stderr     string     `json:"stderr"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type mcpCommandJob struct {
	mu         sync.RWMutex
	id         string
	command    string
	stdout     *commandOutputBuffer
	stderr     *commandOutputBuffer
	status     string
	exitCode   *int
	errMsg     string
	startedAt  time.Time
	finishedAt *time.Time
}

func (j *mcpCommandJob) finish(waitErr error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status != commandRunning {
		return
	}
	now := time.Now()
	j.finishedAt = &now
	if waitErr == nil {
		code := 0
		j.exitCode = &code
		j.status = commandCompleted
		return
	}
	if code, ok := sshpass.ExitCodeFromError(waitErr); ok {
		j.exitCode = &code
		j.status = commandCompleted
		return
	}
	j.status = commandFailed
	j.errMsg = waitErr.Error()
}

func (j *mcpCommandJob) snapshot() mcpCommandStatus {
	j.mu.RLock()
	defer j.mu.RUnlock()
	status := mcpCommandStatus{
		JobID:     j.id,
		Command:   j.command,
		Status:    j.status,
		Stdout:    j.stdout.String(),
		Stderr:    j.stderr.String(),
		Error:     j.errMsg,
		StartedAt: j.startedAt,
	}
	if j.exitCode != nil {
		code := *j.exitCode
		status.ExitCode = &code
	}
	if j.finishedAt != nil {
		finished := *j.finishedAt
		status.FinishedAt = &finished
	}
	return status
}

func mcpCommandToolResult(job *mcpCommandJob) mcpToolResult {
	status := job.snapshot()
	data, _ := json.MarshalIndent(status, "", "  ")
	return mcpToolResult{
		Content:           []mcpContent{{Type: "text", Text: string(data)}},
		StructuredContent: status,
	}
}

func (a *webApp) startMCPCommand(session *webSession, rawArgs json.RawMessage) mcpToolResult {
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return mcpToolError("invalid arguments: " + err.Error())
	}
	if strings.TrimSpace(args.Command) == "" {
		return mcpToolError("command is required")
	}
	provider, ok := session.client.(webCommandProvider)
	if !ok {
		return mcpToolError("asynchronous commands are unavailable for this connection")
	}
	id, err := newMCPJobID()
	if err != nil {
		return mcpToolError("failed to create command job: " + err.Error())
	}
	job := &mcpCommandJob{
		id:        id,
		command:   args.Command,
		stdout:    &commandOutputBuffer{},
		stderr:    &commandOutputBuffer{},
		status:    commandRunning,
		startedAt: time.Now(),
	}
	handle, err := provider.StartCommand(args.Command, job.stdout, job.stderr)
	if err != nil {
		return mcpToolError("command failed to start: " + err.Error())
	}
	session.addCommandJob(job)
	go func() {
		waitErr := handle.Wait()
		_ = handle.Close()
		job.finish(waitErr)
	}()
	return mcpCommandToolResult(job)
}

func (a *webApp) mcpCommandStatus(session *webSession, rawArgs json.RawMessage) mcpToolResult {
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
	job := session.commandJob(args.JobID)
	if job == nil {
		return mcpToolError("command job not found")
	}
	return mcpCommandToolResult(job)
}

func (s *webSession) addCommandJob(job *mcpCommandJob) {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.commandJobs == nil {
		s.commandJobs = make(map[string]*mcpCommandJob)
	}
	s.commandJobs[job.id] = job
}

func (s *webSession) commandJob(id string) *mcpCommandJob {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	return s.commandJobs[id]
}
