package sshpass_test

import (
	"testing"

	sshpass "github.com/chuccp/win-sshpass"
)

func TestREADMEConfigConstruction(t *testing.T) {
	cfg := sshpass.NewConfig()
	cfg.Host = "example.com"
	cfg.User = "root"
	cfg.Password = "secret"

	if cfg.Host != "example.com" || cfg.User != "root" || cfg.Password != "secret" {
		t.Fatal("direct Config field assignment is not preserved")
	}
	if !cfg.HasPassword() {
		t.Fatal("a non-empty password must work without PasswordSet")
	}

	// This assignment verifies the public constructor still accepts the same
	// Config and Option types. It does not open a connection.
	var _ func(*sshpass.Config, ...sshpass.Option) (*sshpass.Client, error) = sshpass.NewClient
	var _ interface {
		Exec(string) error
		ExecCapture(string) (string, string, int, error)
		Shell() error
		SFTP() (*sshpass.SFTPClient, error)
		SFTPWithProgress(sshpass.ProgressFunc) (*sshpass.SFTPClient, error)
		LocalForward(string, string) (*sshpass.Forwarder, error)
		RemoteForward(string, string) (*sshpass.Forwarder, error)
		Close() error
		TimedOut() bool
	} = (*sshpass.Client)(nil)
	var _ interface {
		HasPassword() bool
		Normalize()
		Validate() error
		MergeFrom(*sshpass.Config)
	} = (*sshpass.Config)(nil)
}

func TestDeployPublicKeyTypedNilClientReturnsError(t *testing.T) {
	var client *sshpass.Client
	if err := sshpass.DeployPublicKey(client, []byte("ssh-ed25519 AAAA test")); err == nil {
		t.Fatal("DeployPublicKey accepted a typed-nil client")
	}
}
