package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression tests for the fresh-reviewer findings (RED first, then GREEN).

// (3) Refreshing .env updates variables that came from the file, never
// variables that came from the real process environment.
func TestRefreshDotEnvUpdatesFileVarsOnly(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	writeEnv := func(content string) {
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const fileVar = "SVZR_REFRESH_FILE_VAR"
	const realVar = "SVZR_REFRESH_REAL_VAR"
	os.Unsetenv(fileVar)
	t.Setenv(realVar, "from-real-env")
	t.Cleanup(func() { os.Unsetenv(fileVar) })

	writeEnv(fileVar + "=first\n" + realVar + "=from-file\n")
	if err := LoadDotEnv(filepath.Join(dir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(fileVar); got != "first" {
		t.Fatalf("%s = %q, want first", fileVar, got)
	}
	if got := os.Getenv(realVar); got != "from-real-env" {
		t.Fatalf("%s = %q, want from-real-env (real env wins)", realVar, got)
	}

	// Both values change in the file; only the file-sourced one follows.
	writeEnv(fileVar + "=second\n" + realVar + "=changed-in-file\n")
	if err := LoadDotEnv(filepath.Join(dir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(fileVar); got != "second" {
		t.Errorf("%s = %q after refresh, want second", fileVar, got)
	}
	if got := os.Getenv(realVar); got != "from-real-env" {
		t.Errorf("%s = %q after refresh, want from-real-env (must not be stomped)", realVar, got)
	}

	// Removing the variable from the file removes it from the environment,
	// so a later config load fails fast instead of using a stale key.
	writeEnv(realVar + "=changed-in-file\n")
	if err := LoadDotEnv(filepath.Join(dir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, ok := os.LookupEnv(fileVar); ok {
		t.Errorf("%s still set after removal from .env", fileVar)
	}
}

// Optional hardening: provider header names/values with CRLF are rejected at
// load time instead of failing obscurely (or worse) at request time.
func TestProviderHeaderCRLFRejected(t *testing.T) {
	_, err := Load(writeConfig(t, `
auth: {router_keys: ["k"]}
providers:
  - name: a
    base_url: "https://a.example/v1"
    api_keys: ["key-a"]
    models: [m]
    headers: {"X-Test": "value\r\nInjected: yes"}
combos: {"combo:x": {chain: ["a/m"]}}
`))
	if err == nil || !strings.Contains(err.Error(), "header") {
		t.Errorf("Load with CRLF header value: err = %v, want header validation error", err)
	}
}

// Optional hardening: an absurd max_body_mb is rejected instead of silently
// allowing multi-gigabyte request bodies into memory.
func TestMaxBodyMBUpperBound(t *testing.T) {
	_, err := Load(writeConfig(t, `
server: {max_body_mb: 100000}
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`))
	if err == nil || !strings.Contains(err.Error(), "max_body_mb") {
		t.Errorf("Load with max_body_mb=100000: err = %v, want max_body_mb error", err)
	}
}

// --- pre-publish review fixes -------------------------------------------------

// A typo'd field inside an object model or chain entry must be rejected, not
// silently ignored (capabilities/priority would quietly vanish otherwise).
func TestModelAndChainUnknownFieldsRejected(t *testing.T) {
	_, err := Load(writeConfig(t, `
auth: {router_keys: ["k"]}
providers:
  - name: a
    base_url: "https://a.example/v1"
    models:
      - id: m
        capabilites: [vision]
combos: {"combo:x": {chain: ["a/m"]}}
`))
	if err == nil || !strings.Contains(err.Error(), "capabilites") {
		t.Errorf("model typo: err = %v, want unknown field capabilites error", err)
	}

	_, err = Load(writeConfig(t, `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos:
  "combo:x":
    chain:
      - route: a/m
        priorty: 1
`))
	if err == nil || !strings.Contains(err.Error(), "priorty") {
		t.Errorf("chain typo: err = %v, want unknown field priorty error", err)
	}
}

// server.addr is validated at load time so -check catches a broken address
// instead of the process dying at listen time.
func TestServerAddrValidated(t *testing.T) {
	for _, addr := range []string{"not-an-addr", "127.0.0.1:99999", "127.0.0.1:-1", ":abc", "127.0.0.1:"} {
		_, err := Load(writeConfig(t, `
server: {addr: "`+addr+`"}
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`))
		if err == nil || !strings.Contains(err.Error(), "server.addr") {
			t.Errorf("addr %q: err = %v, want server.addr validation error", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:8787", ":8787", "0.0.0.0:8787", "[::1]:8787", "127.0.0.1:0"} {
		if _, err := Load(writeConfig(t, `
server: {addr: "`+addr+`"}
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`)); err != nil {
			t.Errorf("addr %q: err = %v, want valid", addr, err)
		}
	}
}

// The admin key must differ from every router key, otherwise any API client
// silently holds admin access too.
func TestAdminKeyMustDifferFromRouterKeys(t *testing.T) {
	_, err := Load(writeConfig(t, `
auth: {router_keys: ["client-key", "shared-key"], admin_key: "shared-key"}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`))
	if err == nil || !strings.Contains(err.Error(), "admin_key") {
		t.Errorf("admin==router key: err = %v, want admin_key validation error", err)
	}
	if _, err := Load(writeConfig(t, `
auth: {router_keys: ["client-key"], admin_key: "different-admin-key"}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`)); err != nil {
		t.Errorf("distinct admin key: err = %v, want valid", err)
	}
}

// stream_idle_timeout_seconds defaults to 120 and rejects negative or absurd
// values at load time.
func TestStreamIdleTimeoutValidationAndDefault(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
auth: {router_keys: ["k"]}
providers: [{name: a, base_url: "https://a.example/v1", models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers[0].StreamIdleTimeoutSeconds; got != 120 {
		t.Errorf("default stream_idle_timeout_seconds = %d, want 120", got)
	}
	for _, value := range []string{"-5", "100000"} {
		_, err := Load(writeConfig(t, `
auth: {router_keys: ["k"]}
providers:
  - name: a
    base_url: "https://a.example/v1"
    models: [m]
    stream_idle_timeout_seconds: `+value+`
combos: {"combo:x": {chain: ["a/m"]}}
`))
		if err == nil || !strings.Contains(err.Error(), "stream_idle_timeout_seconds") {
			t.Errorf("stream_idle_timeout_seconds=%s: err = %v, want validation error", value, err)
		}
	}
}
