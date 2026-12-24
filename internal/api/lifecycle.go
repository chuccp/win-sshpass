package api

import (
	"log/slog"
	"os"
	"os/signal"
	"time"
)

func setupOperationTimeout(logger *slog.Logger, closeFn func(), timeout int) (reset func(), stop func()) {
	return setupOperationTimeoutDuration(logger, closeFn, time.Duration(timeout)*time.Second)
}

func setupOperationTimeoutDuration(logger *slog.Logger, closeFn func(), duration time.Duration) (reset func(), stop func()) {
	if duration > 0 {
		timer := time.AfterFunc(duration, func() {
			logger.Warn("operation timed out", "timeout", duration)
			closeFn()
		})
		reset = func() { timer.Reset(duration) }
		stop = func() { timer.Stop() }
	} else {
		stop = func() {}
	}
	return reset, stop
}

func onInterrupt(cleanup func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			cleanup()
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
