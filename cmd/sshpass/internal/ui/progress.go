package ui

import (
	"fmt"
	"io"
	"sync"

	sshpass "github.com/chuccp/win-sshpass"
	"github.com/schollz/progressbar/v3"
)

// cliProgress wraps a schollz/progressbar instance and adapts it to the SDK's
// ProgressFunc callback. Each transfer creates its own bar; the callback
// updates the bar with the cumulative byte count.
type cliProgress struct {
	mu        sync.Mutex
	out       io.Writer
	bar       *progressbar.ProgressBar
	desc      string
	lastSent  int64
	lastTotal int64
}

func newCLIProgress(out io.Writer) *cliProgress {
	return &cliProgress{out: out}
}

// Progress returns the command-line progress reporter for out.
func Progress(out io.Writer) sshpass.ProgressFunc {
	return newCLIProgress(out).progress
}

func (p *cliProgress) progress(description string, sent, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// A new transfer starts: close the previous bar (if any) and create a new
	// one for this file.
	if p.bar == nil || p.desc != description || total != p.lastTotal || sent < p.lastSent || (sent == 0 && p.lastSent > 0) {
		if p.bar != nil {
			_ = p.bar.Close()
		}
		p.desc = description
		p.bar = progressbar.NewOptions64(
			total,
			progressbar.OptionSetDescription(description),
			progressbar.OptionSetWriter(p.out),
			progressbar.OptionShowBytes(true),
			progressbar.OptionSetWidth(40),
			progressbar.OptionThrottle(65),
			progressbar.OptionShowCount(),
			progressbar.OptionOnCompletion(func() { fmt.Fprint(p.out, "\n") }),
			progressbar.OptionFullWidth(),
			progressbar.OptionUseANSICodes(true),
		)
		// Fall through to Set64 below — for resume transfers the initial
		// sent > 0 and the bar must reflect the already-transferred bytes
		// instead of starting from 0.
	}
	p.lastSent = sent
	p.lastTotal = total

	// Update the bar to the cumulative byte count. This covers both the
	// initial position (including resume offset) and subsequent updates.
	p.bar.Set64(sent)
}
