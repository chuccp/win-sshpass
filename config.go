package sshpass

import "github.com/chuccp/win-sshpass/internal/config"

// Config represents SSH connection configuration.
type Config = config.Config

// ErrNotConfigFile reports that a file is a plain password file rather than a
// configuration file.
var ErrNotConfigFile = config.ErrNotConfigFile

// NewConfig creates a Config with default values.
func NewConfig() *Config { return config.NewConfig() }

// LoadConfigOrPasswordFile loads either a config file or a one-line password
// file.
func LoadConfigOrPasswordFile(filename, password string, strictHostKey bool) (*Config, string, error) {
	return config.LoadConfigOrPasswordFile(filename, password, strictHostKey)
}

// LoadConfig loads a configuration file.
func LoadConfig(filename string) (*Config, error) { return config.LoadConfig(filename) }

// GetEnvPassword returns the SSHPASS environment value.
func GetEnvPassword() string { return config.GetEnvPassword() }

// ExpandHomePath expands a leading "~/" or "~\\" using the current user's home.
func ExpandHomePath(path string) string { return config.ExpandHomePath(path) }
