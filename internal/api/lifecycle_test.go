package api

import (
	"bytes"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOperationTimeoutFiresAndResets(t *testing.T) {
	var fired atomic.Bool
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	reset, stop := setupOperationTimeout(logger, func() { fired.Store(true) }, 1)
	defer stop()
	reset()
	if fired.Load() {
		t.Fatal("timeout fired before it was due")
	}

	deadline := time.Now().Add(3 * time.Second)
	for !fired.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !fired.Load() {
		t.Fatal("timeout did not fire")
	}
	if !strings.Contains(logs.String(), "operation timed out") {
		t.Fatalf("timeout log missing: %q", logs.String())
	}
}

func TestZeroOperationTimeoutDoesNotStartTimer(t *testing.T) {
	reset, stop := setupOperationTimeout(
		slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		func() { t.Error("unexpected timeout") },
		0,
	)
	defer stop()
	if reset != nil {
		t.Fatal("reset should be nil without a timer")
	}
}
