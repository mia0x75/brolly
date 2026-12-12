package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mia0x75/brolly/auth"
	yaml "gopkg.in/yaml.v2"
	yaml3 "gopkg.in/yaml.v3"
)

const authFilePermissions = 0o600

// MaxUsernameBytes bounds administrator usernames.
const MaxUsernameBytes = 64

// Auth configures the single administrator; both credential fields empty disables authentication.
type Auth struct {
	// Administrator username, set with brolly auth --username.
	Username string `yaml:"username"`
	// Argon2id PHC password hash. Never store a plaintext password here.
	PasswordHash string `yaml:"passwordHash"`
	// Trusted management client IPs or CIDRs exempt from the global login-attempt limit, not password verification.
	TrustedIPs []string `yaml:"trustedIPs,omitempty"`
}

// Debug controls optional management debugging endpoints.
type Debug struct {
	// Enable /debug/pprof on the management listener (disabled by default).
	Pprof bool `yaml:"pprof"`
}

// IsEnabled reports whether both administrator credentials are present.
func (a Auth) IsEnabled() bool {
	return a.Username != "" && a.PasswordHash != ""
}

func (a Auth) validate() error {
	for _, entry := range a.TrustedIPs {
		if _, err := parseCIDRorIP(entry); err != nil {
			return fmt.Errorf("auth: trustedIPs entry %q: %w", entry, err)
		}
	}
	if a.Username == "" && a.PasswordHash == "" {
		return nil
	}
	if err := ValidateUsername(a.Username); err != nil {
		return err
	}

	return auth.ValidateHash(a.PasswordHash)
}

// IsTrustedIP reports whether ip is in the configured management client allowlist.
func (a Auth) IsTrustedIP(ip net.IP) bool {
	for _, entry := range a.TrustedIPs {
		trusted, err := parseCIDRorIP(entry)
		if err == nil && trusted.Contains(ip) {
			return true
		}
	}

	return false
}

// ValidateAdminListeners refuses unauthenticated management access outside explicit loopback IPs.
func (cfg *Config) ValidateAdminListeners(logger *slog.Logger) error {
	if err := cfg.Auth.validate(); err != nil {
		return fmt.Errorf("invalid auth configuration: %w", err)
	}
	for _, address := range cfg.Ports.Admin {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("invalid ports.admin listen address %q: %w", address, err)
		}
		ip := net.ParseIP(host)
		isLoopback := ip != nil && ip.IsLoopback()
		if !cfg.Auth.IsEnabled() && !isLoopback {
			return errors.New("ports.admin without authentication requires an explicit loopback IP; run brolly auth first")
		}
		if !cfg.Auth.IsEnabled() {
			logger.Warn("management authentication is disabled on loopback; run brolly auth to protect local access")
		}
	}

	return nil
}

// ValidateUsername rejects empty, oversized, or ambiguous administrator names.
func ValidateUsername(username string) error {
	if !utf8.ValidString(username) {
		return errors.New("username must be valid UTF-8")
	}
	if username == "" || len(username) > MaxUsernameBytes || strings.TrimSpace(username) != username {
		return errors.New("username must contain between 1 and 64 bytes without surrounding whitespace")
	}
	if strings.ContainsFunc(username, unicode.IsControl) {
		return errors.New("username must not contain control characters")
	}

	return nil
}

// ReadAuth reloads only credentials, without changing the running DNS configuration.
// Reading at the authentication boundary makes an atomic CLI password reset take effect immediately.
func (cfg *Config) ReadAuth() (Auth, error) {
	if cfg.sourcePath == "" {
		return cfg.Auth, cfg.Auth.validate()
	}

	info, err := os.Stat(cfg.sourcePath)
	if err != nil {
		return Auth{}, fmt.Errorf("can't read authentication configuration: %w", err)
	}

	data, _, _, err := readConfigSource(slog.New(slog.DiscardHandler), cfg.sourcePath, info)
	if err != nil {
		return Auth{}, err
	}

	return decodeAuth(data)
}

func decodeAuth(data []byte) (Auth, error) {
	var document struct {
		Auth  Auth           `yaml:"auth"`
		Other map[string]any `yaml:",inline"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.SetStrict(true)
	if err := decoder.Decode(&document); err != nil && !errors.Is(err, io.EOF) {
		return Auth{}, fmt.Errorf("can't decode authentication configuration: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return Auth{}, errors.New("authentication configuration must contain a single YAML document")
	}

	return document.Auth, document.Auth.validate()
}

// SetAuth atomically updates credentials, preserving the other YAML values, comments and quoting.
// In directory mode it verifies the effective merged credentials before writing the last YAML file.
func SetAuth(path string, credentials Auth) error {
	if !credentials.IsEnabled() {
		return errors.New("both username and password hash are required")
	}
	if err := credentials.validate(); err != nil {
		return err
	}

	target, err := authWriteTarget(path)
	if err != nil {
		return err
	}

	// shortcut: a crashed CLI can leave this lock; remove it only after confirming no auth command runs.
	lock, err := os.OpenFile(target+".auth.lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, authFilePermissions)
	if err != nil {
		return fmt.Errorf("can't lock authentication configuration (another auth command may be running): %w", err)
	}
	defer func() {
		_ = lock.Close()
		_ = os.Remove(lock.Name())
	}()

	data, err := readAuthFile(target)
	if err != nil {
		return err
	}
	output, err := encodeAuthFile(data, credentials)
	if err != nil {
		return err
	}

	candidate, err := authCandidateData(path, target, output)
	if err != nil {
		return fmt.Errorf("can't verify updated authentication configuration: %w", err)
	}
	effective, err := decodeAuth(candidate)
	if err != nil {
		return fmt.Errorf("can't verify updated authentication configuration: %w", err)
	}
	if effective.Username != credentials.Username || effective.PasswordHash != credentials.PasswordHash {
		return errors.New("YAML merges override the effective credentials; move merge keys before auth and retry")
	}

	return writeAuthFile(target, output)
}

func readAuthFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	return data, nil
}

func encodeAuthFile(data []byte, credentials Auth) ([]byte, error) {
	documents, err := decodeYAMLDocuments(data)
	if err != nil {
		return nil, fmt.Errorf("can't parse configuration: %w", err)
	}
	if len(documents) > 1 {
		return nil, errors.New("auth cannot rewrite a multi-document file; move credentials to a single YAML document")
	}

	root := &yaml3.Node{Kind: yaml3.MappingNode, Tag: "!!map"}
	if len(documents) == 1 {
		root = documents[0]
	}

	var newAuth yaml3.Node
	if err := newAuth.Encode(struct {
		Auth Auth `yaml:"auth"`
	}{Auth: credentials}); err != nil {
		return nil, err
	}
	mergeMappingNodes(root, &newAuth)
	appendAuthOverrides(root, &newAuth)

	var output bytes.Buffer
	encoder := yaml3.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(root); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}

	return output.Bytes(), nil
}

func authCandidateData(path, target string, data []byte) ([]byte, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return data, nil
	}
	if err != nil {
		return nil, err
	}
	files, err := readFromDir(path)
	if err != nil {
		return nil, err
	}
	for i := range files {
		resolved, err := filepath.EvalSymlinks(files[i].path)
		if err != nil {
			return nil, err
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return nil, err
		}
		if resolved == target {
			files[i].data = data
		}
	}
	if len(files) == 0 {
		files = append(files, configFile{path: target, data: data})
	}

	return mergeConfigFiles(files)
}

// yaml.v2 applies later merge keys to structs, so credential overrides must follow them.
func appendAuthOverrides(mapping, overrides *yaml3.Node) {
	for i := 0; i+1 < len(overrides.Content); i += 2 {
		index := mappingValueIndex(mapping, overrides.Content[i])
		key, value := mapping.Content[index-1], mapping.Content[index]
		if value.Kind == yaml3.MappingNode && overrides.Content[i+1].Kind == yaml3.MappingNode {
			appendAuthOverrides(value, overrides.Content[i+1])
		}
		mapping.Content = append(mapping.Content[:index-1], mapping.Content[index+1:]...)
		mapping.Content = append(mapping.Content, key, value)
	}
}

func authWriteTarget(path string) (string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return filepath.Abs(path)
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		files, err := readFromDir(path)
		if err != nil {
			return "", err
		}
		if len(files) == 0 {
			return filepath.Abs(filepath.Join(path, "auth.yml"))
		}

		path = files[len(files)-1].path
	} else if !info.Mode().IsRegular() {
		return "", errors.New("authentication configuration must be a regular YAML file or directory")
	}

	// Keep a config-file symlink intact; replace its target instead.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}

	return filepath.Abs(resolved)
}

func writeAuthFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".brolly-auth-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()

	if err := file.Chmod(authFilePermissions); err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("can't replace authentication configuration: %w", err)
	}
	if runtime.GOOS == "windows" {
		return nil // Windows does not support fsync on directories.
	}

	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()

	return dir.Sync()
}
