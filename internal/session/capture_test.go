package session

import "testing"

func TestCappedBufferRetainsPrefixButReportsFullWrite(t *testing.T) {
	b := &cappedBuffer{limit: 5}
	n, err := b.Write([]byte("abcdefgh"))
	if err != nil || n != 8 {
		t.Fatalf("Write = %d, %v; want 8, nil", n, err)
	}
	if b.String() != "abcde" || !b.truncated() {
		t.Fatalf("capped buffer = %q truncated=%v", b.String(), b.truncated())
	}
	if _, err := b.Write([]byte("ij")); err != nil {
		t.Fatal(err)
	}
	if b.String() != "abcde" {
		t.Fatalf("buffer grew past limit: %q", b.String())
	}
	unlimited := &cappedBuffer{}
	_, _ = unlimited.Write([]byte("all"))
	if unlimited.String() != "all" || unlimited.truncated() {
		t.Fatalf("unlimited buffer = %q truncated=%v", unlimited.String(), unlimited.truncated())
	}
}
