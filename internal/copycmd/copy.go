package copycmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/chuccp/win-sshpass/internal/arguments"
)

// FileTransfer is the subset of SFTP operations required by scp/rsync syntax.
type FileTransfer interface {
	Upload(localPath, remotePath string) error
	Download(remotePath, localPath string) error
	Close() error
}

// OpenTransfer opens one transfer context for an operation.
type OpenTransfer func() (FileTransfer, error)

// RunSCP executes the scp-compatible transfer syntax.
func RunSCP(open OpenTransfer, args []string) error {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return fmt.Errorf("unsupported scp option %q", arg)
		}
	}

	conn, err := open()
	if err != nil {
		return err
	}
	defer conn.Close()

	// parse scp arguments to determine source and target
	var remotePath string
	var remoteIdx int
	var remoteCount int
	var nonFlagArgs []string

	// collect non-flag arguments
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			nonFlagArgs = append(nonFlagArgs, arg)
		}
	}

	// parse source and target
	var localFiles []string
	for i, arg := range nonFlagArgs {
		if _, _, parsedPath, ok := arguments.ParseRemotePathArg(arg); ok {
			// remote path [user@]host:path (supports IPv6 and an optional user)
			remotePath = parsedPath
			remoteIdx = i
			remoteCount++
		} else if arg != "scp" {
			// local file
			localFiles = append(localFiles, arg)
		}
	}

	if remoteCount > 1 {
		return fmt.Errorf("scp does not support multiple remote paths")
	}

	if len(localFiles) == 0 || remotePath == "" {
		return fmt.Errorf("failed to parse scp arguments: %v", args)
	}

	// determine upload or download: remote path in last argument means upload
	isUpload := (remoteIdx == len(nonFlagArgs)-1)

	// clean remote path (handle Git Bash // prefix and path conversion)
	remotePath, err = cleanRemotePath(remotePath)
	if err != nil {
		return err
	}

	if isUpload && len(localFiles) > 1 && !destinationIsDirectory(conn, remotePath) {
		return fmt.Errorf("scp destination %q must be an existing directory when copying multiple files", remotePath)
	}

	if isUpload {
		multi := len(localFiles) > 1
		for _, lf := range localFiles {
			if err := uploadEntry(conn, lf, remotePath, multi, false); err != nil {
				return err
			}
		}
		return nil
	}

	for _, lf := range localFiles {
		if err := downloadEntry(conn, remotePath, lf, false); err != nil {
			return err
		}
	}
	return nil
}

// RunRsync executes the rsync-compatible transfer syntax.
func RunRsync(open OpenTransfer, args []string) error {
	_, parsedArgs, err := arguments.ParseRsyncArgsStrict(args)
	if err != nil {
		return err
	}
	args = parsedArgs

	// simple implementation: parse source and target
	var remoteArg string
	var remoteCount int
	var localArgs []string
	var isUpload bool

	for _, arg := range args {
		if _, _, _, ok := arguments.ParseRemotePathArg(arg); ok {
			remoteArg = arg
			remoteCount++
		} else if !strings.HasPrefix(arg, "-") {
			localArgs = append(localArgs, arg)
		}
	}

	if remoteCount > 1 {
		return fmt.Errorf("rsync does not support multiple remote paths")
	}

	if remoteArg == "" || len(localArgs) == 0 {
		return fmt.Errorf("failed to parse rsync arguments")
	}

	// determine direction: if remote is first non-flag arg, it's download
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if _, _, _, ok := arguments.ParseRemotePathArg(arg); ok {
			isUpload = false
		} else {
			isUpload = true
		}
		break
	}

	conn, err := open()
	if err != nil {
		return err
	}
	defer conn.Close()

	if isUpload {
		// local to remote (upload)
		_, _, remotePath, _ := arguments.ParseRemotePathArg(remoteArg)
		rPath, err := cleanRemotePath(remotePath)
		if err != nil {
			return err
		}
		if len(localArgs) > 1 && !destinationIsDirectory(conn, rPath) {
			return fmt.Errorf("rsync destination %q must be an existing directory when copying multiple files", rPath)
		}
		for _, lf := range localArgs {
			multi := len(localArgs) > 1
			if err := uploadEntry(conn, lf, rPath, multi, hasTrailingSeparator(lf)); err != nil {
				return err
			}
		}
		return nil
	}
	// remote to local (download)
	_, _, remotePath, _ := arguments.ParseRemotePathArg(remoteArg)
	rPath, err := cleanRemotePath(remotePath)
	if err != nil {
		return err
	}
	for _, lf := range localArgs {
		if err := downloadEntry(conn, rPath, lf, hasTrailingSeparator(remoteArg)); err != nil {
			return err
		}
	}
	return nil
}

func cleanRemotePath(p string) (string, error) {
	if strings.HasPrefix(p, "//") {
		return p[1:], nil
	}
	if len(p) >= 3 && p[1] == ':' && (p[2] == '/' || p[2] == '\\') &&
		((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) {
		return "", fmt.Errorf("remote path %q looks like a Windows local path (Git Bash path conversion); use '//' prefix to avoid conversion, e.g. //tmp/file instead of /tmp/file", p)
	}
	return p, nil
}

type remoteDirectoryStatter interface {
	StatInfo(remotePath string) (os.FileInfo, error)
}

type directoryContentsTransfer interface {
	UploadDirectoryContents(localDir, remoteDir string) error
	DownloadDirectoryContents(remoteDir, localDir string) error
}

func hasTrailingSeparator(p string) bool {
	return strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`)
}

// uploadEntry gives a directory source standard scp/rsync destination
// semantics. When the destination does not exist and isn't written with a
// trailing separator, the source directory itself becomes that destination;
// when it is an existing directory, the source basename is appended.
func uploadEntry(conn FileTransfer, localPath, remotePath string, multi, contents bool) error {
	info, err := os.Stat(localPath)
	if err != nil || !info.IsDir() {
		return conn.Upload(localPath, remotePath)
	}
	if contents {
		if transfer, ok := conn.(directoryContentsTransfer); ok {
			return transfer.UploadDirectoryContents(localPath, remotePath)
		}
		return conn.Upload(localPath, remotePath)
	}
	if multi {
		return conn.Upload(localPath, remotePath)
	}
	if strings.HasSuffix(remotePath, "/") {
		return conn.Upload(localPath, remotePath)
	}
	statter, ok := conn.(remoteDirectoryStatter)
	if !ok {
		return conn.Upload(localPath, remotePath)
	}
	remoteInfo, err := statter.StatInfo(remotePath)
	if err == nil && remoteInfo != nil {
		if remoteInfo.IsDir() {
			return conn.Upload(localPath, remotePath)
		}
		return fmt.Errorf("destination %q exists and is not a directory", remotePath)
	}
	if transfer, ok := conn.(directoryContentsTransfer); ok {
		return transfer.UploadDirectoryContents(localPath, remotePath)
	}
	return conn.Upload(localPath, remotePath)
}

// downloadEntry applies the same rule to a remote directory source. Rsync
// trailing-slash sources always copy their contents; other directory sources
// append the remote basename only when the local destination already exists.
func downloadEntry(conn FileTransfer, remotePath, localPath string, contents bool) error {
	statter, ok := conn.(remoteDirectoryStatter)
	if !ok {
		return conn.Download(remotePath, localPath)
	}
	remoteInfo, err := statter.StatInfo(remotePath)
	if err != nil || remoteInfo == nil || !remoteInfo.IsDir() {
		return conn.Download(remotePath, localPath)
	}
	if contents {
		if transfer, ok := conn.(directoryContentsTransfer); ok {
			return transfer.DownloadDirectoryContents(remotePath, localPath)
		}
		return conn.Download(remotePath, localPath)
	}
	if info, err := os.Stat(localPath); err == nil && info.IsDir() {
		return conn.Download(remotePath, localPath)
	}
	if hasTrailingSeparator(localPath) {
		return conn.Download(remotePath, localPath)
	}
	if transfer, ok := conn.(directoryContentsTransfer); ok {
		return transfer.DownloadDirectoryContents(remotePath, localPath)
	}
	return conn.Download(remotePath, localPath)
}

// destinationIsDirectory requires a real directory for multi-source uploads.
// A trailing slash is also accepted: the transfer layer treats it as a
// directory target and creates it if needed.
func destinationIsDirectory(conn FileTransfer, remotePath string) bool {
	if strings.HasSuffix(remotePath, "/") {
		return true
	}
	statter, ok := conn.(remoteDirectoryStatter)
	if !ok {
		return false
	}
	info, err := statter.StatInfo(remotePath)
	return err == nil && info.IsDir()
}
