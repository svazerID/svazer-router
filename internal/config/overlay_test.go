package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const overlayBaseYAML = `
server: {addr: "127.0.0.1:0"}
auth:
  router_keys: ["base-router-key"]
  admin_key: "base-admin-key"
providers:
  - name: alpha
    base_url: "http://127.0.0.1:9001/v1"
    api_keys: ["alpha-secret-key"]
    models: ["m1"]
  - name: beta
    base_url: "http://127.0.0.1:9002/v1"
    api_keys: ["beta-secret-key"]
    models: ["m2"]
combos:
  combo:utama:
    strategy: priority
    chain: ["alpha/m1", "beta/m2"]
  combo:lama:
    chain: ["beta/m2"]
`

func TestOverlayMerge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(overlayBaseYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	overlay := &Overlay{
		Providers: []Provider{{
			Name: "alpha", BaseURL: "http://127.0.0.1:9999/v1",
			KeepBaseKeys: true, Models: []Model{{ID: "m1"}, {ID: "m9"}},
		}, {
			Name: "gamma", BaseURL: "http://127.0.0.1:9003/v1",
			APIKeys: []string{"gamma-secret-key"}, Models: []Model{{ID: "m3"}},
		}},
		Combos: map[string]Combo{
			"combo:utama": {Strategy: "weighted", Chain: []ChainEntry{{Route: "gamma/m3", Weight: 2}, {Route: "alpha/m9"}}},
		},
		RouterKeys:       []OverlayKey{{ID: "k1", Label: "laptop", Key: "overlay-router-key"}},
		DeletedProviders: []string{"beta"},
		DeletedCombos:    []string{"combo:lama"},
	}
	if err := SaveOverlay(path, overlay); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(OverlayPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("overlay mode = %o, want 600", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(OverlayPath(path))
	if strings.Contains(string(raw), "alpha-secret-key") {
		t.Fatal("overlay copied base provider key plaintext")
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProviderByName("beta") != nil {
		t.Fatal("deleted base provider still present")
	}
	alpha := cfg.ProviderByName("alpha")
	if alpha == nil || alpha.BaseURL != "http://127.0.0.1:9999/v1" || alpha.Source != "overlay" {
		t.Fatalf("alpha overlay not applied: %+v", alpha)
	}
	if len(alpha.APIKeys) != 1 || alpha.APIKeys[0] != "alpha-secret-key" {
		t.Fatalf("keep_base_keys did not inherit keys: %v", alpha.APIKeys)
	}
	if cfg.ProviderByName("gamma") == nil || cfg.ProviderByName("gamma").Source != "overlay" {
		t.Fatal("overlay provider missing")
	}
	if _, ok := cfg.Combos["combo:lama"]; ok {
		t.Fatal("deleted combo still present")
	}
	combo := cfg.Combos["combo:utama"]
	if combo.Strategy != "weighted" || combo.Source != "overlay" || len(combo.Chain) != 2 {
		t.Fatalf("combo overlay not applied: %+v", combo)
	}
	found := false
	for _, k := range cfg.Auth.RouterKeys {
		if k == "overlay-router-key" {
			found = true
		}
	}
	if !found {
		t.Fatal("overlay router key not merged")
	}
}

func TestOverlayInvalidRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(overlayBaseYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(OverlayPath(path), []byte(`{"providers":[{"name":"x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("invalid overlay config loaded without error")
	}
}
