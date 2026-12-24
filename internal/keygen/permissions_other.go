//go:build !windows

package keygen

func restrictPrivateKeyPermissions(string) error { return nil }
