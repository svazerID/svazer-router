package router

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestEmbeddingsComboFallback(t *testing.T) {
	var badHits, goodHits atomic.Int32
	bad := mockProvider(t, errorHandler(&badHits, 503, `{"error":{"message":"down"}}`, nil))
	good := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"emb","usage":{"prompt_tokens":2,"total_tokens":2}}`))
	})
	cfg := makeConfig(t, []config.Provider{
		provider("bad", bad.URL, []string{"k"}, config.Model{ID: "emb", Alias: "emb-bad"}),
		provider("good", good.URL, []string{"k"}, config.Model{ID: "emb", Alias: "emb-good"}),
	}, map[string]config.Combo{"combo:emb": {Chain: chain("bad/emb", "good/emb")}})
	r := newTestRouter(cfg)
	rec := request(t, r, http.MethodPost, "/v1/embeddings", `{"model":"combo:emb","input":"hello"}`, testRouterKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "0.1") {
		t.Fatalf("embeddings %d %s", rec.Code, rec.Body)
	}
	if badHits.Load() != 1 || goodHits.Load() != 1 {
		t.Fatalf("hits bad=%d good=%d", badHits.Load(), goodHits.Load())
	}
}
