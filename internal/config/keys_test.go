package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimalNoAuthConfig = `
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`

func TestFirstRunGeneratesKeysAndRestartReusesThem(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load minimal config: %v", err)
	}
	if cfg.GeneratedKeys == nil {
		t.Fatal("GeneratedKeys is nil on first run")
	}
	if !strings.HasPrefix(cfg.Auth.AdminKey, "sr-admin-") || len(cfg.Auth.AdminKey) < len("sr-admin-")+43 {
		t.Errorf("admin key = %q, want sr-admin- plus 256-bit material", cfg.Auth.AdminKey)
	}
	if len(cfg.Auth.RouterKeys) != 1 || !strings.HasPrefix(cfg.Auth.RouterKeys[0], "sr-") ||
		strings.HasPrefix(cfg.Auth.RouterKeys[0], "sr-admin-") || len(cfg.Auth.RouterKeys[0]) < len("sr-")+43 {
		t.Errorf("router keys = %v, want one sr- key with 256-bit material", cfg.Auth.RouterKeys)
	}
	if cfg.Auth.AdminKey == cfg.Auth.RouterKeys[0] {
		t.Fatal("admin and router keys must differ")
	}
	if cfg.GeneratedKeys.AdminKey != cfg.Auth.AdminKey || cfg.GeneratedKeys.RouterKey != cfg.Auth.RouterKeys[0] {
		t.Errorf("GeneratedKeys does not match active keys: %+v", cfg.GeneratedKeys)
	}
	keysPath := KeysPath(path)
	if cfg.GeneratedKeys.Path != keysPath {
		t.Errorf("GeneratedKeys.Path = %q, want %q", cfg.GeneratedKeys.Path, keysPath)
	}
	info, err := os.Stat(keysPath)
	if err != nil {
		t.Fatalf("keys file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("keys file mode = %o, want 600", info.Mode().Perm())
	}
	before, err := os.ReadFile(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal(before, &stored); err != nil {
		t.Fatalf("keys file is not JSON: %v", err)
	}
	if stored["admin_key"] != cfg.Auth.AdminKey || stored["router_key"] != cfg.Auth.RouterKeys[0] {
		t.Errorf("stored keys do not match active keys")
	}
	// KeyMeta marks the generated router key so the dashboard can explain
	// where it came from instead of pretending it is a YAML key.
	if len(cfg.Auth.KeyMeta) != 1 || cfg.Auth.KeyMeta[0].Source != "generated" {
		t.Errorf("KeyMeta = %+v, want one generated key", cfg.Auth.KeyMeta)
	}

	again, err := Load(path)
	if err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if again.Auth.AdminKey != cfg.Auth.AdminKey || again.Auth.RouterKeys[0] != cfg.Auth.RouterKeys[0] {
		t.Error("restart generated different keys")
	}
	if again.GeneratedKeys != nil {
		t.Errorf("second Load GeneratedKeys = %+v, want nil so keys are printed once", again.GeneratedKeys)
	}
	after, err := os.ReadFile(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("second Load rewrote the keys file")
	}
}

func TestCompleteConfigDoesNotTouchKeysFile(t *testing.T) {
	path := writeConfig(t, `
auth: {router_keys: ["manual-router"], admin_key: "manual-admin"}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GeneratedKeys != nil {
		t.Errorf("GeneratedKeys = %+v, want nil", cfg.GeneratedKeys)
	}
	if _, err := os.Stat(KeysPath(path)); !os.IsNotExist(err) {
		t.Errorf("keys file exists for complete config (stat err = %v)", err)
	}
}

func TestPartialConfigGeneratesOnlyMissingKey(t *testing.T) {
	t.Run("router manual admin generated", func(t *testing.T) {
		path := writeConfig(t, `
auth: {router_keys: ["manual-router"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Auth.RouterKeys[0] != "manual-router" || !strings.HasPrefix(cfg.Auth.AdminKey, "sr-admin-") {
			t.Errorf("auth = %+v", cfg.Auth)
		}
		if cfg.GeneratedKeys == nil || cfg.GeneratedKeys.RouterKey != "" || cfg.GeneratedKeys.AdminKey != cfg.Auth.AdminKey {
			t.Errorf("GeneratedKeys = %+v, want admin only", cfg.GeneratedKeys)
		}
		raw, err := os.ReadFile(KeysPath(path))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "manual-router") || strings.Contains(string(raw), `"router_key"`) {
			t.Errorf("keys file should hold only the generated admin key: %s", raw)
		}
	})
	t.Run("admin manual router generated", func(t *testing.T) {
		path := writeConfig(t, `
auth: {admin_key: "manual-admin"}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Auth.AdminKey != "manual-admin" || len(cfg.Auth.RouterKeys) != 1 ||
			!strings.HasPrefix(cfg.Auth.RouterKeys[0], "sr-") {
			t.Errorf("auth = %+v", cfg.Auth)
		}
		if cfg.GeneratedKeys == nil || cfg.GeneratedKeys.AdminKey != "" {
			t.Errorf("GeneratedKeys = %+v, want router only", cfg.GeneratedKeys)
		}
		raw, err := os.ReadFile(KeysPath(path))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "manual-admin") || strings.Contains(string(raw), `"admin_key"`) {
			t.Errorf("keys file should hold only the generated router key: %s", raw)
		}
	})
}

func TestAllowNoAuthStillGeneratesAdminOnly(t *testing.T) {
	path := writeConfig(t, `
auth: {allow_no_auth: true}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auth.RouterKeys) != 0 {
		t.Errorf("router keys = %v, want none under explicit allow_no_auth", cfg.Auth.RouterKeys)
	}
	if !strings.HasPrefix(cfg.Auth.AdminKey, "sr-admin-") {
		t.Errorf("admin key = %q, want generated", cfg.Auth.AdminKey)
	}
}

func TestCorruptKeysFileFailsWithoutOverwrite(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	keysPath := KeysPath(path)
	if err := os.WriteFile(keysPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), keysPath) {
		t.Fatalf("err = %v, want clear error naming %s", err, keysPath)
	}
	raw, readErr := os.ReadFile(keysPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(raw) != "{not json" {
		t.Errorf("corrupt keys file was overwritten: %s", raw)
	}
}

func TestLooseKeysFilePermissionIsFixed(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	keysPath := KeysPath(path)
	content := `{"admin_key":"stored-admin","router_key":"stored-router"}` + "\n"
	if err := os.WriteFile(keysPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keysPath, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.AdminKey != "stored-admin" || cfg.Auth.RouterKeys[0] != "stored-router" {
		t.Errorf("auth = %+v, want stored keys", cfg.Auth)
	}
	if cfg.GeneratedKeys != nil {
		t.Errorf("GeneratedKeys = %+v, want nil for stored keys", cfg.GeneratedKeys)
	}
	info, err := os.Stat(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("keys file mode = %o, want fixed to 600", info.Mode().Perm())
	}
}

func TestSymlinkKeysFileRejected(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	target := filepath.Join(filepath.Dir(path), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"admin_key":"x","router_key":"y"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, KeysPath(path)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("err = %v, want symlink rejection", err)
	}
}

func TestInvalidConfigDoesNotGenerateKeys(t *testing.T) {
	path := writeConfig(t, `
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["ghost/m"]}}
`)
	if _, err := Load(path); err == nil {
		t.Fatal("Load succeeded for invalid config")
	}
	if _, err := os.Stat(KeysPath(path)); !os.IsNotExist(err) {
		t.Errorf("keys file created for invalid config (stat err = %v)", err)
	}
}

func TestLoadForCheckDoesNotGenerateKeys(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	cfg, err := LoadForCheck(path)
	if err != nil {
		t.Fatalf("LoadForCheck minimal config: %v", err)
	}
	if cfg.GeneratedKeys != nil {
		t.Errorf("GeneratedKeys = %+v, want nil in check mode", cfg.GeneratedKeys)
	}
	if _, err := os.Stat(KeysPath(path)); !os.IsNotExist(err) {
		t.Errorf("check mode created keys file (stat err = %v)", err)
	}
}

func TestOverlayRouterKeyCountsAsConfigured(t *testing.T) {
	path := writeConfig(t, `
auth: {admin_key: "manual-admin"}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`)
	overlay := &Overlay{RouterKeys: []OverlayKey{{ID: "key-1", Key: "overlay-router"}}}
	cfg, err := LoadWithOverlay(path, overlay)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auth.RouterKeys) != 1 || cfg.Auth.RouterKeys[0] != "overlay-router" {
		t.Errorf("router keys = %v", cfg.Auth.RouterKeys)
	}
	if _, err := os.Stat(KeysPath(path)); !os.IsNotExist(err) {
		t.Errorf("candidate validation created keys file (stat err = %v)", err)
	}
}

func TestLoadWithOverlayReadsStoredKeysWithoutGenerating(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	first, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := LoadWithOverlay(path, &Overlay{})
	if err != nil {
		t.Fatalf("candidate load with stored keys: %v", err)
	}
	if candidate.Auth.AdminKey != first.Auth.AdminKey ||
		len(candidate.Auth.RouterKeys) != 1 || candidate.Auth.RouterKeys[0] != first.Auth.RouterKeys[0] {
		t.Errorf("candidate auth = %+v, want stored generated keys", candidate.Auth)
	}
	if candidate.GeneratedKeys != nil {
		t.Errorf("candidate GeneratedKeys = %+v, want nil", candidate.GeneratedKeys)
	}
}

func TestConcurrentFirstLoadsGenerateOnce(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	const n = 8
	results := make(chan *Config, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			cfg, err := Load(path)
			results <- cfg
			errs <- err
		}()
	}
	var admin, router string
	generated := 0
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Load: %v", err)
		}
		cfg := <-results
		if admin == "" {
			admin, router = cfg.Auth.AdminKey, cfg.Auth.RouterKeys[0]
		} else if cfg.Auth.AdminKey != admin || cfg.Auth.RouterKeys[0] != router {
			t.Fatal("concurrent first loads disagree on keys")
		}
		if cfg.GeneratedKeys != nil {
			generated++
		}
	}
	if generated != 1 {
		t.Errorf("GeneratedKeys reported by %d loads, want exactly 1 (printed once)", generated)
	}
}

func TestPartialStoredKeysGenerateOnlyTheRest(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	if err := os.WriteFile(KeysPath(path), []byte(`{"admin_key":"stored-admin"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.AdminKey != "stored-admin" {
		t.Errorf("admin = %q, want stored", cfg.Auth.AdminKey)
	}
	if cfg.GeneratedKeys == nil || cfg.GeneratedKeys.AdminKey != "" ||
		cfg.GeneratedKeys.RouterKey != cfg.Auth.RouterKeys[0] {
		t.Errorf("GeneratedKeys = %+v, want router only", cfg.GeneratedKeys)
	}
	raw, err := os.ReadFile(KeysPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "stored-admin") {
		t.Errorf("stored admin lost on partial generation: %s", raw)
	}
}

func TestStoredAdminEqualRouterRejected(t *testing.T) {
	path := writeConfig(t, minimalNoAuthConfig)
	content := `{"admin_key":"same-key","router_key":"same-key"}` + "\n"
	if err := os.WriteFile(KeysPath(path), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "admin_key") {
		t.Fatalf("err = %v, want admin/router differ error", err)
	}
	raw, err := os.ReadFile(KeysPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != content {
		t.Errorf("invalid keys file overwritten: %s", raw)
	}
}
