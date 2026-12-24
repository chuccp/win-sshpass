package ui

import (
	"bytes"
	"testing"
)

func TestProgressStartsNewBarForSameBasenameAfterCompletion(t *testing.T) {
	p := newCLIProgress(&bytes.Buffer{})
	p.progress("Uploading file.txt", 0, 10)
	first := p.bar
	if first == nil {
		t.Fatal("first progress bar was not created")
	}
	p.progress("Uploading file.txt", 10, 10)
	p.progress("Uploading file.txt", 0, 10)
	if p.bar == first {
		t.Fatal("a second same-name transfer reused the completed progress bar")
	}
}
