package config

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// GeneratedKeys reports the keys this Load created, so the caller can
// print them exactly once at startup. It is nil when nothing was
// generated: either the config already had both keys, or the keys were
// read back from the keys file written by an earlier first run. A field
// is empty when only the other key was missing and generated.
type GeneratedKeys struct {
	Path      string
	AdminKey  string
	RouterKey string
}

// storedKeys is the on-disk form of <config>.keys.json (mode 0600). It
// holds only the keys the YAML config did not provide; a key set in the
// config is never copied here.
type storedKeys struct {
	AdminKey  string `json:"admin_key,omitempty"`
	RouterKey string `json:"router_key,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

// KeysPath returns the generated-keys file path for a config path.
func KeysPath(configPath string) string { return configPath + ".keys.json" }

// loadMode decides what Load may do about missing auth keys.
type loadMode int

const (
	// modeGenerate is normal serving (startup and hot reload): missing
	// keys are read from the keys file, or generated and stored there
	// on first run.
	modeGenerate loadMode = iota
	// modeCandidate validates a dashboard overlay candidate: stored keys
	// are read so validation matches the live config, but nothing is
	// generated or written — a candidate check must not invent secrets.
	modeCandidate
	// modeCheck is `-check`: like candidate, plus a config that would
	// generate keys on first serve still validates, without writing
	// anything or printing a secret.
	modeCheck
)

// applyKeys fills in whichever of admin/router key the config (plus
// overlay) did not provide, according to mode. A config that already
// has both is untouched: the keys file is not read, created, or fixed.
func (c *Config) applyKeys(mode loadMode) error {
	needAdmin := c.Auth.AdminKey == ""
	// allow_no_auth is an explicit opt-in to an open API; generating a
	// router key would silently lock it, so only the admin key (which
	// guards the dashboard) is still generated.
	needRouter := len(c.Auth.RouterKeys) == 0 && !c.Auth.AllowNoAuth
	if !needAdmin && !needRouter {
		return nil
	}
	path := KeysPath(c.Path)

	if mode == modeGenerate {
		release, err := acquireKeysLock(path)
		if err != nil {
			return err
		}
		defer release()
	}
	stored, err := readStoredKeys(path, mode == modeGenerate)
	if err != nil {
		return err
	}

	if mode != modeGenerate {
		if needAdmin && stored.AdminKey == "" {
			if mode == modeCheck {
				stored.AdminKey = "check-only-admin-key-not-a-real-secret"
			} else {
				return fmt.Errorf("auth.admin_key is not set and %s holds no admin_key; restart or reload the router to generate one", path)
			}
		}
		if needRouter && stored.RouterKey == "" {
			if mode == modeCheck {
				stored.RouterKey = "check-only-router-key-not-a-real-secret"
			} else {
				return fmt.Errorf("auth.router_keys is empty and %s holds no router_key; restart or reload the router to generate one", path)
			}
		}
		c.useStoredKeys(stored, needAdmin, needRouter)
		return nil
	}

	generated := &GeneratedKeys{Path: path}
	existing := map[string]bool{}
	for _, k := range c.Auth.RouterKeys {
		existing[k] = true
	}
	if c.Auth.AdminKey != "" {
		existing[c.Auth.AdminKey] = true
	}
	if stored.AdminKey != "" {
		existing[stored.AdminKey] = true
	}
	if stored.RouterKey != "" {
		existing[stored.RouterKey] = true
	}
	if needAdmin && stored.AdminKey == "" {
		key, err := generateKey("sr-admin-", existing)
		if err != nil {
			return err
		}
		stored.AdminKey = key
		generated.AdminKey = key
		existing[key] = true
	}
	if needRouter && stored.RouterKey == "" {
		key, err := generateKey("sr-", existing)
		if err != nil {
			return err
		}
		stored.RouterKey = key
		generated.RouterKey = key
		existing[key] = true
	}
	if generated.AdminKey != "" || generated.RouterKey != "" {
		if stored.CreatedAt == "" {
			stored.CreatedAt = time.Now().UTC().Format(time.RFC3339)
		}
		if err := writeStoredKeys(path, stored); err != nil {
			return err
		}
		c.GeneratedKeys = generated
	}
	c.useStoredKeys(stored, needAdmin, needRouter)
	return nil
}

func (c *Config) useStoredKeys(stored storedKeys, needAdmin, needRouter bool) {
	if needAdmin {
		c.Auth.AdminKey = stored.AdminKey
	}
	if needRouter {
		c.Auth.RouterKeys = append(c.Auth.RouterKeys, stored.RouterKey)
		c.Auth.KeyMeta = append(c.Auth.KeyMeta, RouterKeyMeta{
			ID: "generated", Label: "Generated on first run", Source: "generated",
			Key: stored.RouterKey, CreatedAt: stored.CreatedAt,
		})
	}
}

// generateKey returns prefix + 256 bits from crypto/rand, base64url
// encoded, guaranteed different from every key already in use.
func generateKey(prefix string, existing map[string]bool) (string, error) {
	for {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return "", fmt.Errorf("generate key: %w", err)
		}
		key := prefix + base64.RawURLEncoding.EncodeToString(raw)
		if !existing[key] {
			return key, nil
		}
	}
}

// readStoredKeys reads the keys file. A missing file is empty stored
// keys. A corrupt file is a hard error naming the path — it is never
// silently replaced, because the keys inside may be the only copy the
// operator saved. With fixPerm, a loose permission is tightened to
// 0600 before reading.
func readStoredKeys(path string, fixPerm bool) (storedKeys, error) {
	var stored storedKeys
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return stored, nil
	}
	if err != nil {
		return stored, fmt.Errorf("stat keys file %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return stored, fmt.Errorf("keys file %s is a symlink; refusing to follow it — replace it with a regular file (mode 0600) or delete it to generate fresh keys", path)
	}
	if !info.Mode().IsRegular() {
		return stored, fmt.Errorf("keys file %s is not a regular file", path)
	}
	if fixPerm && info.Mode().Perm() != 0o600 {
		if err := os.Chmod(path, 0o600); err != nil {
			return stored, fmt.Errorf("fix keys file %s permission to 0600: %w", path, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return stored, fmt.Errorf("read keys file %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return stored, fmt.Errorf("keys file %s is empty (corrupt); fix it or delete it to generate fresh keys", path)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&stored); err != nil {
		return stored, fmt.Errorf("parse keys file %s: %w; fix it or delete it to generate fresh keys (it was not overwritten)", path, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return stored, fmt.Errorf("parse keys file %s: trailing data after the JSON object; fix it or delete it to generate fresh keys (it was not overwritten)", path)
	}
	stored.AdminKey = strings.TrimSpace(stored.AdminKey)
	stored.RouterKey = strings.TrimSpace(stored.RouterKey)
	for field, key := range map[string]string{"admin_key": stored.AdminKey, "router_key": stored.RouterKey} {
		if strings.ContainsAny(key, " \t\r\n") {
			return stored, fmt.Errorf("keys file %s: %s contains whitespace and cannot be a key; fix it or delete the file to generate fresh keys", path, field)
		}
	}
	return stored, nil
}

// writeStoredKeys writes the keys file atomically (tmp file + rename)
// with mode 0600, like the overlay.
func writeStoredKeys(path string, stored storedKeys) error {
	data, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".keys-*.tmp")
	if err != nil {
		return fmt.Errorf("write keys file %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("write keys file %s: %w", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write keys file %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write keys file %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write keys file %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("write keys file %s: %w", path, err)
	}
	return nil
}

// acquireKeysLock serializes first-run generation across processes with
// an atomic mkdir, so two routers started together cannot each generate
// a different key and have the printed one lose. The lock directory is
// removed on release; a leftover from a crash errors clearly instead
// of being silently broken.
func acquireKeysLock(keysPath string) (func(), error) {
	lockDir := keysPath + ".lock"
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := os.Mkdir(lockDir, 0o700)
		if err == nil {
			return func() { _ = os.Remove(lockDir) }, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("lock keys file %s: %w", keysPath, err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("keys file %s is locked by another router process (%s exists); if no router is starting, remove that directory and retry", keysPath, lockDir)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
