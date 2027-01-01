package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

type statusPayload struct {
	Providers []struct {
		Name             string `json:"name"`
		RPMLimit         int    `json:"rpm_limit"`
		ConcurrencyLimit int    `json:"concurrency_limit"`
	} `json:"providers"`
	RecentRequests []struct {
		Timestamp     string `json:"timestamp"`
		RequestID     string `json:"request_id"`
		Model         string `json:"model"`
		Provider      string `json:"provider"`
		UpstreamModel string `json:"upstream_model"`
		Attempts      int    `json:"attempts"`
		Status        string `json:"status"`
		StatusCode    int    `json:"status_code"`
		LatencyMs     int64  `json:"latency_ms"`
		Tokens        int64  `json:"tokens"`
		Stream        bool   `json:"stream"`
	} `json:"recent_requests"`
}

func fetchStatus(t *testing.T, r *Router) (statusPayload, string) {
	t.Helper()
	rec := request(t, r, http.MethodGet, "/admin/status", "", testAdminKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d: %s", rec.Code, rec.Body.String())
	}
	var payload statusPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return payload, rec.Body.String()
}

func TestRequestLogSuccessFallbackAndFailure(t *testing.T) {
	var okHits, failHits atomic.Int32
	okSrv := mockProvider(t, okHandler(&okHits, "hello"))
	failSrv := mockProvider(t, errorHandler(&failHits, http.StatusInternalServerError,
		`{"error":{"message":"boom-secret-prompt-echo"}}`, nil))
	alpha := provider("alpha", failSrv.URL, []string{"alpha-key-secret"}, config.Model{ID: "m", Alias: "m-alpha"})
	alpha.RPM = 30
	alpha.MaxConcurrent = 4
	beta := provider("beta", okSrv.URL, []string{"beta-key-secret"}, config.Model{ID: "m", Alias: "m-beta"})
	gamma := provider("gamma", failSrv.URL, []string{"gamma-key-secret"}, config.Model{ID: "m", Alias: "m-gamma"})
	cfg := makeConfig(t, []config.Provider{alpha, beta, gamma}, map[string]config.Combo{
		"combo:x": {Strategy: "priority", Chain: chain("alpha/m", "beta/m")},
		"combo:y": {Strategy: "priority", Chain: chain("gamma/m")},
	})
	// chain() leaves Provider/Model empty; Validate fills them.
	r := newTestRouter(cfg)

	secretPrompt := `{"model":"combo:x","messages":[{"role":"user","content":"my-secret-prompt-xyz"}]}`
	if rec := chat(t, r, secretPrompt); rec.Code != http.StatusOK {
		t.Fatalf("fallback chat = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := chat(t, r, chatBody("combo:y")); rec.Code != http.StatusBadGateway {
		t.Fatalf("all-fail chat = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := chat(t, r, chatBody("beta/m")); rec.Code != http.StatusOK {
		t.Fatalf("direct chat = %d: %s", rec.Code, rec.Body.String())
	}
	// Auth rejection and unknown model are not recorded (documented).
	_ = request(t, r, http.MethodPost, "/v1/chat/completions", chatBody("combo:x"), "wrong-key")
	_ = chat(t, r, chatBody("combo:nope"))

	payload, raw := fetchStatus(t, r)
	if len(payload.RecentRequests) != 3 {
		t.Fatalf("recent_requests = %d, want 3: %s", len(payload.RecentRequests), raw)
	}
	// Newest first.
	direct, failed, fallback := payload.RecentRequests[0], payload.RecentRequests[1], payload.RecentRequests[2]
	if direct.Status != "ok" || direct.StatusCode != 200 || direct.Provider != "beta" ||
		direct.UpstreamModel != "m" || direct.Attempts != 1 || direct.Tokens != 7 || direct.Stream {
		t.Errorf("direct entry wrong: %+v", direct)
	}
	if failed.Status != "error" || failed.StatusCode != 502 || failed.Provider != "gamma" || failed.Attempts != 1 {
		t.Errorf("failed entry wrong: %+v", failed)
	}
	if fallback.Status != "ok" || fallback.Provider != "beta" || fallback.Attempts != 2 || fallback.Model != "combo:x" {
		t.Errorf("fallback entry wrong: %+v", fallback)
	}
	for _, e := range payload.RecentRequests {
		if e.Timestamp == "" || e.RequestID == "" {
			t.Errorf("entry missing timestamp/request_id: %+v", e)
		}
	}
	for _, secret := range []string{"my-secret-prompt-xyz", "alpha-key-secret", "beta-key-secret", testRouterKey, testAdminKey} {
		if strings.Contains(raw, secret) {
			t.Errorf("admin status leaks %q", secret)
		}
	}
	if len(payload.Providers) != 3 || payload.Providers[0].RPMLimit != 30 || payload.Providers[0].ConcurrencyLimit != 4 {
		t.Errorf("provider limits not exposed: %+v", payload.Providers)
	}
}

func TestRequestLogRingCapacity(t *testing.T) {
	log := newRequestLog(3)
	for i := 0; i < 7; i++ {
		log.add(requestLogEntry{RequestID: fmt.Sprint(i)})
	}
	got := log.snapshot()
	if len(got) != 3 || got[0].RequestID != "6" || got[1].RequestID != "5" || got[2].RequestID != "4" {
		t.Fatalf("ring snapshot = %+v, want [6 5 4]", got)
	}
}

func TestRequestLogConcurrent(t *testing.T) {
	log := newRequestLog(requestLogCapacity)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				log.add(requestLogEntry{RequestID: fmt.Sprintf("%d-%d", g, i)})
				_ = log.snapshot()
			}
		}(g)
	}
	wg.Wait()
	if got := log.snapshot(); len(got) != requestLogCapacity {
		t.Fatalf("snapshot len = %d, want capacity %d", len(got), requestLogCapacity)
	}
}
