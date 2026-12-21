package sshpass

import "github.com/chuccp/win-sshpass/internal/checksum"

// HashFile computes a local file digest using md5, sha1, sha256, or sha512.
func HashFile(localPath, algo string) (string, error) {
	return checksum.HashFile(localPath, algo)
}

// VerifyFile checks a local file digest.
func VerifyFile(localPath, algo, expected string) (bool, error) {
	return checksum.VerifyFile(localPath, algo, expected)
}
