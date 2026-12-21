package ui

import sshpass "github.com/chuccp/win-sshpass"

// FileSelector returns the platform-specific interactive file chooser.
func FileSelector() sshpass.FileSelector { return cliFileSelector{} }
