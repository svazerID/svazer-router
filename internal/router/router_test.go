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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

// --- test helpers ------------------------------------------------------------

const (
	testRouterKey = "test-router-key"
	testAdminKey  = "test-admin-key"
)

func mockProvider(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// okHandler replies with a minimal valid chat completion and counts hits.
func okHandler(hits *atomic.Int32, marker string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"upstream","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`, marker)
	}
}

func errorHandler(hits *atomic.Int32, status int, body string, headers map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func provider(name, baseURL string, keys []string, models ...config.Model) config.Provider {
	if len(models) == 0 {
		models = []config.Model{{ID: "m", Alias: "m-" + name}}
	}
	return config.Provider{Name: name, BaseURL: baseURL + "/v1", APIKeys: keys, Models: models}
}

func chain(routes ...string) []config.ChainEntry {
	entries := make([]config.ChainEntry, len(routes))
	for i, route := range routes {
		entries[i] = config.ChainEntry{Route: route}
	}
	return entries
}

func makeConfig(t *testing.T, providers []config.Provider, combos map[string]config.Combo) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Auth:      config.Auth{RouterKeys: []string{testRouterKey}, AdminKey: testAdminKey},
		Providers: providers,
		Combos:    combos,
		LoadedAt:  time.Now(),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test config invalid: %v", err)
	}
	return cfg
}

func newTestRouter(cfg *config.Config) *Router {
	r := New(cfg, "", "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.rand01 = func() float64 { return 0.5 } // jitter factor exactly 1.0
	return r
}

func chat(t *testing.T, r *Router, body string) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, r, http.MethodPost, "/v1/chat/completions", body, testRouterKey)
}

func request(t *testing.T, r *Router, method, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	return rec
}

func chatBody(model string) string {
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)
}

// --- classification ----------------------------------------------------------

func TestClassifyHTTP(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	randHalf := func() float64 { return 0.5 }
	tests := []struct {
		name         string
		status       int
		header       http.Header
		body         string
		consec       int
		wantReason   string
		wantFallback bool
		wantCooldown time.Duration
		wantDisable  bool
		wantRate     bool
	}{
		{"429 with retry-after", 429, http.Header{"Retry-After": {"30"}},
			`{"error":{"message":"slow down","code":"rate_limit"}}`, 0,
			"rate_limit", true, 30 * time.Second, false, true},
		{"429 without header", 429, nil,
			`{"error":{"message":"slow down"}}`, 0,
			"rate_limit", true, 60 * time.Second, false, true},
		{"429 backoff grows", 429, nil,
			`{"error":{"message":"slow down"}}`, 2,
			"rate_limit", true, 240 * time.Second, false, true},
		{"429 backoff capped", 429, nil,
			`{"error":{"message":"slow down"}}`, 20,
			"rate_limit", true, 15 * time.Minute, false, true},
		{"500 transient", 500, nil, `{"error":{"message":"boom"}}`, 0,
			"transient", true, 10 * time.Second, false, false},
		{"503 backoff grows", 503, nil, `{"error":{"message":"boom"}}`, 1,
			"transient", true, 20 * time.Second, false, false},
		{"404 model not found", 404, nil, `{"error":{"message":"nope"}}`, 0,
			"model_not_found", true, time.Hour, false, false},
		{"400 model_not_found code falls back", 400, nil,
			`{"error":{"message":"model xyz does not exist","code":"model_not_found"}}`, 0,
			"model_not_found", true, time.Hour, false, false},
		{"400 bad request no fallback", 400, nil,
			`{"error":{"message":"messages is required","code":"invalid_request"}}`, 0,
			"bad_request", false, 0, false, false},
		{"422 no fallback", 422, nil, `{"error":{"message":"invalid"}}`, 0,
			"bad_request", false, 0, false, false},
		{"401 disables key", 401, nil, `{"error":{"message":"bad key"}}`, 0,
			"auth", true, 0, true, false},
		{"403 disables key", 403, nil, `{"error":{"message":"forbidden"}}`, 0,
			"auth", true, 0, true, false},
		{"408 transient", 408, nil, `{"error":{"message":"timeout"}}`, 0,
			"transient", true, 10 * time.Second, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := classifyHTTP(tc.status, tc.header, []byte(tc.body), nil, tc.consec, now, randHalf)
			if f.reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", f.reason, tc.wantReason)
			}
			if f.fallback != tc.wantFallback {
				t.Errorf("fallback = %v, want %v", f.fallback, tc.wantFallback)
			}
			if f.cooldown != tc.wantCooldown {
				t.Errorf("cooldown = %v, want %v", f.cooldown, tc.wantCooldown)
			}
			if f.disableKey != tc.wantDisable {
				t.Errorf("disableKey = %v, want %v", f.disableKey, tc.wantDisable)
			}
			if f.rateLimited != tc.wantRate {
				t.Errorf("rateLimited = %v, want %v", f.rateLimited, tc.wantRate)
			}
		})
	}
}

func TestParseRetryAfterHTTPDate(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	header := now.Add(45 * time.Second).Format(http.TimeFormat)
	if got := parseRetryAfter(header, now); got != 45*time.Second {
		t.Errorf("parseRetryAfter(date) = %v, want 45s", got)
	}
	if got := parseRetryAfter("garbage", now); got != 0 {
		t.Errorf("parseRetryAfter(garbage) = %v, want 0", got)
	}
}

func TestSanitizeMessageRedactsKeys(t *testing.T) {
	msg := sanitizeMessage("key sk-secret-123 was rejected", []string{"sk-secret-123"})
	if strings.Contains(msg, "sk-secret-123") {
		t.Errorf("secret leaked in %q", msg)
	}
	long := sanitizeMessage(strings.Repeat("x", 1000), nil)
	if len(long) > 310 {
		t.Errorf("message not truncated: %d chars", len(long))
	}
}

// --- fallback behaviour ------------------------------------------------------

func TestFallback429Then500ThenSuccess(t *testing.T) {
	var hitsA, hitsB, hitsC atomic.Int32
	a := mockProvider(t, errorHandler(&hitsA, 429, `{"error":{"message":"rate limited"}}`, map[string]string{"Retry-After": "60"}))
	b := mockProvider(t, errorHandler(&hitsB, 500, `{"error":{"message":"boom"}}`, nil))
	c := mockProvider(t, okHandler(&hitsC, "from-c"))
	cfg := makeConfig(t,
		[]config.Provider{
			provider("a", a.URL, []string{"key-a"}),
			provider("b", b.URL, []string{"key-b"}),
			provider("c", c.URL, []string{"key-c"}),
		},
		map[string]config.Combo{"combo:utama": {Strategy: "priority", Chain: chain("a/m", "b/m", "c/m")}},
	)
	rec := chat(t, newTestRouter(cfg), chatBody("combo:utama"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("X-Router-Provider"); got != "c" {
		t.Errorf("X-Router-Provider = %q, want c", got)
	}
	if got := rec.Header().Get("X-Router-Attempts"); got != "3" {
		t.Errorf("X-Router-Attempts = %q, want 3", got)
	}
	if !strings.Contains(rec.Body.String(), "from-c") {
		t.Errorf("body = %s, want c's reply", rec.Body)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 || hitsC.Load() != 1 {
		t.Errorf("hits a/b/c = %d/%d/%d, want 1/1/1", hitsA.Load(), hitsB.Load(), hitsC.Load())
	}
}

func TestBadRequestDoesNotFallback(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, errorHandler(&hitsA, 400, `{"error":{"message":"messages is required","code":"invalid_request"}}`, nil))
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"}), provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	rec := chat(t, newTestRouter(cfg), chatBody("combo:x"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body)
	}
	if hitsB.Load() != 0 {
		t.Errorf("provider b was tried %d times, want 0", hitsB.Load())
	}
	if !strings.Contains(rec.Body.String(), "messages is required") {
		t.Errorf("provider error not passed through: %s", rec.Body)
	}
}

func TestAuthFailureRotatesToSecondKey(t *testing.T) {
	var hits atomic.Int32
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") == "Bearer dead-key" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"second key works"}}],"usage":{"total_tokens":5}}`)
	})
	cfg := makeConfig(t,
		[]config.Provider{provider("a", srv.URL, []string{"dead-key", "good-key"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	r := newTestRouter(cfg)
	rec := chat(t, r, chatBody("combo:x"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("X-Router-Attempts"); got != "2" {
		t.Errorf("attempts = %q, want 2", got)
	}
	// The dead key stays disabled: the next request goes straight to the
	// good key in one attempt.
	rec = chat(t, r, chatBody("combo:x"))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Attempts") != "1" {
		t.Errorf("second request status/attempts = %d/%q, want 200/1", rec.Code, rec.Header().Get("X-Router-Attempts"))
	}
	if hits.Load() != 3 {
		t.Errorf("upstream hits = %d, want 3", hits.Load())
	}
}

func TestCooldownSkipsRouteUntilItExpires(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	var aHealthy atomic.Bool
	a := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		if !aHealthy.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"from-a"}}],"usage":{"total_tokens":1}}`)
	})
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"}), provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	r := newTestRouter(cfg)
	fakeNow := time.Now()
	r.now = func() time.Time { return fakeNow }

	rec := chat(t, r, chatBody("combo:x"))
	if rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("first request provider = %q, want b", rec.Header().Get("X-Router-Provider"))
	}
	rec = chat(t, r, chatBody("combo:x"))
	if rec.Header().Get("X-Router-Provider") != "b" || hitsA.Load() != 1 {
		t.Fatalf("during cooldown: provider = %q, a hits = %d; want b and 1",
			rec.Header().Get("X-Router-Provider"), hitsA.Load())
	}
	// Cooldown expires and a is healthy again: it is tried first again.
	fakeNow = fakeNow.Add(61 * time.Second)
	aHealthy.Store(true)
	rec = chat(t, r, chatBody("combo:x"))
	if rec.Header().Get("X-Router-Provider") != "a" {
		t.Fatalf("after cooldown provider = %q, want a", rec.Header().Get("X-Router-Provider"))
	}
}

func TestLocalRPMLimitSkipsToNextRoute(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, okHandler(&hitsA, "from-a"))
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	pa := provider("a", a.URL, []string{"key-a"})
	pa.RPM = 1
	cfg := makeConfig(t,
		[]config.Provider{pa, provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	r := newTestRouter(cfg)
	if rec := chat(t, r, chatBody("combo:x")); rec.Header().Get("X-Router-Provider") != "a" {
		t.Fatalf("first provider = %q, want a", rec.Header().Get("X-Router-Provider"))
	}
	rec := chat(t, r, chatBody("combo:x"))
	if rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("second provider = %q, want b (a hit local RPM)", rec.Header().Get("X-Router-Provider"))
	}
	if hitsA.Load() != 1 {
		t.Errorf("a hits = %d, want 1", hitsA.Load())
	}
}

func TestCapabilityFilterSkipsTextOnlyModelForVision(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, okHandler(&hitsA, "from-a"))
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	cfg := makeConfig(t,
		[]config.Provider{
			provider("a", a.URL, []string{"key-a"}, config.Model{ID: "m", Alias: "m-a", Capabilities: []string{"tools"}}),
			provider("b", b.URL, []string{"key-b"}, config.Model{ID: "m", Alias: "m-b", Capabilities: []string{"vision"}}),
		},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	body := `{"model":"combo:x","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`
	rec := chat(t, newTestRouter(cfg), body)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("status/provider = %d/%q, want 200/b; body=%s", rec.Code, rec.Header().Get("X-Router-Provider"), rec.Body)
	}
	if hitsA.Load() != 0 {
		t.Errorf("text-only model was tried %d times", hitsA.Load())
	}
}

func TestAllRateLimitedReturns429WithSmallestRetryAfter(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, errorHandler(&hitsA, 429, `{"error":{"message":"slow down"}}`, map[string]string{"Retry-After": "30"}))
	b := mockProvider(t, errorHandler(&hitsB, 429, `{"error":{"message":"slow down"}}`, map[string]string{"Retry-After": "10"}))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"}), provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	rec := chat(t, newTestRouter(cfg), chatBody("combo:x"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "10" {
		t.Errorf("Retry-After = %q, want smallest (10)", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"attempts"`) || !strings.Contains(body, "a/m: rate_limit") {
		t.Errorf("failure summary missing attempts: %s", body)
	}
	if strings.Contains(body, "key-a") || strings.Contains(body, "key-b") {
		t.Errorf("API key leaked in error body: %s", body)
	}
}

func TestHTTP200WithErrorEnvelopeFallsBack(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		io.WriteString(w, `{"error":{"message":"hidden failure","code":"server_error"}}`)
	})
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"}), provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	rec := chat(t, newTestRouter(cfg), chatBody("combo:x"))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("status/provider = %d/%q, want 200/b", rec.Code, rec.Header().Get("X-Router-Provider"))
	}
}

func TestDirectModelRouteAndUnknownModel(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, okHandler(&hits, "direct"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	r := newTestRouter(cfg)
	if rec := chat(t, r, chatBody("a/m")); rec.Code != http.StatusOK {
		t.Fatalf("direct route status = %d", rec.Code)
	}
	rec := chat(t, r, chatBody("combo:nope"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown model status = %d, want 404", rec.Code)
	}
}

// --- streaming ---------------------------------------------------------------

func streamHandler(hits *atomic.Int32, events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, event := range events {
			io.WriteString(w, event)
			flusher.Flush()
		}
	}
}

func TestStreamingSuccess(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, streamHandler(&hits,
		"data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n",
		"data: [DONE]\n\n",
	))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	body := `{"model":"combo:x","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := chat(t, newTestRouter(cfg), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content-type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "hel") || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Errorf("stream body incomplete: %s", rec.Body)
	}
}

func TestStreamingFirstEventErrorFallsBack(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, streamHandler(&hitsA,
		"data: {\"error\":{\"message\":\"provider exploded\",\"code\":\"server_error\"}}\n\n",
	))
	b := mockProvider(t, streamHandler(&hitsB,
		"data: {\"choices\":[{\"delta\":{\"content\":\"from-b\"}}]}\n\n",
		"data: [DONE]\n\n",
	))
	cfg := makeConfig(t,
		[]config.Provider{
			provider("a", a.URL, []string{"key-a"}, config.Model{ID: "m", Alias: "m-a"}),
			provider("b", b.URL, []string{"key-b"}, config.Model{ID: "m", Alias: "m-b"}),
		},
		map[string]config.Combo{"combo:x": {Chain: chain("m-a", "m-b")}},
	)
	body := `{"model":"combo:x","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := chat(t, newTestRouter(cfg), body)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("status/provider = %d/%q, want 200/b; body=%s", rec.Code, rec.Header().Get("X-Router-Provider"), rec.Body)
	}
	if strings.Contains(rec.Body.String(), "provider exploded") {
		t.Errorf("first provider's error event leaked to client: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "from-b") {
		t.Errorf("client did not receive b's stream: %s", rec.Body)
	}
}

// --- auth, models, admin -----------------------------------------------------

func TestAuthAndModels(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, okHandler(&hits, "ok"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	r := newTestRouter(cfg)

	if rec := request(t, r, "GET", "/health", "", ""); rec.Code != http.StatusOK {
		t.Errorf("health without auth = %d, want 200", rec.Code)
	}
	if rec := request(t, r, "GET", "/v1/models", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("models without key = %d, want 401", rec.Code)
	}
	if rec := request(t, r, "GET", "/v1/models", "", "wrong-key"); rec.Code != http.StatusUnauthorized {
		t.Errorf("models with wrong key = %d, want 401", rec.Code)
	}
	rec := request(t, r, "GET", "/v1/models", "", testRouterKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("models = %d", rec.Code)
	}
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &models); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, m := range models.Data {
		ids[m.ID] = true
	}
	if !ids["combo:x"] || !ids["m-a"] || ids["a/m"] {
		t.Errorf("models = %v, want combo:x and public name m-a, no provider/model", ids)
	}
	// Router key must not unlock admin, admin key must not unlock the API.
	if rec := request(t, r, "GET", "/admin/status", "", testRouterKey); rec.Code != http.StatusUnauthorized {
		t.Errorf("admin with router key = %d, want 401", rec.Code)
	}
	if rec := request(t, r, "GET", "/v1/models", "", testAdminKey); rec.Code != http.StatusUnauthorized {
		t.Errorf("models with admin key = %d, want 401", rec.Code)
	}
}

func TestAdminStatusAndDisabledAdmin(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, okHandler(&hits, "ok"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"super-secret-key"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	r := newTestRouter(cfg)
	chat(t, r, chatBody("combo:x")) // record usage: 7 tokens

	rec := request(t, r, "GET", "/admin/status", "", testAdminKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "super-secret-key") {
		t.Errorf("provider key leaked in admin status")
	}
	if !strings.Contains(body, `"total_tokens":7`) {
		t.Errorf("token usage not recorded: %s", body)
	}

	// No admin key configured: admin endpoints do not exist.
	cfg.Auth.AdminKey = ""
	if rec := request(t, r, "GET", "/admin/status", "", testAdminKey); rec.Code != http.StatusNotFound {
		t.Errorf("admin disabled = %d, want 404", rec.Code)
	}
}

// --- ordering strategies -----------------------------------------------------

func TestRoundRobinRotatesStart(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, okHandler(&hitsA, "from-a"))
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"}), provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Strategy: "round_robin", Chain: chain("a/m", "b/m")}},
	)
	r := newTestRouter(cfg)
	providers := []string{}
	for i := 0; i < 3; i++ {
		rec := chat(t, r, chatBody("combo:x"))
		providers = append(providers, rec.Header().Get("X-Router-Provider"))
	}
	if strings.Join(providers, ",") != "a,b,a" {
		t.Errorf("round robin order = %v, want [a b a]", providers)
	}
}

func TestWeightedOrderUsesWeights(t *testing.T) {
	cfg := makeConfig(t,
		[]config.Provider{
			provider("a", "http://127.0.0.1:1", []string{"key-a"}),
			provider("b", "http://127.0.0.1:2", []string{"key-b"}),
		},
		map[string]config.Combo{"combo:x": {Strategy: "weighted", Chain: chain("a/m", "b/m")}},
	)
	r := newTestRouter(cfg)
	// Exponential race with equal weights: draws 0.9 then 0.1 make b win.
	draws := []float64{0.9, 0.1}
	r.rand01 = func() float64 {
		v := draws[0]
		draws = draws[1:]
		return v
	}
	ordered := r.orderEntries(cfg, "combo:x", "weighted", cfg.Combos["combo:x"].Chain)
	if len(ordered) != 2 || ordered[0].Provider != "b" || ordered[1].Provider != "a" {
		t.Errorf("weighted order = %v, want [b a]", ordered)
	}
}

// --- reload ------------------------------------------------------------------

func TestReloadBadConfigKeepsOldAndGoodConfigSwaps(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, okHandler(&hits, "ok"))
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(content string) {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	good := fmt.Sprintf(`
auth: {router_keys: ["%s"], admin_key: "%s"}
providers: [{name: a, base_url: "%s/v1", api_keys: ["key-a"], models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`, testRouterKey, testAdminKey, a.URL)
	write(good)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := New(cfg, path, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.rand01 = func() float64 { return 0.5 }

	write("this is: [not valid")
	if err := r.Reload(); err == nil {
		t.Fatal("Reload of broken config succeeded")
	}
	if rec := chat(t, r, chatBody("combo:x")); rec.Code != http.StatusOK {
		t.Fatalf("old config stopped serving after bad reload: %d", rec.Code)
	}

	write(strings.Replace(good, `"combo:x"`, `"combo:y"`, 1))
	if err := r.Reload(); err != nil {
		t.Fatalf("Reload good config: %v", err)
	}
	if rec := chat(t, r, chatBody("combo:y")); rec.Code != http.StatusOK {
		t.Fatalf("new combo not serving after reload: %d", rec.Code)
	}
}

// --- concurrency -------------------------------------------------------------

func TestMaxConcurrentSkipsBusyProvider(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var hitsB atomic.Int32
	a := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		fmt.Fprint(w, `{"choices":[{"message":{"content":"from-a"}}],"usage":{"total_tokens":1}}`)
	})
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	pa := provider("a", a.URL, []string{"key-a"})
	pa.MaxConcurrent = 1
	cfg := makeConfig(t,
		[]config.Provider{pa, provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	r := newTestRouter(cfg)

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstDone <- chat(t, r, chatBody("combo:x")) }()
	<-entered // first request now occupies provider a

	rec := chat(t, r, chatBody("combo:x"))
	if rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("second request provider = %q, want b while a is busy", rec.Header().Get("X-Router-Provider"))
	}
	close(release)
	first := <-firstDone
	if first.Code != http.StatusOK || first.Header().Get("X-Router-Provider") != "a" {
		t.Fatalf("first request = %d/%q, want 200/a", first.Code, first.Header().Get("X-Router-Provider"))
	}
}

func TestConcurrentRequests(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, okHandler(&hits, "ok"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a", "key-a2"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	r := newTestRouter(cfg)
	var wg sync.WaitGroup
	failures := atomic.Int32{}
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := chat(t, r, chatBody("combo:x"))
			if rec.Code != http.StatusOK {
				failures.Add(1)
			}
		}()
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.Errorf("%d of 32 concurrent requests failed", failures.Load())
	}
}

func TestStreamingPingThenErrorStillFallsBack(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, streamHandler(&hitsA,
		": ping\n\n",
		"data: {\"error\":{\"message\":\"late failure\",\"code\":\"server_error\"}}\n\n",
	))
	b := mockProvider(t, streamHandler(&hitsB,
		"data: {\"choices\":[{\"delta\":{\"content\":\"from-b\"}}]}\n\n",
		"data: [DONE]\n\n",
	))
	cfg := makeConfig(t,
		[]config.Provider{
			provider("a", a.URL, []string{"key-a"}, config.Model{ID: "m", Alias: "m-a"}),
			provider("b", b.URL, []string{"key-b"}, config.Model{ID: "m", Alias: "m-b"}),
		},
		map[string]config.Combo{"combo:x": {Chain: chain("m-a", "m-b")}},
	)
	body := `{"model":"combo:x","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := chat(t, newTestRouter(cfg), body)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("status/provider = %d/%q, want 200/b; body=%s", rec.Code, rec.Header().Get("X-Router-Provider"), rec.Body)
	}
	if strings.Contains(rec.Body.String(), "late failure") {
		t.Errorf("error event after ping leaked to client: %s", rec.Body)
	}
}
