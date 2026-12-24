package transfer

import (
	"fmt"
	"os"
	"path"

	"github.com/pkg/sftp"
)

// ReplaceFilePreservingMetadata atomically replaces targetPath with tempPath.
// If the destination already exists, its permission bits and (when reported by
// the server) ownership are copied to the staged file first, and a symlink is
// resolved so the link itself is preserved rather than replaced.
func ReplaceFilePreservingMetadata(client *sftp.Client, tempPath, targetPath string) error {
	target, err := resolveReplaceTarget(client, targetPath)
	if err != nil {
		return err
	}
	if oldInfo, statErr := client.Stat(target); statErr == nil {
		if mode := oldInfo.Mode().Perm(); mode != 0 {
			if err := client.Chmod(tempPath, mode); err != nil {
				return fmt.Errorf("cannot preserve destination permissions: %w", err)
			}
		}
		if oldStat, ok := oldInfo.Sys().(*sftp.FileStat); ok && (oldStat.UID != 0 || oldStat.GID != 0) {
			newInfo, err := client.Stat(tempPath)
			if err != nil {
				return fmt.Errorf("cannot inspect staged file metadata: %w", err)
			}
			if newStat, ok := newInfo.Sys().(*sftp.FileStat); ok &&
				(newStat.UID != oldStat.UID || newStat.GID != oldStat.GID) {
				if err := client.Chown(tempPath, int(oldStat.UID), int(oldStat.GID)); err != nil {
					return fmt.Errorf("cannot preserve destination ownership: %w", err)
				}
			}
		}
	}
	if err := client.PosixRename(tempPath, target); err == nil {
		return nil
	}
	if err := client.Rename(tempPath, target); err != nil {
		return fmt.Errorf("cannot replace %s: %w", targetPath, err)
	}
	return nil
}

func resolveReplaceTarget(client *sftp.Client, targetPath string) (string, error) {
	current := targetPath
	for i := 0; i < 40; i++ {
		info, err := client.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return current, nil
		}
		link, err := client.ReadLink(current)
		if err != nil {
			return "", fmt.Errorf("cannot resolve destination symlink %s: %w", current, err)
		}
		if !path.IsAbs(link) {
			link = path.Join(path.Dir(current), link)
		}
		current = path.Clean(link)
	}
	return "", fmt.Errorf("cannot resolve destination symlink %s: too many links", targetPath)
}
