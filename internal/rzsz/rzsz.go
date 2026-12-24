package rzsz

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/chuccp/win-sshpass/internal/operation"
	"golang.org/x/term"
)

type ProgressFunc = operation.ProgressFunc
type FileSelector = operation.FileSelector

// FileTransfer is the small file-operation surface used by the shell fallback.
type FileTransfer interface {
	Getwd() (string, error)
	Upload(localPath, remotePath string) error
	Download(remotePath, localPath string) error
	// Stat reports whether a remote path exists and is accessible.
	Stat(remotePath string) error
}

// Monitor monitors SSH session OUTPUT for rz/sz commands that the remote
// shell can't find. When "command not found" is detected and the command was
// rz or sz, the handler runs locally via SFTP.
//
// This approach requires NO input interception at all — input goes directly
// to the remote shell. This means full echo, tab completion, command history,
// copy-paste, and all other terminal features work normally. rz/sz is detected
// purely from the remote's output, so it works regardless of how the command
// was entered.
type Monitor struct {
	transfer FileTransfer
	stdin    *os.File
	oldState *term.State
	selector FileSelector
	stdout   io.Writer
	stderr   io.Writer
	logger   *slog.Logger

	mu            sync.Mutex
	recent        []byte      // rolling buffer of recent output
	Handled       bool        // set when a command is being handled (prevents re-trigger)
	promptWaiting bool        // a handler prompt is blocked on input
	cprWindow     []time.Time // timestamps of cursor-position queries awaiting a reply

	inputMu     sync.Mutex
	inputLine   []byte
	lastCommand string
	inputEscape int

	// prompt carries input typed while a handler prompt is active. The input
	// mirror diverts keystrokes here so the handler's prompt and the session's
	// stdin pump never race for the terminal.
	prompt   *promptBuffer
	mirrored bool

	restored bool // local terminal is in cooked mode (restoreTerminal applied)

	// test hooks
	onRZ func(localPath string)
	onSZ func(remotePath, localPath string)
}

func New(stdin *os.File, files FileTransfer, oldState *term.State, selector FileSelector, stdout, stderr io.Writer, logger *slog.Logger) *Monitor {
	m := &Monitor{
		stdin:    stdin,
		transfer: files,
		oldState: oldState,
		selector: selector,
		stdout:   stdout,
		stderr:   stderr,
		logger:   logger,
	}
	return m
}

// WrapInput mirrors terminal input so the handler can recover rz/sz arguments.
// It also arms the prompt buffer that handler prompts read from. prompt and
// mirrored are fixed once here and only read afterwards.
func (m *Monitor) WrapInput(r io.Reader) io.Reader {
	if m.prompt == nil {
		m.prompt = newPromptBuffer()
	}
	m.mirrored = true
	return &terminalInputMirror{r: r, monitor: m}
}

func (m *Monitor) isHandling() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Handled
}

func (m *Monitor) setPromptWaiting(v bool) {
	m.mu.Lock()
	m.promptWaiting = v
	m.mu.Unlock()
}

func (m *Monitor) promptWaitingNow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.promptWaiting
}

// noteCursorQuery records an ESC[6n cursor-position query seen in the output
// stream. The terminal will answer with an ESC[<row>;<col>R reply on input.
func (m *Monitor) noteCursorQuery() {
	m.mu.Lock()
	m.cprWindow = append(m.cprWindow, time.Now())
	m.mu.Unlock()
}

// noteCPReply reports whether a cursor-position reply should be forwarded to
// the remote. Only replies to a recent query are terminal protocol traffic;
// stray or late replies have no consumer and the remote shell would execute
// them as typed input (e.g. "-sh: [30: not found").
func (m *Monitor) noteCPReply(seq []byte) bool {
	if !isCursorReply(seq) {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for len(m.cprWindow) > 0 && now.Sub(m.cprWindow[0]) > time.Second {
		m.cprWindow = m.cprWindow[1:]
	}
	if len(m.cprWindow) > 0 {
		m.cprWindow = m.cprWindow[1:]
		return true
	}
	return false
}

// feedPrompt routes input bytes to the active handler prompt. Never blocks:
// bytes typed while no prompt is waiting are dropped at the next promptReset.
func (m *Monitor) feedPrompt(p []byte) {
	if m.prompt != nil {
		_, _ = m.prompt.Write(p)
	}
}

// closePrompt releases a prompt blocked on input (terminal EOF).
func (m *Monitor) closePrompt() {
	if m.prompt != nil {
		m.prompt.Close()
	}
}

// promptReset drops leftover diverted input before a new handler starts.
func (m *Monitor) promptReset() {
	if m.prompt != nil {
		m.prompt.Reset()
	}
}

// readLine reads one line for a handler prompt. When the input mirror is
// active the line comes from the diverted prompt input; direct handler use
// (tests) falls back to stdin.
func (m *Monitor) readLine() string {
	if m.mirrored && m.prompt != nil {
		m.setPromptWaiting(true)
		line := readLineFromStdin(m.prompt)
		m.setPromptWaiting(false)
		return line
	}
	return readLineFromStdin(m.stdin)
}

// promptBuffer collects input diverted while a handler prompt is active. It
// never blocks the writer, so keystrokes typed while no prompt is waiting
// cannot stall the session's stdin pump.
type promptBuffer struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	closed bool
}

func newPromptBuffer() *promptBuffer {
	b := &promptBuffer{}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *promptBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.buf = append(b.buf, p...)
	b.mu.Unlock()
	b.cond.Broadcast()
	return len(p), nil
}

func (b *promptBuffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.buf) == 0 && !b.closed {
		b.cond.Wait()
	}
	if len(b.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.buf)
	b.buf = b.buf[n:]
	return n, nil
}

// Close releases a blocked reader (terminal EOF).
func (b *promptBuffer) Close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.cond.Broadcast()
}

// Reset drops leftover input and reopens the buffer for the next prompt.
func (b *promptBuffer) Reset() {
	b.mu.Lock()
	b.buf = b.buf[:0]
	b.closed = false
	b.mu.Unlock()
}

// WrapOutput passes shell output through while watching for rz/sz failures.
func (m *Monitor) WrapOutput(w io.Writer) io.Writer {
	return &outputWriter{monitor: m, out: w}
}

// outputWriter wraps the session stdout writer, passing all output through
// while scanning for rz/sz "command not found" patterns and cursor queries.
type outputWriter struct {
	monitor   *Monitor
	out       io.Writer
	qcarry    []byte // tail of the previous chunk, for split ESC[6n queries
	scanCarry []byte // tail of the previous chunk, for split not-found markers
}

func (w *outputWriter) Write(p []byte) (int, error) {
	// Track queries before the terminal sees them so a fast reply cannot arrive
	// before the query is recorded (it would be dropped as unknown input).
	w.countCursorQueries(p)

	// Always pass output through immediately
	n, err := w.out.Write(p)

	// Check a small tail as well as the new chunk so a not-found marker split
	// across SSH output reads is still detected.
	scan := append(append([]byte(nil), w.scanCarry...), p...)
	hasNotFound := containsNotFound(scan)
	const scanCarrySize = 64
	if len(scan) > scanCarrySize {
		w.scanCarry = append(w.scanCarry[:0], scan[len(scan)-scanCarrySize:]...)
	} else {
		w.scanCarry = append(w.scanCarry[:0], scan...)
	}

	w.monitor.mu.Lock()

	// Skip if already handling a command
	if w.monitor.Handled {
		w.monitor.mu.Unlock()
		return n, err
	}

	// Update rolling buffer
	w.monitor.recent = append(w.monitor.recent, p...)
	if len(w.monitor.recent) > 4096 {
		w.monitor.recent = w.monitor.recent[len(w.monitor.recent)-4096:]
	}

	// Check if the new output (including a marker split over reads) contains "not found"
	if hasNotFound {
		// Consume the marker even when it is not actionable. Leaving it in the
		// carry buffer would let a later, unrelated output chunk (or a newly
		// typed command) reuse old output as evidence.
		w.scanCarry = w.scanCarry[:0]
		// Remote output is untrusted; an echoed prompt plus "not found" can be
		// printed by any program. Only a fresh rz/sz command actually typed on
		// the local terminal authorizes a local transfer. The error line must
		// also name that same command.
		var cmd string
		var args []string
		if w.monitor.mirrored {
			cmd, args = w.monitor.capturedRzszCommand()
			if cmd == "" || extractNotFoundErrorCommand(w.monitor.recent) != cmd {
				w.monitor.mu.Unlock()
				return n, err
			}
			w.monitor.clearCapturedRzszCommand()
		} else {
			// Compatibility for direct (non-interactive) Monitor use: there is
			// no local input mirror, so fall back to the echoed command line.
			cmd, args = extractCommandFromNotFound(w.monitor.recent)
			if cmd == "" {
				cmd, args = w.monitor.capturedRzszCommand()
			}
			if cmd != "" && len(args) == 0 {
				args = w.monitor.argsFromCapturedInput(cmd)
			}
		}
		args = sanitizeArgs(args)
		if cmd != "" {
			w.monitor.Handled = true
			w.monitor.recent = w.monitor.recent[:0]
			w.monitor.mu.Unlock()
			w.monitor.promptReset()

			// Run handler (blocks this goroutine — fine, remote is idle)
			if cmd == "rz" {
				path := ""
				if len(args) > 0 {
					path = args[0]
				}
				if w.monitor.onRZ != nil {
					w.monitor.onRZ(path)
				} else {
					w.monitor.handleRZ(path)
				}
			} else if cmd == "sz" {
				remotePath := ""
				localPath := ""
				if len(args) > 0 {
					remotePath = args[0]
				}
				if len(args) > 1 {
					localPath = args[1]
				}
				if w.monitor.onSZ != nil {
					w.monitor.onSZ(remotePath, localPath)
				} else {
					w.monitor.handleSZ(remotePath, localPath)
				}
			}

			w.monitor.mu.Lock()
			w.monitor.Handled = false
			w.monitor.mu.Unlock()
			return n, err
		}
	}

	w.monitor.mu.Unlock()
	return n, err
}

// countCursorQueries records ESC[6n cursor-position queries passing through
// the output stream, tolerating queries split across Write chunks.
func (w *outputWriter) countCursorQueries(p []byte) {
	combined := append(append([]byte{}, w.qcarry...), p...)
	query := []byte{0x1b, '[', '6', 'n'}
	for i := 0; i+len(query) <= len(combined); {
		if isCursorQuery(combined[i : i+len(query)]) {
			w.monitor.noteCursorQuery()
			i += len(query)
			continue
		}
		i++
	}
	if keep := len(query) - 1; len(combined) > keep {
		w.qcarry = append(w.qcarry[:0], combined[len(combined)-keep:]...)
	} else {
		w.qcarry = append(w.qcarry[:0], combined...)
	}
}

// containsNotFound checks if the output contains a "command not found" pattern.
func containsNotFound(p []byte) bool {
	lower := asciiLowerBytes(p)
	for _, marker := range notFoundMarkers {
		if bytes.Contains(lower, []byte(marker)) {
			return true
		}
	}
	return false
}

var notFoundMarkers = []string{
	"not found",
	"未找到命令",
}

func asciiLowerBytes(p []byte) []byte {
	out := make([]byte, len(p))
	copy(out, p)
	for i, b := range out {
		if b >= 'A' && b <= 'Z' {
			out[i] = b + ('a' - 'A')
		}
	}
	return out
}

func asciiLowerString(s string) string { return string(asciiLowerBytes([]byte(s))) }

func latestNotFoundMarker(s string) int {
	latest := -1
	for _, marker := range notFoundMarkers {
		if i := strings.LastIndex(s, marker); i > latest {
			latest = i
		}
	}
	return latest
}

// extractCommandFromNotFound finds the "not found" error line in the buffer,
// extracts the command name from it, then looks at the preceding line (the
// echoed command) for arguments. This avoids false positives from old buffer
// content.
func extractCommandFromNotFound(buf []byte) (string, []string) {
	s := string(buf)

	// Find "not found" (case-insensitive)
	// ASCII-only lowering preserves byte offsets. strings.ToLower can change
	// UTF-8 length for some Unicode characters, which would make nfIdx exceed
	// len(s) below and panic on untrusted terminal output.
	lowerS := asciiLowerString(s)
	nfIdx := latestNotFoundMarker(lowerS)
	if nfIdx < 0 {
		return "", nil
	}

	// Find the start of the line containing "not found"
	lineStart := strings.LastIndex(s[:nfIdx], "\n")
	if lineStart < 0 {
		lineStart = 0
	} else {
		lineStart++
	}

	// Extract the "not found" line
	lineEnd := strings.Index(s[nfIdx:], "\n")
	if lineEnd < 0 {
		lineEnd = len(s) - nfIdx
	}
	nfLine := s[lineStart : nfIdx+lineEnd]

	// Extract command name from the error line
	// bash: "-bash: rz: command not found"
	// zsh:  "zsh: command not found: rz"
	// sh:   "sh: rz: not found"
	cmd := ""
	for _, candidate := range []string{"rz", "sz"} {
		for _, f := range strings.Fields(nfLine) {
			f = strings.TrimSuffix(f, ":")
			if f == candidate {
				cmd = candidate
				break
			}
		}
		if cmd != "" {
			break
		}
	}
	if cmd == "" {
		return "", nil
	}

	// Find the echoed command line (the line before "not found"). Do not act
	// merely because arbitrary program output contains a shell-looking error:
	// the preceding line must look like a prompt followed by rz/sz (or start
	// directly with it).
	prevLineEnd := lineStart - 1
	if prevLineEnd <= 0 {
		return "", nil
	}
	prevLineStart := strings.LastIndex(s[:prevLineEnd], "\n")
	if prevLineStart < 0 {
		prevLineStart = 0
	} else {
		prevLineStart++
	}
	echoedLine := strings.TrimRight(s[prevLineStart:prevLineEnd], "\r")

	// Parse args from the echoed line
	fields := splitShellArgs(cleanArg(echoedLine))
	commandIndex := -1
	for i, f := range fields {
		if f != cmd {
			continue
		}
		if i == 0 || looksLikeShellPrompt(fields[i-1]) {
			commandIndex = i
			break
		}
	}
	if commandIndex < 0 {
		return "", nil
	}
	return cmd, fields[commandIndex+1:]
}

func looksLikeShellPrompt(token string) bool {
	if token == "" {
		return false
	}
	switch token[len(token)-1] {
	case '#', '$', '%', '>':
		return true
	default:
		return false
	}
}

// extractNotFoundErrorCommand extracts rz/sz from the shell's error line
// without requiring a preceding echoed command. It is used to match remote
// output against a command the user actually typed locally.
func extractNotFoundErrorCommand(buf []byte) string {
	s := string(buf)
	lowerS := asciiLowerString(s)
	nfIdx := latestNotFoundMarker(lowerS)
	if nfIdx < 0 {
		return ""
	}
	lineStart := strings.LastIndex(s[:nfIdx], "\n")
	if lineStart < 0 {
		lineStart = 0
	} else {
		lineStart++
	}
	lineEnd := strings.Index(s[nfIdx:], "\n")
	if lineEnd < 0 {
		lineEnd = len(s) - nfIdx
	}
	nfLine := s[lineStart : nfIdx+lineEnd]
	for _, candidate := range []string{"rz", "sz"} {
		for _, field := range strings.Fields(nfLine) {
			field = strings.TrimSuffix(field, ":")
			if field == candidate {
				return candidate
			}
		}
	}
	return ""
}

type terminalInputMirror struct {
	r       io.Reader
	monitor *Monitor
	seq     []byte // escape sequence being assembled
	outQ    []byte // assembled bytes waiting for the pump
	sawTerm bool   // last diverted byte was a line terminator
}

// Read forwards terminal input to the session's stdin pump while mirroring it
// for rz/sz argument recovery. Input is taken one byte at a time so it can be
// routed precisely: complete escape sequences are terminal protocol (cursor
// replies etc.) and always go to the remote, while typed text is diverted to a
// handler prompt the moment one becomes active — the prompt and the pump must
// never race for the terminal.
func (m *terminalInputMirror) Read(p []byte) (int, error) {
	for {
		if n := m.drain(p); n > 0 {
			return n, nil
		}
		var one [1]byte
		n, err := m.r.Read(one[:])
		if n > 0 {
			esc, done := m.monitor.captureInput(one[:n])
			if esc {
				m.seq = append(m.seq, one[0])
				if done {
					seq := m.seq
					m.seq = nil
					if m.monitor.noteCPReply(seq) {
						m.outQ = append(m.outQ, seq...)
					}
				}
				continue
			}
			if m.monitor.promptWaitingNow() {
				// Collapse line-terminator runs: console cooked mode delivers
				// CRLF and PTY ICRNL turns it into LF LF — the extra LF would
				// stay behind and answer the NEXT prompt with an empty line.
				// CR always passes, so consecutive Enter presses still work.
				if one[0] == '\n' && m.sawTerm {
					continue
				}
				m.sawTerm = one[0] == '\r' || one[0] == '\n'
				m.monitor.feedPrompt(one[:n])
				continue
			}
			m.sawTerm = false
			m.outQ = append(m.outQ, one[0])
			continue
		}
		if err != nil {
			if m.monitor.promptWaitingNow() {
				m.monitor.closePrompt()
			}
			if n := m.drain(p); n > 0 {
				return n, nil
			}
			return 0, err
		}
	}
}

// drain returns assembled bytes to the pump.
func (m *terminalInputMirror) drain(p []byte) int {
	if len(m.outQ) == 0 || len(p) == 0 {
		return 0
	}
	n := copy(p, m.outQ)
	m.outQ = m.outQ[n:]
	return n
}

// captureInput records input for rz/sz argument recovery. For the last byte it
// reports whether the byte belongs to an ANSI escape sequence and whether it
// completes one, so the input mirror can route terminal protocol traffic.
func (m *Monitor) captureInput(data []byte) (esc, done bool) {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()

	for _, b := range data {
		esc, done = false, false
		if m.inputEscape != 0 {
			esc = true
			switch m.inputEscape {
			case 1: // ESC
				switch b {
				case '[':
					m.inputEscape = 2 // CSI
				case ']':
					m.inputEscape = 3 // OSC
				default:
					m.inputEscape = 0 // two-byte escape
					done = true
				}
			case 2: // CSI ends with a byte in 0x40-0x7e
				if b >= 0x40 && b <= 0x7e {
					m.inputEscape = 0
					done = true
				}
			case 3: // OSC ends with BEL or ST (ESC \)
				if b == 0x07 {
					m.inputEscape = 0
					done = true
				} else if b == 0x1b {
					m.inputEscape = 4
				}
			case 4:
				if b == '\\' {
					m.inputEscape = 0
					done = true
				} else {
					m.inputEscape = 3
				}
			}
			continue
		}
		switch b {
		case 0x1b:
			m.inputEscape = 1
			esc = true
		case '\r', '\n':
			if line := strings.TrimSpace(string(m.inputLine)); line != "" {
				m.lastCommand = line
			}
			m.inputLine = m.inputLine[:0]
		case 0x7f, 0x08: // backspace / delete
			if len(m.inputLine) > 0 {
				m.inputLine = m.inputLine[:len(m.inputLine)-1]
			}
		case 0x15: // Ctrl+U
			m.inputLine = m.inputLine[:0]
		default:
			if b >= 0x20 {
				m.inputLine = append(m.inputLine, b)
			}
		}
	}
	return esc, done
}

func (m *Monitor) argsFromCapturedInput(command string) []string {
	m.inputMu.Lock()
	line := m.lastCommand
	m.inputMu.Unlock()
	return argsFromCommandLine(line, command)
}

func (m *Monitor) capturedRzszCommand() (string, []string) {
	m.inputMu.Lock()
	line := m.lastCommand
	m.inputMu.Unlock()
	fields := splitShellArgs(cleanArg(line))
	if len(fields) == 0 {
		return "", nil
	}
	switch fields[0] {
	case "rz", "sz":
		return fields[0], fields[1:]
	default:
		return "", nil
	}
}

func (m *Monitor) clearCapturedRzszCommand() {
	m.inputMu.Lock()
	m.lastCommand = ""
	m.inputMu.Unlock()
}

func argsFromCommandLine(line, command string) []string {
	fields := splitShellArgs(cleanArg(line))
	for i, field := range fields {
		if field == command {
			return fields[i+1:]
		}
	}
	return nil
}

// splitShellArgs parses the common POSIX shell quoting forms found in echoed
// command lines. It preserves spaces in quoted paths and backslashes inside
// double-quoted Windows paths while removing the quotes themselves.
func splitShellArgs(line string) []string {
	var args []string
	var current strings.Builder
	inWord := false
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				inWord = true
				continue
			}
			if quote == '"' && c == '\\' && i+1 < len(line) {
				next := line[i+1]
				if next == '\\' || next == '"' || next == '$' || next == '`' || next == '\n' {
					i++
					current.WriteByte(next)
					inWord = true
					continue
				}
			}
			current.WriteByte(c)
			inWord = true
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(line) {
				i++
				current.WriteByte(line[i])
			} else {
				current.WriteByte(c)
			}
			inWord = true
		case '\'', '"':
			quote = c
			inWord = true
		case ' ', '\t', '\r', '\n':
			if inWord {
				args = append(args, current.String())
				current.Reset()
				inWord = false
			}
		default:
			current.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		args = append(args, current.String())
	}
	return args
}

// sanitizeArgs cleans command arguments recovered from terminal output.
// Readline redraws (tab completion, cursor movement) can glue ANSI escape
// sequences and control bytes onto otherwise-valid paths, which makes them
// unusable as file names downstream (e.g. the save dialog rejects them with
// "file name is not valid").
func sanitizeArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a := cleanArg(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// cleanArg removes ANSI escape sequences and control bytes from s and trims
// surrounding whitespace. UTF-8 multibyte content is preserved.
func cleanArg(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = skipEscape(s, i)
			continue
		}
		if c := s[i]; c >= 0x20 && c != 0x7f {
			b.WriteByte(c)
		}
		i++
	}
	return strings.TrimSpace(b.String())
}

// skipEscape returns the index just past the ANSI escape sequence starting at
// i (s[i] == 0x1b): CSI (ESC [ ... final byte), OSC (ESC ] ... BEL or ST) and
// two-byte escapes.
func skipEscape(s string, i int) int {
	i++
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		for i++; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return i
	case ']':
		for i++; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return i
	default:
		return i + 1
	}
}

// isCursorReply reports whether seq is a cursor-position report,
// ESC [ <row> ; <col> R — the terminal's answer to an ESC[6n query.
func isCursorReply(seq []byte) bool {
	if len(seq) < 6 || seq[0] != 0x1b || seq[1] != '[' || seq[len(seq)-1] != 'R' {
		return false
	}
	seenSep := false
	for _, c := range seq[2 : len(seq)-1] {
		switch {
		case c == ';' && !seenSep:
			seenSep = true
		case c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return seenSep
}

// isCursorQuery reports whether b is the ESC[6n cursor-position request some
// remote line editors emit while redrawing their prompt.
func isCursorQuery(b []byte) bool {
	return bytes.Equal(b, []byte{0x1b, '[', '6', 'n'})
}

// downloadName derives a safe default file name for the save dialog from a
// remote path. Windows dialogs reject names that are empty, "." or contain
// reserved characters, trailing dots or control bytes ("file name is not
// valid") — those fall back to "download".
func downloadName(remotePath string) string {
	p := strings.ReplaceAll(remotePath, "\\", "/")
	p = strings.TrimRight(p, "/")
	name := path.Base(cleanArg(p))
	if name == "" || name == "." || name == ".." {
		return "download"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	name = strings.TrimRight(b.String(), ". ")
	if name == "" {
		return "download"
	}
	return name
}

// --- Handlers ---

func (m *Monitor) handleRZ(localPath string) {
	defer m.enterRawModeIfRestored()

	if localPath == "" && m.selector != nil {
		m.ensureRestored()
		path, err := m.selector.OpenFile()
		if err != nil {
			m.logger.Error("file dialog error", "op", "open", "err", err)
		} else {
			localPath = path
		}
	}
	if localPath == "" {
		m.ensureRestored()
		fmt.Fprint(m.stdout, "Local file path to upload: ")
		localPath = m.readLine()
	}

	if localPath == "" {
		fmt.Fprintln(m.stdout, "Upload cancelled")
		return
	}

	// Reject missing local files before uploading.
	if _, err := os.Stat(localPath); err != nil {
		fmt.Fprintf(m.stderr, "Local file not found: %s\n", localPath)
		return
	}

	remoteCwd, err := m.transfer.Getwd()
	if err != nil {
		remoteCwd = "."
	}

	fmt.Fprintf(m.stdout, "Uploading %s -> %s...\n", localPath, remoteCwd)
	if err := m.transfer.Upload(localPath, remoteCwd); err != nil {
		fmt.Fprintf(m.stderr, "Upload failed: %v\n", err)
	} else {
		fmt.Fprintln(m.stdout, "Upload complete")
	}
}

func (m *Monitor) handleSZ(remotePath, localPath string) {
	defer m.enterRawModeIfRestored()

	if remotePath == "" {
		// A hint, not an input prompt: sz needs the remote path as an argument.
		fmt.Fprintln(m.stderr, "Remote file path required: sz <remote> [local]")
		return
	}
	if strings.HasPrefix(remotePath, "//") {
		remotePath = remotePath[1:]
	}

	// Reject missing remote files before asking where to save.
	if err := m.transfer.Stat(remotePath); err != nil {
		fmt.Fprintf(m.stderr, "Remote file not found: %s\n", remotePath)
		return
	}

	confirmedByDialog := false
	if localPath == "" && m.selector != nil {
		m.ensureRestored()
		defaultName := downloadName(remotePath)
		saved, err := m.selector.SaveFile(defaultName)
		if err != nil {
			m.logger.Error("file dialog error", "op", "save", "err", err)
			localPath = defaultName
		} else if saved != "" {
			localPath = saved
			confirmedByDialog = true
		} else {
			// No dialog available (Linux) or the user declined it: fall back
			// to a stdin prompt, offering the derived name as the default.
			fmt.Fprintf(m.stdout, "Local file path to save [%s]: ", defaultName)
			localPath = m.readLine()
			if localPath == "" {
				localPath = defaultName
			}
		}
	}
	if localPath == "" {
		localPath = downloadName(remotePath)
	}
	// A name that ends in spaces or dots is invalid on Windows ("file name is
	// not valid") — strip them whatever source the path came from.
	localPath = strings.TrimRight(strings.TrimSpace(localPath), ". ")
	if localPath == "" {
		localPath = downloadName(remotePath)
	}
	if !confirmedByDialog {
		if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
			fmt.Fprintf(m.stdout, "Local file %s already exists. Overwrite? [y/N]: ", localPath)
			answer := strings.ToLower(strings.TrimSpace(m.readLine()))
			if answer != "y" && answer != "yes" {
				fmt.Fprintln(m.stdout, "Download cancelled")
				return
			}
		}
	}

	fmt.Fprintf(m.stdout, "Downloading %s -> %s...\n", remotePath, localPath)
	if err := m.transfer.Download(remotePath, localPath); err != nil {
		fmt.Fprintf(m.stderr, "Download failed: %v\n", err)
	} else {
		fmt.Fprintln(m.stdout, "Download complete")
	}
}

func (m *Monitor) restoreTerminal() {
	if m.oldState != nil {
		term.Restore(int(m.stdin.Fd()), m.oldState)
	}
}

// ensureRestored switches the local terminal back to cooked mode for prompts
// and dialogs. It is called lazily so runs without interaction never
// re-enable line-discipline echo (which would display stray terminal replies
// like [30;13R).
func (m *Monitor) ensureRestored() {
	if !m.restored {
		m.restored = true
		m.restoreTerminal()
	}
}

// enterRawModeIfRestored re-enters raw mode only when ensureRestored ran.
func (m *Monitor) enterRawModeIfRestored() {
	if m.restored {
		m.restored = false
		m.enterRawMode()
	}
}

func (m *Monitor) enterRawMode() {
	state, err := term.MakeRaw(int(m.stdin.Fd()))
	if err == nil {
		m.oldState = state
	}
}

func readLineFromStdin(r io.Reader) string {
	var buf []byte
	for {
		var b [1]byte
		n, err := r.Read(b[:])
		if err != nil || n == 0 {
			break
		}
		if b[0] == '\r' || b[0] == '\n' {
			break
		}
		buf = append(buf, b[0])
	}
	return strings.TrimSpace(string(buf))
}
