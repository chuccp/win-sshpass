//go:build !windows

package transfer

import "os"

func isLocalReparse(info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink != 0
}
