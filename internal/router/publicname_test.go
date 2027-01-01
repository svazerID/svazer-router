package router

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

// Public model names never carry the provider: alias when set, otherwise
// the bare model id. The legacy provider/model route still resolves but
// is not listed.
func TestPublicModelNames(t *testing.T) {
	var hits atomic.Int32
	up := mockProvider(t, okHandler(&hits, "ok"))
	cfg := makeConfig(t,
		[]config.Provider{
			provider("dl", up.URL, []string{"k1"},
				config.Model{ID: "deepseek/deepseek-v4.1-flash-1214", Alias: "deepseek-flash"},
				config.Model{ID: "plain-model"}),
			provider("other", up.URL, []string{"k2"}, config.Model{ID: "m"}),
		},
		map[string]config.Combo{
			"combo:utama": {Strategy: "priority", Chain: chain("plain-model", "deepseek-flash")},
		})
	r := newTestRouter(cfg)

	rec := request(t, r, http.MethodGet, "/v1/models", "", testRouterKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("models status %d", rec.Code)
	}
	var out struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, m := range out.Data {
		ids[m.ID] = m.OwnedBy
		if strings.HasPrefix(m.ID, "dl/") || strings.HasPrefix(m.ID, "other/") {
			t.Errorf("model id %q carries the provider name", m.ID)
		}
	}
	for id, owner := range map[string]string{
		"deepseek-flash": "dl", "plain-model": "dl", "m": "other", "combo:utama": "svazer-router",
	} {
		if ids[id] != owner {
			t.Errorf("models[%q] owned_by = %q, want %q (all: %v)", id, ids[id], owner, ids)
		}
	}
	if _, ok := ids["deepseek/deepseek-v4.1-flash-1214"]; ok {
		t.Errorf("aliased model also listed under bare id: %v", ids)
	}

	// Bare id, alias, legacy route, and combo all resolve.
	for _, model := range []string{"plain-model", "deepseek-flash", "dl/plain-model", "m", "combo:utama"} {
		rec := chat(t, r, chatBody(model))
		if rec.Code != http.StatusOK {
			t.Errorf("model %q: status %d body %s", model, rec.Code, rec.Body.String())
		}
	}
}

func TestDuplicateBareModelIDRejected(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			Auth: config.Auth{RouterKeys: []string{"k"}},
			Providers: []config.Provider{
				{Name: "a", BaseURL: "http://127.0.0.1:1/v1", APIKeys: []string{"k"},
					Models: []config.Model{{ID: "same-model"}}},
				{Name: "b", BaseURL: "http://127.0.0.1:2/v1", APIKeys: []string{"k"},
					Models: []config.Model{{ID: "same-model"}}},
			},
			Combos: map[string]config.Combo{"combo:x": {Chain: chain("a/same-model")}},
		}
	}
	err := base().Validate()
	if err == nil {
		t.Fatal("duplicate bare model id across providers must be rejected")
	}
	if !strings.Contains(err.Error(), "same-model") || !strings.Contains(err.Error(), "alias") {
		t.Errorf("error should name the model and tell the operator to alias one: %v", err)
	}

	// Giving one of them an alias resolves the conflict.
	cfg := base()
	cfg.Providers[1].Models[0].Alias = "same-model-b"
	if err := cfg.Validate(); err != nil {
		t.Errorf("alias on one duplicate should validate: %v", err)
	}

	// Alias equal to another model's bare id conflicts.
	cfg = base()
	cfg.Providers[1].Models[0].ID = "other-model"
	cfg.Providers[1].Models[0].Alias = "same-model"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "same-model") {
		t.Errorf("alias equal to bare id must be rejected naming it: %v", err)
	}

	// Bare id equal to a combo name conflicts.
	cfg = base()
	cfg.Providers = cfg.Providers[:1]
	cfg.Combos = map[string]config.Combo{"same-model": {Chain: chain("a/same-model")}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "same-model") {
		t.Errorf("bare id equal to combo must be rejected naming it: %v", err)
	}
}
