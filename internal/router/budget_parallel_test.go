package router

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

// Concurrent requests must reserve budget atomically: with a budget that
// fits roughly one estimated request, parallel calls cannot all slip past
// the check before any of them spends.
func TestBudgetParallelReservation(t *testing.T) {
	release := make(chan struct{})
	var hits atomic.Int32
	up := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-release
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":7}}`)
	})
	p := provider("a", up.URL, []string{"k"})
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	cfg.Auth.KeyMeta = []config.RouterKeyMeta{{Source: "overlay", Key: testRouterKey, DailyTokenBudget: 1500}}
	r := newTestRouter(cfg)
	body := `{"model":"combo:x","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = chat(t, r, body).Code
		}(i)
	}
	// Let admitted requests reach upstream, then release them.
	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	ok, rejected := 0, 0
	for _, c := range codes {
		switch c {
		case 200:
			ok++
		case http.StatusTooManyRequests:
			rejected++
		default:
			t.Fatalf("unexpected code %d in %v", c, codes)
		}
	}
	if ok != 1 || rejected != 7 {
		t.Fatalf("parallel budget: ok=%d rejected=%d hits=%d, want 1/7/1", ok, rejected, hits.Load())
	}
	// Reservation settled to actual 7 tokens: a new request fits again.
	if rec := chat(t, r, body); rec.Code != 200 {
		t.Fatalf("after settle %d %s", rec.Code, rec.Body)
	}
}

func TestGeminiEmbeddingsTokensCounted(t *testing.T) {
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"embedding":{"values":[0.1,0.2]},"usageMetadata":{"promptTokenCount":11,"totalTokenCount":11}}`)
	})
	p := config.Provider{Name: "gem", Type: "gemini", BaseURL: srv.URL + "/v1beta", APIKeys: []string{"gk"}, Models: []config.Model{{ID: "emb-x", Alias: "emb-x"}}}
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:emb": {Chain: chain("gem/emb-x")}})
	cfg.Auth.KeyMeta = []config.RouterKeyMeta{{Source: "overlay", Key: testRouterKey, DailyTokenBudget: 100}}
	r := newTestRouter(cfg)
	rec := request(t, r, http.MethodPost, "/v1/embeddings", `{"model":"combo:emb","input":"hello world"}`, testRouterKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"prompt_tokens":11`) || !strings.Contains(rec.Body.String(), `"total_tokens":11`) {
		t.Fatalf("gemini embeddings usage %d %s", rec.Code, rec.Body)
	}
	if used := r.usage.clientTokensToday(r.now(), testRouterKey); used != 11 {
		t.Fatalf("budget usage = %d, want 11", used)
	}
}

func TestGeminiEmbeddingsTokenEstimateWhenNoUsage(t *testing.T) {
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"embedding":{"values":[0.1]}}`)
	})
	p := config.Provider{Name: "gem", Type: "gemini", BaseURL: srv.URL + "/v1beta", APIKeys: []string{"gk"}, Models: []config.Model{{ID: "emb-x", Alias: "emb-x"}}}
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:emb": {Chain: chain("gem/emb-x")}})
	r := newTestRouter(cfg)
	rec := request(t, r, http.MethodPost, "/v1/embeddings", `{"model":"combo:emb","input":"12345678"}`, testRouterKey)
	// 8 chars -> estimate 2 tokens, never 0.
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"total_tokens":2`) {
		t.Fatalf("gemini embeddings estimate %d %s", rec.Code, rec.Body)
	}
}
