package router

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestGeneratedKeysAuthenticateChatAndAdmin(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "ok"))
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := fmt.Sprintf(`
providers:
  - name: alpha
    base_url: %q
    models: ["m1"]
combos:
  combo:utama: {chain: ["alpha/m1"]}
`, alpha.URL+"/v1")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("first Load: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	LogGeneratedKeys(logger, cfg)
	logged := logBuf.String()
	for _, want := range []string{cfg.Auth.AdminKey, cfg.Auth.RouterKeys[0], config.KeysPath(path), "save"} {
		if !strings.Contains(logged, want) {
			t.Errorf("first-run log missing %q: %s", want, logged)
		}
	}

	r := New(cfg, path, "test", logger)
	r.rand01 = func() float64 { return 0.5 }
	if rec := request(t, r, http.MethodPost, "/v1/chat/completions", chatBody("combo:utama"), ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("chat without key = %d, want 401", rec.Code)
	}
	if rec := request(t, r, http.MethodPost, "/v1/chat/completions", chatBody("combo:utama"), cfg.Auth.RouterKeys[0]); rec.Code != http.StatusOK {
		t.Errorf("chat with generated router key = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := request(t, r, http.MethodGet, "/admin/status", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("admin without key = %d, want 401", rec.Code)
	}
	if rec := request(t, r, http.MethodGet, "/admin/status", "", cfg.Auth.RouterKeys[0]); rec.Code != http.StatusUnauthorized {
		t.Errorf("admin with router key = %d, want 401", rec.Code)
	}
	if rec := request(t, r, http.MethodGet, "/admin/status", "", cfg.Auth.AdminKey); rec.Code != http.StatusOK {
		t.Errorf("admin with generated admin key = %d, want 200", rec.Code)
	}

	// Hot reload reuses the stored keys and never prints them again.
	logBuf.Reset()
	if err := r.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if strings.Contains(logBuf.String(), cfg.Auth.AdminKey) || strings.Contains(logBuf.String(), cfg.Auth.RouterKeys[0]) {
		t.Errorf("reload printed keys again: %s", logBuf.String())
	}
	if rec := request(t, r, http.MethodPost, "/v1/chat/completions", chatBody("combo:utama"), cfg.Auth.RouterKeys[0]); rec.Code != http.StatusOK {
		t.Errorf("chat after reload = %d, want 200", rec.Code)
	}
	if rec := request(t, r, http.MethodGet, "/admin/status", "", cfg.Auth.AdminKey); rec.Code != http.StatusOK {
		t.Errorf("admin after reload = %d, want 200", rec.Code)
	}
}
