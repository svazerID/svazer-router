package router

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestDailyBudgetPerKey(t *testing.T) {
	var hits atomic.Int32
	up := mockProvider(t, okHandler(&hits, "ok")) // 7 tokens per reply
	p := provider("a", up.URL, []string{"k"})
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	cfg.Auth.KeyMeta = []config.RouterKeyMeta{{Source: "overlay", Key: testRouterKey, DailyTokenBudget: 10}}
	r := newTestRouter(cfg)
	if rec := chat(t, r, chatBody("combo:x")); rec.Code != 200 {
		t.Fatalf("first %d", rec.Code)
	}
	if rec := chat(t, r, chatBody("combo:x")); rec.Code != 200 {
		t.Fatalf("second (7<10 before) %d %s", rec.Code, rec.Body)
	}
	rec := chat(t, r, chatBody("combo:x"))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "budget") {
		t.Fatalf("third should be budget 429, got %d %s", rec.Code, rec.Body)
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits %d want 2", hits.Load())
	}
}
