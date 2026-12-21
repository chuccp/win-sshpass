// Package operation defines the small set of caller-supplied contracts shared
// by SDK operations. Rendering and interactive choices belong to callers.
package operation

// ProgressFunc reports transfer progress as plain byte counts.
type ProgressFunc func(description string, sent, total int64)

// FileSelector chooses local files for the rz/sz shell fallback.
type FileSelector interface {
	OpenFile() (string, error)
	SaveFile(defaultName string) (string, error)
}
