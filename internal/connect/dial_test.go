package connect

import (
	"errors"
	"testing"
)

func TestIsAuthError(t *testing.T) {
	authErrors := []string{
		"ssh: unable to authenticate, attempted methods [none password]",
		"ssh: no supported methods remain",
		"ssh: handshake failed: ssh: unexpected message type 51 (expected 60)",
		"ssh: disconnect, reason 2: too many authentication failures",
		"authentication failed",
	}
	for _, message := range authErrors {
		if !isAuthError(errors.New(message)) {
			t.Errorf("isAuthError(%q) = false, want true", message)
		}
	}
	for _, message := range []string{"connection timed out", "connection refused", "network is unreachable"} {
		if isAuthError(errors.New(message)) {
			t.Errorf("isAuthError(%q) = true, want false", message)
		}
	}
	if isAuthError(nil) {
		t.Error("isAuthError(nil) = true, want false")
	}
}
