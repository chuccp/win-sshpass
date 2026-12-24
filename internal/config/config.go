package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config represents SSH connection configuration.
type Config struct {
	Host             string
	User             string
	Password         string
	PasswordSet      bool // password was explicitly provided; an empty Password is then a valid credential
	Port             string
	KeyPath          string // private key file path
	KeyPathSet       bool   // KeyPath was explicitly provided (an empty value clears it)
	StrictHostKey    bool   // whether to verify host key
	StrictHostKeySet bool   // StrictHostKey was explicitly provided (false overrides true)
	Timeout          int    // total operation deadline in seconds, 0 = no limit
	ConnectTimeout   int    // TCP connection timeout in seconds
	Retries          int    // total connection attempts (default 1 = single attempt, no retry)
	ProxyURL         string // optional proxy URL (socks5://, socks5h://, socks4://, http://, https://)
	ProxyURLSet      bool   // ProxyURL was explicitly provided (an empty value clears it)
	UseAgent         bool   // use ssh-agent for authentication
	AgentForward     bool   // enable ssh-agent forwarding to remote server
	Background       bool   // run the command detached from the session (--bg)
}

// NewConfig creates a Config with default values.
func NewConfig() *Config {
	return &Config{
		User:           "root",
		Port:           "22",
		ConnectTimeout: 10,
		Retries:        3,
	}
}

// ApplyUserDefault sets the user to "root" if empty.
func (c *Config) ApplyUserDefault() {
	if c.User == "" {
		c.User = "root"
	}
}

// HasPassword reports whether password authentication should be attempted.
// A non-empty Password always counts; an empty one only counts when PasswordSet
// marks it as explicitly provided (servers can legitimately have no password).
func (c *Config) HasPassword() bool {
	return c.Password != "" || c.PasswordSet
}

// Normalize ensures config values are consistent.
func (c *Config) Normalize() {
	if c.Timeout > 0 && c.ConnectTimeout >= c.Timeout {
		c.ConnectTimeout = max(c.Timeout-1, 1)
	}
}

// SetUserHostFromArg parses user@host:path format and sets config fields.
func (c *Config) SetUserHostFromArg(arg string) {
	user, host, _ := parseUserHostPath(arg)
	if user != "" && host != "" {
		c.User = user
		c.Host = host
	}
}

// Validate checks that the config has required fields.
func (c *Config) Validate() error {
	if c.Host == "" {
		return fmt.Errorf("host address not specified")
	}
	if !isValidPort(c.Port) {
		return fmt.Errorf("invalid port number: %s (must be 1-65535)", c.Port)
	}
	if !c.HasPassword() && c.KeyPath == "" && !c.UseAgent {
		return fmt.Errorf("no authentication method provided (password, key, or ssh-agent required)")
	}
	return nil
}

func isValidPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1 && n <= 65535
}

func parseUserHostPath(arg string) (user, host, remotePath string) {
	at := strings.IndexByte(arg, '@')
	if at <= 0 {
		return "", "", ""
	}
	user = arg[:at]
	remainder := arg[at+1:]
	if strings.HasPrefix(remainder, "[") {
		closeBracket := strings.IndexByte(remainder, ']')
		if closeBracket <= 0 {
			return user, "", ""
		}
		host = remainder[:closeBracket+1]
		if closeBracket+1 < len(remainder) && remainder[closeBracket+1] == ':' {
			remotePath = remainder[closeBracket+2:]
		}
		return user, host, remotePath
	}
	if colon := strings.IndexByte(remainder, ':'); colon > 0 {
		return user, remainder[:colon], remainder[colon+1:]
	}
	return user, remainder, ""
}

// MergeFrom merges non-empty/non-sentinel fields from src into dst.
func (dst *Config) MergeFrom(src *Config) {
	if src == nil {
		return
	}
	// PasswordSet lets an explicit empty password override a non-empty one
	// (e.g. "-p ''" beating the password from a config file).
	if src.Password != "" || src.PasswordSet {
		dst.Password = src.Password
		dst.PasswordSet = true
	}
	if src.KeyPathSet || src.KeyPath != "" {
		dst.KeyPath = src.KeyPath
		dst.KeyPathSet = true
	}
	if src.User != "" {
		dst.User = src.User
	}
	if src.Host != "" {
		dst.Host = src.Host
	}
	if src.Port != "" {
		dst.Port = src.Port
	}
	if src.Timeout >= 0 {
		dst.Timeout = src.Timeout
	}
	if src.ConnectTimeout >= 0 {
		dst.ConnectTimeout = src.ConnectTimeout
	}
	if src.Retries >= 0 {
		dst.Retries = src.Retries
	}
	if src.StrictHostKeySet {
		dst.StrictHostKey = src.StrictHostKey
		dst.StrictHostKeySet = true
	} else if src.StrictHostKey {
		dst.StrictHostKey = true
	}
	if src.ProxyURLSet || src.ProxyURL != "" {
		dst.ProxyURL = src.ProxyURL
		dst.ProxyURLSet = true
	}
	if src.UseAgent {
		dst.UseAgent = true
	}
	if src.AgentForward {
		dst.AgentForward = true
	}
	if src.Background {
		dst.Background = true
	}
}

// MergeConfig merges non-empty fields from src into dst, then applies overrides.
func (dst *Config) MergeConfig(src, override *Config) {
	dst.MergeFrom(src)
	dst.MergeFrom(override)
}

// LoadConfigOrPasswordFile treats filename as a config file first, falling back
// to a single-line password file when it is not a config. password is the
// already-known password (e.g. from -p); it takes priority over the file.
// strictHostKey, when true, forces StrictHostKey on the resulting config.
func LoadConfigOrPasswordFile(filename, password string, strictHostKey bool) (*Config, string, error) {
	pass := password

	config, err := LoadConfig(filename)
	if err == nil {
		// CLI -k flag overrides config file, but config file value is preserved if -k not set
		if strictHostKey {
			config.StrictHostKey = true
		}
		if pass != "" {
			config.Password = pass
		} else {
			pass = config.Password
		}
		return config, pass, nil
	}

	// If the file is a config file but has a real error (e.g. missing host),
	// report it instead of silently falling back to password file.
	if err != ErrNotConfigFile {
		return nil, "", err
	}

	// Not a config file — fall back to treating it as a password file.
	if pass != "" {
		if _, statErr := os.Stat(filename); statErr != nil {
			return nil, "", fmt.Errorf("failed to access config/password file: %w", statErr)
		}
		return nil, pass, nil
	}

	pass, err = readPasswordFile(filename)
	if err != nil {
		return nil, "", err
	}
	return nil, pass, nil
}

// ErrNotConfigFile indicates the file does not contain recognized config keys.
var ErrNotConfigFile = fmt.Errorf("not a config file")

// LoadConfig parses a config file (format: key: value).
func LoadConfig(filename string) (*Config, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to open config file: %w", err)
	}
	defer file.Close()

	config := NewConfig()
	hasKeys := false
	lineNumber := 0
	var parseIssues []string

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			parseIssues = append(parseIssues, fmt.Sprintf("line %d: expected 'key: value'", lineNumber))
			continue
		}
		key := strings.ToLower(strings.TrimSpace(parts[0]))
		value := strings.TrimSpace(parts[1])

		switch key {
		case "host":
			config.Host = value
			hasKeys = true
		case "user", "username":
			config.User = value
			hasKeys = true
		case "password":
			config.Password = value
			config.PasswordSet = true
			hasKeys = true
		case "port":
			config.Port = value
			hasKeys = true
		case "key", "keypath":
			config.KeyPath = value
			hasKeys = true
		case "timeout":
			t, err := strconv.Atoi(value)
			if err != nil || t < 0 {
				return nil, fmt.Errorf("invalid timeout on line %d: %q (expected a non-negative integer)", lineNumber, value)
			}
			config.Timeout = t
			hasKeys = true
		case "connect_timeout":
			t, err := strconv.Atoi(value)
			if err != nil || t < 0 {
				return nil, fmt.Errorf("invalid connect_timeout on line %d: %q (expected a non-negative integer)", lineNumber, value)
			}
			config.ConnectTimeout = t
			hasKeys = true
		case "retry", "retries":
			t, err := strconv.Atoi(value)
			if err != nil || t < 0 {
				return nil, fmt.Errorf("invalid %s on line %d: %q (expected a non-negative integer)", key, lineNumber, value)
			}
			config.Retries = t
			hasKeys = true
		case "strict_host_key":
			parsed, err := parseConfigBool(value)
			if err != nil {
				return nil, fmt.Errorf("invalid strict_host_key on line %d: %w", lineNumber, err)
			}
			config.StrictHostKey = parsed
			hasKeys = true
		case "proxy", "proxy_url":
			config.ProxyURL = value
			hasKeys = true
		case "background", "bg":
			parsed, err := parseConfigBool(value)
			if err != nil {
				return nil, fmt.Errorf("invalid %s on line %d: %w", key, lineNumber, err)
			}
			config.Background = parsed
			hasKeys = true
		default:
			parseIssues = append(parseIssues, fmt.Sprintf("line %d: unknown config key %q", lineNumber, key))
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading config file: %w", err)
	}

	if !hasKeys {
		return nil, ErrNotConfigFile
	}
	if len(parseIssues) > 0 {
		return nil, fmt.Errorf("invalid config file: %s", strings.Join(parseIssues, "; "))
	}

	if config.Host == "" {
		return nil, fmt.Errorf("config file missing host")
	}

	return config, nil
}

// parseBoolValue parses a boolean value from a config file
func parseBoolValue(s string) bool {
	value, _ := parseConfigBool(s)
	return value
}

func parseConfigBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "yes", "1", "on":
		return true, nil
	case "false", "no", "0", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q (expected true/false, yes/no, 1/0, or on/off)", s)
	}
}

// readPasswordFile reads password from a single-line password file
func readPasswordFile(filename string) (string, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return "", fmt.Errorf("failed to read password file: %w", err)
	}
	password := strings.TrimRight(string(data), "\r\n")
	if strings.ContainsAny(password, "\r\n") {
		return "", fmt.Errorf("password file must contain a single line")
	}
	return password, nil
}

// GetEnvPassword returns the password from the SSHPASS environment variable.
func GetEnvPassword() string {
	return os.Getenv("SSHPASS")
}

// ExpandHomePath expands a leading "~/" or "~\\" using the current user's home
// directory. Windows shells do not expand tilde for native executables.
func ExpandHomePath(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	return filepath.Join(home, p[2:])
}
