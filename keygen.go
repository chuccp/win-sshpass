package sshpass

import (
	"github.com/chuccp/win-sshpass/internal/keygen"
)

// KeyAlgorithm represents an SSH key algorithm.
type KeyAlgorithm = keygen.KeyAlgorithm

const (
	// KeyEd25519 selects Ed25519.
	KeyEd25519 = keygen.KeyEd25519
	// KeyRSA selects RSA.
	KeyRSA = keygen.KeyRSA
	// DefaultRSABits is the default RSA size.
	DefaultRSABits = keygen.DefaultRSABits
	// MinRSABits is the minimum RSA size.
	MinRSABits = keygen.MinRSABits
)

// KeyPair contains a generated private key and its OpenSSH public key.
type KeyPair = keygen.KeyPair

// ParseKeyAlgorithm parses a key algorithm name.
func ParseKeyAlgorithm(s string) (KeyAlgorithm, error) { return keygen.ParseKeyAlgorithm(s) }

// GenerateKeyPair generates a key pair for the selected algorithm.
func GenerateKeyPair(algo KeyAlgorithm, comment string) (*KeyPair, error) {
	return keygen.GenerateKeyPair(algo, comment)
}

// GenerateRSAKeyPair generates an RSA key pair.
func GenerateRSAKeyPair(bits int, comment string) (*KeyPair, error) {
	return keygen.GenerateRSAKeyPair(bits, comment)
}

// SaveKeyPair saves a generated private key.
func SaveKeyPair(pair *KeyPair, privateKeyPath string) error {
	return keygen.SaveKeyPair(pair, privateKeyPath)
}

// DefaultKeyPath returns the conventional key path for an algorithm.
func DefaultKeyPath(algo KeyAlgorithm) string { return keygen.DefaultKeyPath(algo) }

// DeployPublicKey installs a public key on a remote host.
func DeployPublicKey(client *Client, publicKey []byte) error {
	if client == nil {
		return keygen.DeployPublicKey(nil, publicKey)
	}
	return keygen.DeployPublicKey(client, publicKey)
}
