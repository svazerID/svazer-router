package router

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestRenameBaseProvider(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "from-alpha"))
	beta := mockProvider(t, okHandler(&hits, "from-beta"))
	r, path := adminRouter(t, alpha.URL, beta.URL)

	rec := adminReq(t, r, "PUT", "/admin/providers/alpha", fmt.Sprintf(
		`{"name":"alfa","base_url":%q,"api_keys":[],"models":["m1"]}`, alpha.URL+"/v1"))
	if rec.Code != 200 {
		t.Fatalf("rename base provider = %d %s", rec.Code, rec.Body.String())
	}
	assertNoSecrets(t, rec)
	cfg := r.Config()
	if cfg.ProviderByName("alpha") != nil {
		t.Fatal("old provider name still present")
	}
	renamed := cfg.ProviderByName("alfa")
	if renamed == nil {
		t.Fatal("renamed provider missing")
	}
	if len(renamed.APIKeys) != 1 || renamed.APIKeys[0] != "alpha-secret-key-9999" {
		t.Fatalf("base keys not inherited after rename: %v", renamed.APIKeys)
	}
	// Combo chain follows the rename.
	combo := cfg.Combos["combo:utama"]
	if combo.Chain[0].Route != "alfa/m1" || combo.Chain[0].Provider != "alfa" {
		t.Fatalf("chain not rewritten: %+v", combo.Chain[0])
	}
	// Overlay hides the base name and never holds the base key.
	raw, err := os.ReadFile(config.OverlayPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "alpha-secret-key-9999") {
		t.Fatal("base key copied into overlay on rename")
	}
	if !strings.Contains(string(raw), `"alpha"`) || !strings.Contains(string(raw), "keep_keys_from") {
		t.Fatalf("overlay missing deleted/keep_keys_from: %s", raw)
	}
	// Chat still works via combo and via the unchanged public name.
	rec = request(t, r, "POST", "/v1/chat/completions",
		`{"model":"combo:utama","messages":[{"role":"user","content":"hi"}]}`, "base-router-key-1234")
	if rec.Code != 200 || rec.Header().Get("X-Router-Provider") != "alfa" {
		t.Fatalf("chat after rename = %d provider=%q %s", rec.Code, rec.Header().Get("X-Router-Provider"), rec.Body.String())
	}
	rec = request(t, r, "POST", "/v1/chat/completions",
		`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`, "base-router-key-1234")
	if rec.Code != 200 {
		t.Fatalf("chat by public name after rename = %d %s", rec.Code, rec.Body.String())
	}
	rec = request(t, r, "GET", "/v1/models", "", "base-router-key-1234")
	if !strings.Contains(rec.Body.String(), `"m1"`) || strings.Contains(rec.Body.String(), "alfa/m1") {
		t.Fatalf("/v1/models after rename wrong: %s", rec.Body.String())
	}
	// Reload from disk keeps the rename.
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ProviderByName("alfa") == nil || reloaded.ProviderByName("alpha") != nil {
		t.Fatal("rename lost on reload")
	}
	if reloaded.ProviderByName("alfa").APIKeys[0] != "alpha-secret-key-9999" {
		t.Fatal("base keys lost on reload after rename")
	}
}

func TestRenameOverlayProviderAndCombo(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "a"))
	beta := mockProvider(t, okHandler(&hits, "b"))
	gamma := mockProvider(t, okHandler(&hits, "g"))
	r, _ := adminRouter(t, alpha.URL, beta.URL)

	rec := adminReq(t, r, "POST", "/admin/providers", fmt.Sprintf(
		`{"name":"gamma","base_url":%q,"api_keys":["gamma-secret-key-7777"],"models":["m3"]}`, gamma.URL+"/v1"))
	if rec.Code != 201 {
		t.Fatalf("create gamma = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "POST", "/admin/combos",
		`{"name":"combo:hemat","strategy":"priority","chain":[{"route":"gamma/m3"},{"route":"alpha/m1"}]}`)
	if rec.Code != 201 {
		t.Fatalf("create combo = %d %s", rec.Code, rec.Body.String())
	}

	// Rename overlay provider; empty keys keep the stored overlay keys.
	rec = adminReq(t, r, "PUT", "/admin/providers/gamma", fmt.Sprintf(
		`{"name":"gama","base_url":%q,"api_keys":[],"models":["m3"]}`, gamma.URL+"/v1"))
	if rec.Code != 200 {
		t.Fatalf("rename overlay provider = %d %s", rec.Code, rec.Body.String())
	}
	cfg := r.Config()
	if cfg.ProviderByName("gamma") != nil || cfg.ProviderByName("gama") == nil {
		t.Fatal("overlay provider rename not applied")
	}
	if cfg.ProviderByName("gama").APIKeys[0] != "gamma-secret-key-7777" {
		t.Fatal("overlay keys lost on rename")
	}
	if got := cfg.Combos["combo:hemat"].Chain[0].Route; got != "gama/m3" {
		t.Fatalf("overlay combo chain not rewritten: %q", got)
	}

	// Rename a base combo.
	rec = adminReq(t, r, "PUT", "/admin/combos/combo:utama",
		`{"name":"combo:baru","strategy":"priority","chain":[{"route":"alpha/m1"},{"route":"beta/m2"}]}`)
	if rec.Code != 200 {
		t.Fatalf("rename combo = %d %s", rec.Code, rec.Body.String())
	}
	cfg = r.Config()
	if _, ok := cfg.Combos["combo:utama"]; ok {
		t.Fatal("old combo name still present")
	}
	if _, ok := cfg.Combos["combo:baru"]; !ok {
		t.Fatal("renamed combo missing")
	}
	rec = request(t, r, "POST", "/v1/chat/completions",
		`{"model":"combo:baru","messages":[{"role":"user","content":"hi"}]}`, "base-router-key-1234")
	if rec.Code != 200 {
		t.Fatalf("chat renamed combo = %d %s", rec.Code, rec.Body.String())
	}
	rec = request(t, r, "POST", "/v1/chat/completions",
		`{"model":"combo:utama","messages":[{"role":"user","content":"hi"}]}`, "base-router-key-1234")
	if rec.Code == 200 {
		t.Fatal("old combo name still answers")
	}
}

func TestRenameConflictsRejected(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "a"))
	beta := mockProvider(t, okHandler(&hits, "b"))
	r, _ := adminRouter(t, alpha.URL, beta.URL)

	rec := adminReq(t, r, "PUT", "/admin/providers/alpha", fmt.Sprintf(
		`{"name":"beta","base_url":%q,"api_keys":[],"models":["m1"]}`, alpha.URL+"/v1"))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "beta") {
		t.Fatalf("rename to existing provider = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "PUT", "/admin/providers/alpha", fmt.Sprintf(
		`{"name":"a/b","base_url":%q,"api_keys":[],"models":["m1"]}`, alpha.URL+"/v1"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rename to invalid name = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "POST", "/admin/combos",
		`{"name":"combo:lain","strategy":"priority","chain":[{"route":"alpha/m1"}]}`)
	if rec.Code != 201 {
		t.Fatalf("create combo = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminReq(t, r, "PUT", "/admin/combos/combo:utama",
		`{"name":"combo:lain","strategy":"priority","chain":[{"route":"alpha/m1"}]}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "combo:lain") {
		t.Fatalf("rename to existing combo = %d %s", rec.Code, rec.Body.String())
	}
	// Nothing moved.
	if r.Config().ProviderByName("alpha") == nil {
		t.Fatal("provider lost after rejected rename")
	}
	if _, ok := r.Config().Combos["combo:utama"]; !ok {
		t.Fatal("combo lost after rejected rename")
	}
}

func TestRenameKeepsRouteState(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "a"))
	beta := mockProvider(t, okHandler(&hits, "b"))
	r, _ := adminRouter(t, alpha.URL, beta.URL)

	until := time.Now().Add(5 * time.Minute)
	st := r.states.route("alpha", "m1", "alpha-secret-key-9999")
	st.mu.Lock()
	st.cooldownUntil = until
	st.consecFails = 3
	st.mu.Unlock()
	ks := r.states.key("alpha", "alpha-secret-key-9999")
	ks.mu.Lock()
	ks.disabled = true
	ks.mu.Unlock()

	rec := adminReq(t, r, "PUT", "/admin/providers/alpha", fmt.Sprintf(
		`{"name":"alfa","base_url":%q,"api_keys":[],"models":["m1"]}`, alpha.URL+"/v1"))
	if rec.Code != 200 {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body.String())
	}
	st = r.states.route("alfa", "m1", "alpha-secret-key-9999")
	st.mu.Lock()
	gotUntil, gotFails := st.cooldownUntil, st.consecFails
	st.mu.Unlock()
	if !gotUntil.Equal(until) || gotFails != 3 {
		t.Fatalf("route state reset on rename: until=%v fails=%d", gotUntil, gotFails)
	}
	ks = r.states.key("alfa", "alpha-secret-key-9999")
	ks.mu.Lock()
	disabled := ks.disabled
	ks.mu.Unlock()
	if !disabled {
		t.Fatal("key disabled state reset on rename")
	}
}
