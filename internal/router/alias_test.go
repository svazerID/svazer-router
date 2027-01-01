package router

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

func aliasConfig(t *testing.T, upstream string) *config.Config {
	t.Helper()
	return makeConfig(t,
		[]config.Provider{
			provider("dl", upstream, []string{"k1"},
				config.Model{ID: "deepseek/deepseek-v4.1-flash-1214", Alias: "deepseek-flash"}),
			provider("other", upstream, []string{"k2"}, config.Model{ID: "m"}),
		},
		map[string]config.Combo{
			"combo:utama": {Strategy: "priority", Chain: chain("deepseek-flash")},
		})
}

func TestModelAliasResolvesChatAndCombo(t *testing.T) {
	var hits atomic.Int32
	up := mockProvider(t, okHandler(&hits, "alias-ok"))
	r := newTestRouter(aliasConfig(t, up.URL))

	for _, model := range []string{"deepseek-flash", "dl/deepseek/deepseek-v4.1-flash-1214", "combo:utama"} {
		rec := chat(t, r, chatBody(model))
		if rec.Code != http.StatusOK {
			t.Fatalf("model %q: status %d body %s", model, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Router-Provider"); got != "dl" {
			t.Errorf("model %q: X-Router-Provider = %q, want dl", model, got)
		}
		if got := rec.Header().Get("X-Router-Model"); got != "deepseek/deepseek-v4.1-flash-1214" {
			t.Errorf("model %q: X-Router-Model = %q, want real model id", model, got)
		}
	}
}

func TestModelAliasListedInModels(t *testing.T) {
	var hits atomic.Int32
	up := mockProvider(t, okHandler(&hits, "ok"))
	r := newTestRouter(aliasConfig(t, up.URL))
	rec := request(t, r, http.MethodGet, "/v1/models", "", testRouterKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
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
	}
	if ids["deepseek-flash"] != "dl" {
		t.Errorf("alias missing or wrong owned_by: %v", ids)
	}
	if _, ok := ids["dl/deepseek/deepseek-v4.1-flash-1214"]; ok {
		t.Errorf("provider/model route must not be listed: %v", ids)
	}
	if ids["m"] != "other" {
		t.Errorf("bare model id missing: %v", ids)
	}
}

func TestModelAliasConflictsRejected(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			Auth: config.Auth{RouterKeys: []string{"k"}},
			Providers: []config.Provider{
				{Name: "dl", BaseURL: "http://127.0.0.1:1/v1", APIKeys: []string{"k"},
					Models: []config.Model{{ID: "deepseek/x", Alias: "deepseek-flash"}}},
				{Name: "other", BaseURL: "http://127.0.0.1:2/v1", APIKeys: []string{"k"},
					Models: []config.Model{{ID: "m"}}},
			},
			Combos: map[string]config.Combo{
				"combo:utama": {Chain: chain("dl/deepseek/x")},
			},
		}
	}
	tests := []struct {
		name   string
		mutate func(*config.Config)
		want   string
	}{
		{"duplicate alias", func(c *config.Config) {
			c.Providers[1].Models[0].Alias = "deepseek-flash"
		}, "deepseek-flash"},
		{"alias equals combo", func(c *config.Config) {
			c.Providers[0].Models[0].Alias = "combo:utama"
		}, "combo:utama"},
		{"alias equals other route", func(c *config.Config) {
			c.Providers[0].Models[0].Alias = "other/m"
		}, "other/m"},
		{"alias equals own route", func(c *config.Config) {
			c.Providers[0].Models[0].Alias = "dl/deepseek/x"
		}, "dl/deepseek/x"},
		{"bad format", func(c *config.Config) {
			c.Providers[0].Models[0].Alias = "bad alias!"
		}, "bad alias!"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected conflict error naming %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not name conflicting alias %q", err, tt.want)
			}
		})
	}
}
