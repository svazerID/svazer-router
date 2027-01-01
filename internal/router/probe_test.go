package router

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestQuotaErrorClassifiedWithCooldown(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"Free quota exhausted, please sign up to continue"}}`,
		`{"error":{"message":"insufficient credits"}}`,
		`{"error":{"message":"You exceeded your current quota"}}`,
	} {
		f := classifyHTTP(400, http.Header{}, []byte(body), nil, 0, time.Now(), func() float64 { return 0.5 })
		if f.reason != "quota_exhausted" || !f.fallback || f.cooldown <= 0 || !f.rateLimited {
			t.Fatalf("body %s -> %+v", body, f)
		}
	}
}

func TestHealthProbeOnce(t *testing.T) {
	up := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("probe path %s", r.URL.Path)
		}
		w.WriteHeader(503)
	})
	p := provider("a", up.URL, []string{"k"})
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	r := newTestRouter(cfg)
	r.probeOnce(context.Background())
	st := r.probeStatus("a")
	if st.OK || st.StatusCode != 503 || st.CheckedAt == "" {
		t.Fatalf("probe status %+v", st)
	}
	// route should be cooling down after probe failure
	rs := r.states.route("a", "m", "k")
	rs.mu.Lock()
	cooling := rs.cooldownUntil.After(r.now())
	rs.mu.Unlock()
	if !cooling {
		t.Fatal("probe failure did not cool down route")
	}
}
