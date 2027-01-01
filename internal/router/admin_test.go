package router

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

func adminRouter(t *testing.T, alphaURL, betaURL string) (*Router, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := fmt.Sprintf(`
server: {addr: "127.0.0.1:0"}
auth:
  router_keys: ["base-router-key-1234"]
  admin_key: "base-admin-key-5678"
providers:
  - name: alpha
    base_url: %q
    api_keys: ["alpha-secret-key-9999"]
    models: ["m1"]
  - name: beta
    base_url: %q
    api_keys: ["beta-secret-key-8888"]
    models: ["m2"]
combos:
  combo:utama:
    strategy: priority
    chain: ["alpha/m1", "beta/m2"]
`, alphaURL+"/v1", betaURL+"/v1")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := New(cfg, path, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.rand01 = func() float64 { return 0.5 }
	return r, path
}

func adminReq(t *testing.T, r *Router, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, r, method, path, body, "base-admin-key-5678")
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad JSON %q: %v", rec.Body.String(), err)
	}
	return out
}

func assertNoSecrets(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	body := rec.Body.String()
	for _, secret := range []string{"alpha-secret-key-9999", "beta-secret-key-8888", "base-router-key-1234", "base-admin-key-5678", "gamma-secret-key-7777"} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret %q leaked in payload: %s", secret, body)
		}
	}
}

func TestAdminAuthRequired(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "a"))
	beta := mockProvider(t, okHandler(&hits, "b"))
	r, _ := adminRouter(t, alpha.URL, beta.URL)
	for _, path := range []string{"/admin/providers", "/admin/combos", "/admin/usage", "/admin/keys"} {
		if rec := request(t, r, "GET", path, "", ""); rec.Code != 401 {
			t.Fatalf("GET %s without admin key = %d, want 401", path, rec.Code)
		}
		if rec := request(t, r, "GET", path, "", "base-router-key-1234"); rec.Code != 401 {
			t.Fatalf("GET %s with router key = %d, want 401", path, rec.Code)
		}
	}
	if rec := request(t, r, "POST", "/admin/playground", `{"model":"combo:utama","messages":[{"role":"user","content":"hi"}]}`, ""); rec.Code != 401 {
		t.Fatalf("playground without admin key = %d", rec.Code)
	}
}

func TestProviderAndComboCRUD(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "a"))
	beta := mockProvider(t, okHandler(&hits, "b"))
	gamma := mockProvider(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"m3"},{"id":"m4"}]}`)
			return
		}
		okHandler(&hits, "g")(w, req)
	})
	r, path := adminRouter(t, alpha.URL, beta.URL)

	// Test-provider import.
	rec := adminReq(t, r, "POST", "/admin/providers/test",
		fmt.Sprintf(`{"base_url":%q,"api_key":"gamma-secret-key-7777"}`, gamma.URL+"/v1"))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"m3"`) {
		t.Fatalf("provider test = %d %s", rec.Code, rec.Body.String())
	}
	assertNoSecrets(t, rec)

	// Create provider.
	rec = adminReq(t, r, "POST", "/admin/providers", fmt.Sprintf(
		`{"name":"gamma","base_url":%q,"api_keys":["gamma-secret-key-7777"],"models":[{"id":"m3","capabilities":["tools"]}],"rpm":60,"max_concurrent":4,"timeout_seconds":30,"weight":1.5}`, gamma.URL+"/v1"))
	if rec.Code != 201 {
		t.Fatalf("create provider = %d %s", rec.Code, rec.Body.String())
	}
	assertNoSecrets(t, rec)
	if !strings.Contains(rec.Body.String(), "7777") || !strings.Contains(rec.Body.String(), `"key_count":1`) {
		t.Fatalf("masked key missing: %s", rec.Body.String())
	}

	// Duplicate rejected.
	rec = adminReq(t, r, "POST", "/admin/providers", fmt.Sprintf(
		`{"name":"gamma","base_url":%q,"models":["m3"]}`, gamma.URL+"/v1"))
	if rec.Code != 409 {
		t.Fatalf("duplicate provider = %d %s", rec.Code, rec.Body.String())
	}

	// Edit base provider with empty keys: keys preserved, not copied to overlay.
	rec = adminReq(t, r, "PUT", "/admin/providers/alpha", fmt.Sprintf(
		`{"name":"alpha","base_url":%q,"api_keys":[],"models":["m1"],"rpm":10}`, alpha.URL+"/v1"))
	if rec.Code != 200 {
		t.Fatalf("edit provider = %d %s", rec.Code, rec.Body.String())
	}
	raw, err := os.ReadFile(config.OverlayPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "alpha-secret-key-9999") {
		t.Fatal("base key copied into overlay")
	}
	if r.Config().ProviderByName("alpha").APIKeys[0] != "alpha-secret-key-9999" {
		t.Fatal("base key lost after edit")
	}

	// Combo CRUD.
	rec = adminReq(t, r, "POST", "/admin/combos",
		`{"name":"combo:hemat","strategy":"weighted","chain":[{"route":"gamma/m3","priority":0,"weight":3},{"route":"alpha/m1","priority":1,"weight":1}]}`)
	if rec.Code != 201 {
		t.Fatalf("create combo = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "PUT", "/admin/combos/combo:hemat",
		`{"name":"combo:hemat","strategy":"priority","chain":[{"route":"alpha/m1"},{"route":"gamma/m3"}]}`)
	if rec.Code != 200 {
		t.Fatalf("edit combo = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "POST", "/admin/combos",
		`{"name":"combo:rusak","strategy":"priority","chain":[{"route":"gamma/nope"}]}`)
	if rec.Code != 400 {
		t.Fatalf("combo with unknown route = %d %s", rec.Code, rec.Body.String())
	}

	// Delete provider still used by combos: rejected, combos named.
	rec = adminReq(t, r, "DELETE", "/admin/providers/gamma", "")
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "combo:hemat") {
		t.Fatalf("delete in-use provider = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "DELETE", "/admin/combos/combo:hemat", "")
	if rec.Code != 200 {
		t.Fatalf("delete combo = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "DELETE", "/admin/providers/gamma", "")
	if rec.Code != 200 {
		t.Fatalf("delete provider = %d %s", rec.Code, rec.Body.String())
	}

	// Lists never leak keys.
	for _, p := range []string{"/admin/providers", "/admin/combos", "/admin/status", "/admin/keys", "/admin/usage"} {
		rec = adminReq(t, r, "GET", p, "")
		if rec.Code != 200 {
			t.Fatalf("GET %s = %d %s", p, rec.Code, rec.Body.String())
		}
		assertNoSecrets(t, rec)
	}
}

func TestPlaygroundFallbackAndUsagePersist(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, errorHandler(&hits, 500, `{"error":{"message":"boom"}}`, nil))
	beta := mockProvider(t, okHandler(&hits, "from-beta"))
	r, path := adminRouter(t, alpha.URL, beta.URL)
	r.now = func() time.Time { return time.Date(2027, 1, 1, 12, 30, 0, 0, time.UTC) }

	rec := adminReq(t, r, "POST", "/admin/playground",
		`{"model":"combo:utama","messages":[{"role":"user","content":"secret prompt text"}],"stream":false}`)
	if rec.Code != 200 {
		t.Fatalf("playground = %d %s", rec.Code, rec.Body.String())
	}
	out := decode(t, rec)
	if out["content"] != "from-beta" || out["provider"] != "beta" || out["attempts"] != float64(2) {
		t.Fatalf("playground fallback wrong: %v", out)
	}
	if strings.Contains(rec.Body.String(), "secret prompt") {
		t.Fatal("prompt echoed")
	}

	rec = adminReq(t, r, "GET", "/admin/usage", "")
	if rec.Code != 200 {
		t.Fatalf("usage = %d %s", rec.Code, rec.Body.String())
	}
	usage := decode(t, rec)
	totals := usage["totals"].(map[string]any)
	if totals["requests"] != float64(1) || totals["ok"] != float64(1) || totals["tokens"] != float64(7) {
		t.Fatalf("usage totals wrong: %v", totals)
	}
	hourly := usage["hourly"].([]any)
	if len(hourly) != 24 {
		t.Fatalf("hourly buckets = %d, want 24", len(hourly))
	}
	last := hourly[23].(map[string]any)
	if last["requests"] != float64(1) || last["tokens"] != float64(7) {
		t.Fatalf("last hourly bucket wrong: %v", last)
	}
	if usage["by_provider"] == nil || usage["by_model"] == nil || usage["by_combo"] == nil {
		t.Fatalf("usage breakdowns missing: %v", usage)
	}
	assertNoSecrets(t, rec)
	if strings.Contains(rec.Body.String(), "secret prompt") {
		t.Fatal("prompt stored in usage")
	}

	r.usage.flush()
	info, err := os.Stat(path + ".usage.json")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("usage mode = %o", info.Mode().Perm())
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r2 := New(cfg, path, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r2.now = r.now
	rec = adminReq(t, r2, "GET", "/admin/usage", "")
	totals = decode(t, rec)["totals"].(map[string]any)
	if totals["requests"] != float64(1) || totals["tokens"] != float64(7) {
		t.Fatalf("usage not persisted: %v", totals)
	}
}

func TestAPIKeysLifecycle(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "a"))
	beta := mockProvider(t, okHandler(&hits, "b"))
	r, _ := adminRouter(t, alpha.URL, beta.URL)

	rec := adminReq(t, r, "POST", "/admin/keys", `{"label":"phone"}`)
	if rec.Code != 201 {
		t.Fatalf("create key = %d %s", rec.Code, rec.Body.String())
	}
	created := decode(t, rec)
	key, _ := created["key"].(string)
	id, _ := created["id"].(string)
	if len(key) < 24 || id == "" {
		t.Fatalf("generated key/id weak: %v", created)
	}
	// New key works immediately on /v1.
	rec = request(t, r, "GET", "/v1/models", "", key)
	if rec.Code != 200 {
		t.Fatalf("new key on /v1/models = %d", rec.Code)
	}
	// List is masked and never repeats the key.
	rec = adminReq(t, r, "GET", "/admin/keys", "")
	if strings.Contains(rec.Body.String(), key) {
		t.Fatal("full key repeated in list")
	}
	if !strings.Contains(rec.Body.String(), key[len(key)-4:]) {
		t.Fatalf("masked tail missing: %s", rec.Body.String())
	}
	// Base key cannot be revoked from dashboard.
	list := decode(t, rec)["keys"].([]any)
	var baseID string
	for _, item := range list {
		m := item.(map[string]any)
		if m["source"] == "base" {
			baseID = m["id"].(string)
		}
	}
	rec = adminReq(t, r, "DELETE", "/admin/keys/"+baseID, "")
	if rec.Code != 400 {
		t.Fatalf("delete base key = %d %s", rec.Code, rec.Body.String())
	}
	// Revoke overlay key; it stops working.
	rec = adminReq(t, r, "DELETE", "/admin/keys/"+id, "")
	if rec.Code != 200 {
		t.Fatalf("revoke key = %d %s", rec.Code, rec.Body.String())
	}
	rec = request(t, r, "GET", "/v1/models", "", key)
	if rec.Code != 401 {
		t.Fatalf("revoked key still works: %d", rec.Code)
	}
}

func TestPlaygroundMultiTurnContextForwarded(t *testing.T) {
	var hits atomic.Int32
	var gotMessages atomic.Int32
	alpha := mockProvider(t, func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(req.Body)
		var parsed struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		_ = json.Unmarshal(body, &parsed)
		gotMessages.Store(int32(len(parsed.Messages)))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ctx-ok"}}],"usage":{"total_tokens":3}}`)
	})
	beta := mockProvider(t, okHandler(&hits, "from-beta"))
	r, _ := adminRouter(t, alpha.URL, beta.URL)
	rec := adminReq(t, r, "POST", "/admin/playground",
		`{"model":"combo:utama","messages":[{"role":"user","content":"nama saya Budi"},{"role":"assistant","content":"halo Budi"},{"role":"user","content":"siapa nama saya?"}]}`)
	if rec.Code != 200 {
		t.Fatalf("playground multi-turn = %d %s", rec.Code, rec.Body.String())
	}
	if gotMessages.Load() != 3 {
		t.Fatalf("upstream got %d messages, want 3 (full history)", gotMessages.Load())
	}
}
