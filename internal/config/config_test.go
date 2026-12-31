package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const validConfig = `
auth:
  router_keys: ["${TEST_ROUTER_KEY}"]
  admin_key: "${TEST_ADMIN_KEY}"
providers:
  - name: alpha
    base_url: https://alpha.example/v1/
    api_keys: ["${TEST_ALPHA_KEY}"]
    models:
      - plain-model
      - id: org/vision-model
        capabilities: [vision, tools]
    rpm: 20
  - name: beta
    base_url: http://127.0.0.1:9999/v1
    models: [beta-model]
combos:
  "combo:utama":
    strategy: priority
    chain:
      - alpha/org/vision-model
      - route: beta/beta-model
        priority: 1
        weight: 2.5
`

func setTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("TEST_ROUTER_KEY", "router-secret")
	t.Setenv("TEST_ADMIN_KEY", "admin-secret")
	t.Setenv("TEST_ALPHA_KEY", "alpha-secret")
}

func TestLoadValidConfig(t *testing.T) {
	setTestEnv(t)
	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Addr != DefaultAddr {
		t.Errorf("addr = %q, want default %q", cfg.Server.Addr, DefaultAddr)
	}
	if cfg.Auth.RouterKeys[0] != "router-secret" {
		t.Errorf("router key not expanded from env")
	}
	alpha := cfg.ProviderByName("alpha")
	if alpha.BaseURL != "https://alpha.example/v1" {
		t.Errorf("base_url trailing slash not trimmed: %q", alpha.BaseURL)
	}
	if alpha.APIKeys[0] != "alpha-secret" {
		t.Errorf("provider key not expanded from env")
	}
	vision := alpha.ModelOf("org/vision-model")
	if vision == nil || !vision.HasCapability("vision") {
		t.Errorf("object model with capabilities not parsed: %+v", vision)
	}
	// Provider without keys gets one anonymous key (local servers).
	beta := cfg.ProviderByName("beta")
	if len(beta.APIKeys) != 1 || beta.APIKeys[0] != "" {
		t.Errorf("beta keys = %v, want one anonymous key", beta.APIKeys)
	}
	combo := cfg.Combos["combo:utama"]
	if len(combo.Chain) != 2 {
		t.Fatalf("chain len = %d", len(combo.Chain))
	}
	// Model names may contain slashes: split happens at the first slash.
	if combo.Chain[0].Provider != "alpha" || combo.Chain[0].Model != "org/vision-model" {
		t.Errorf("chain[0] parsed as %q/%q", combo.Chain[0].Provider, combo.Chain[0].Model)
	}
	if combo.Chain[0].Priority != 0 {
		t.Errorf("chain[0] priority = %d, want index 0", combo.Chain[0].Priority)
	}
	if combo.Chain[1].Priority != 1 || combo.Chain[1].Weight != 2.5 {
		t.Errorf("chain[1] priority/weight = %d/%v", combo.Chain[1].Priority, combo.Chain[1].Weight)
	}
}

func TestLoadMissingEnvFails(t *testing.T) {
	// Deliberately do not set the referenced variables.
	for _, name := range []string{"TEST_ROUTER_KEY", "TEST_ADMIN_KEY", "TEST_ALPHA_KEY"} {
		os.Unsetenv(name)
	}
	_, err := Load(writeConfig(t, validConfig))
	if err == nil || !strings.Contains(err.Error(), "is not set") {
		t.Fatalf("err = %v, want missing env error", err)
	}
}

func TestValidationErrors(t *testing.T) {
	setTestEnv(t)
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name: "no router keys without allow_no_auth",
			config: `
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`,
			wantErr: "allow_no_auth",
		},
		{
			name: "duplicate provider",
			config: `
auth: {router_keys: ["k"]}
providers:
  - {name: a, base_url: "https://a.example/v1", models: [m]}
  - {name: a, base_url: "https://b.example/v1", models: [m]}
combos: {"combo:x": {chain: ["a/m"]}}
`,
			wantErr: "duplicate provider",
		},
		{
			name: "base_url with credentials",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://user:pass@a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`,
			wantErr: "must not contain credentials",
		},
		{
			name: "base_url wrong scheme",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "ftp://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`,
			wantErr: "http:// or https://",
		},
		{
			name: "chain unknown provider",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["ghost/m"]}}
`,
			wantErr: "unknown provider",
		},
		{
			name: "chain unknown model",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/other"]}}
`,
			wantErr: "does not declare",
		},
		{
			name: "bad strategy",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {strategy: fastest, chain: ["a/m"]}}
`,
			wantErr: "unknown strategy",
		},
		{
			name: "negative rpm",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m], rpm: -1}]
combos: {"combo:x": {chain: ["a/m"]}}
`,
			wantErr: "must not be negative",
		},
		{
			name: "unknown capability",
			config: `
auth: {router_keys: ["k"]}
providers:
  - name: a
    base_url: "https://a.example/v1"
    models: [{id: m, capabilities: [telepathy]}]
combos: {"combo:x": {chain: ["a/m"]}}
`,
			wantErr: "unknown capability",
		},
		{
			name: "unknown yaml field",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m], bogus: 1}]
combos: {"combo:x": {chain: ["a/m"]}}
`,
			wantErr: "field bogus not found",
		},
		{
			name: "no combos",
			config: `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
`,
			wantErr: "at least one combo",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.config))
			if err == nil {
				t.Fatalf("Load succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want containing %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestAllowNoAuth(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
auth: {allow_no_auth: true}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Auth.RouterKeys) != 0 {
		t.Errorf("router keys = %v, want none", cfg.Auth.RouterKeys)
	}
	// Strategy defaults to priority.
	if cfg.Combos["combo:x"].Strategy != "priority" {
		t.Errorf("strategy = %q", cfg.Combos["combo:x"].Strategy)
	}
}

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"),
		[]byte("# comment\nDOTENV_TEST_KEY=from-file\nexport DOTENV_TEST_TWO=\"quoted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Unsetenv("DOTENV_TEST_KEY")
	os.Unsetenv("DOTENV_TEST_TWO")
	t.Cleanup(func() {
		os.Unsetenv("DOTENV_TEST_KEY")
		os.Unsetenv("DOTENV_TEST_TWO")
	})
	if err := LoadDotEnv(filepath.Join(dir, "config.yaml")); err != nil {
		t.Fatalf("LoadDotEnv: %v", err)
	}
	if os.Getenv("DOTENV_TEST_KEY") != "from-file" {
		t.Errorf("DOTENV_TEST_KEY = %q", os.Getenv("DOTENV_TEST_KEY"))
	}
	if os.Getenv("DOTENV_TEST_TWO") != "quoted" {
		t.Errorf("DOTENV_TEST_TWO = %q", os.Getenv("DOTENV_TEST_TWO"))
	}
	// Existing environment wins over the file.
	t.Setenv("DOTENV_TEST_KEY", "from-env")
	if err := LoadDotEnv(filepath.Join(dir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DOTENV_TEST_KEY") != "from-env" {
		t.Errorf("existing env was overwritten: %q", os.Getenv("DOTENV_TEST_KEY"))
	}
}
