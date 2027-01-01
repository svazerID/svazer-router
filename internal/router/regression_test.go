package router

import (
	"context"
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

// Regression tests for the fresh-reviewer findings. Each was written first
// and observed failing against the pre-fix code (RED), then fixed (GREEN).

// --- (3) reload must pick up .env changes -----------------------------------

func keyGateProvider(t *testing.T, goodKey string) *httptest.Server {
	t.Helper()
	return mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+goodKey {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":1}}`)
	})
}

func writeDotEnvConfig(t *testing.T, dir, baseURL, envVar string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	content := fmt.Sprintf(`
auth: {router_keys: ["%s"], admin_key: "%s"}
providers: [{name: a, base_url: "%s/v1", api_keys: ["${%s}"], models: [m]}]
combos: {"combo:x": {chain: ["a/m"]}}
`, testRouterKey, testAdminKey, baseURL, envVar)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReloadPicksUpDotEnvChanges(t *testing.T) {
	srv := keyGateProvider(t, "good-key")
	dir := t.TempDir()
	const envVar = "SVZR_TEST_PROVIDER_KEY"
	os.Unsetenv(envVar)
	t.Cleanup(func() { os.Unsetenv(envVar) })
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envVar+"=wrong-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeDotEnvConfig(t, dir, srv.URL, envVar)
	if err := config.LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := New(cfg, path, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.rand01 = func() float64 { return 0.5 }

	if rec := chat(t, r, chatBody("combo:x")); rec.Code != http.StatusBadGateway {
		t.Fatalf("with wrong .env key: status = %d, want 502", rec.Code)
	}
	// Operator fixes the key in .env and reloads; no restart.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envVar+"=good-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := request(t, r, http.MethodPost, "/admin/reload", "", testAdminKey); rec.Code != http.StatusOK {
		t.Fatalf("admin reload = %d, body = %s", rec.Code, rec.Body)
	}
	rec := chat(t, r, chatBody("combo:x"))
	if rec.Code != http.StatusOK {
		t.Fatalf("after .env fix + reload: status = %d, want 200; body = %s", rec.Code, rec.Body)
	}
}

func TestWatchConfigReloadsOnDotEnvChange(t *testing.T) {
	srv := keyGateProvider(t, "good-key")
	dir := t.TempDir()
	const envVar = "SVZR_TEST_WATCH_KEY"
	os.Unsetenv(envVar)
	t.Cleanup(func() { os.Unsetenv(envVar) })
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envVar+"=wrong-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeDotEnvConfig(t, dir, srv.URL, envVar)
	if err := config.LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := New(cfg, path, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.rand01 = func() float64 { return 0.5 }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.WatchConfig(ctx)
	// Let the watcher record its initial modification times before the edit,
	// like an operator editing .env while the router is already running.
	time.Sleep(300 * time.Millisecond)

	// Only .env changes; the config file is untouched.
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte(envVar+"=good-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(envPath, future, future); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		if rec := chat(t, r, chatBody("combo:x")); rec.Code == http.StatusOK {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("watcher did not pick up the .env change within 7s")
}

// --- (4) empty/invalid first stream event must fall back ---------------------

func TestStreamingInvalidFirstEventFallsBack(t *testing.T) {
	cases := []struct {
		name   string
		events []string
	}{
		{"ping then EOF", []string{": ping\n\n"}},
		{"DONE as first event", []string{"data: [DONE]\n\n"}},
		{"non-JSON data", []string{"data: hello there\n\n"}},
		{"JSON without choices", []string{"data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\"}\n\n"}},
		{"empty choices", []string{"data: {\"choices\":[]}\n\n"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hitsA, hitsB atomic.Int32
			a := mockProvider(t, streamHandler(&hitsA, tc.events...))
			b := mockProvider(t, streamHandler(&hitsB,
				"data: {\"choices\":[{\"delta\":{\"content\":\"from-b\"}}]}\n\n",
				"data: [DONE]\n\n",
			))
			cfg := makeConfig(t,
				[]config.Provider{provider("a", a.URL, []string{"key-a"}), provider("b", b.URL, []string{"key-b"})},
				map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
			)
			body := `{"model":"combo:x","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			rec := chat(t, newTestRouter(cfg), body)
			if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Provider") != "b" {
				t.Fatalf("status/provider = %d/%q, want 200/b; body=%s",
					rec.Code, rec.Header().Get("X-Router-Provider"), rec.Body)
			}
			if got := rec.Header().Get("X-Router-Attempts"); got != "2" {
				t.Errorf("attempts = %q, want 2", got)
			}
			if !strings.Contains(rec.Body.String(), "from-b") {
				t.Errorf("client did not receive b's stream: %s", rec.Body)
			}
		})
	}
}

// --- (5) upstream redirects are not followed ---------------------------------

func TestUpstreamRedirectIsNotFollowedAndFallsBack(t *testing.T) {
	var targetHits atomic.Int32
	var targetSawCustom atomic.Bool
	target := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if r.Header.Get("X-Custom-Secret") != "" {
			targetSawCustom.Store(true)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"redirect target"}}],"usage":{"total_tokens":1}}`)
	})
	var hitsA, hitsB atomic.Int32
	a := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Location", target.URL+"/v1/chat/completions")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	b := mockProvider(t, okHandler(&hitsB, "from-b"))
	pa := provider("a", a.URL, []string{"key-a"})
	pa.Headers = map[string]string{"X-Custom-Secret": "do-not-leak"}
	cfg := makeConfig(t,
		[]config.Provider{pa, provider("b", b.URL, []string{"key-b"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	rec := chat(t, newTestRouter(cfg), chatBody("combo:x"))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Provider") != "b" {
		t.Fatalf("status/provider = %d/%q, want 200/b; body=%s",
			rec.Code, rec.Header().Get("X-Router-Provider"), rec.Body)
	}
	if targetHits.Load() != 0 {
		t.Errorf("redirect target was contacted %d times, want 0", targetHits.Load())
	}
	if targetSawCustom.Load() {
		t.Error("custom provider header leaked to redirect target")
	}
}

// --- (7)+(14) classification: 402, Retry-After cap, model-not-found first ---

func TestClassify402RetryAfterCapAndModelNotFoundPrecedence(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	randHalf := func() float64 { return 0.5 }

	f := classifyHTTP(402, nil, []byte(`{"error":{"message":"insufficient balance"}}`), nil, 0, now, randHalf)
	if f.reason != "auth" || !f.disableKey || !f.fallback {
		t.Errorf("402 = reason %q disable %v fallback %v, want auth/true/true", f.reason, f.disableKey, f.fallback)
	}

	f = classifyHTTP(429, http.Header{"Retry-After": {"3600"}},
		[]byte(`{"error":{"message":"slow down"}}`), nil, 0, now, randHalf)
	if f.cooldown != 15*time.Minute || f.retryAfter != 15*time.Minute {
		t.Errorf("429 Retry-After 3600: cooldown/retryAfter = %v/%v, want both capped at 15m",
			f.cooldown, f.retryAfter)
	}

	// A clear model-not-found message wins over auth-disable: the key may be
	// fine, the model name is wrong.
	f = classifyHTTP(401, nil,
		[]byte(`{"error":{"message":"model xyz does not exist","code":"model_not_found"}}`), nil, 0, now, randHalf)
	if f.reason != "model_not_found" || f.disableKey {
		t.Errorf("401 model_not_found = reason %q disable %v, want model_not_found/false", f.reason, f.disableKey)
	}
	f = classifyHTTP(403, nil,
		[]byte(`{"error":{"message":"no such model"}}`), nil, 0, now, randHalf)
	if f.reason != "model_not_found" || f.disableKey {
		t.Errorf("403 no such model = reason %q disable %v, want model_not_found/false", f.reason, f.disableKey)
	}

	// 3xx is transient (redirects are never followed).
	f = classifyHTTP(307, nil, []byte(`{}`), nil, 0, now, randHalf)
	if f.reason != "transient" || !f.fallback {
		t.Errorf("307 = reason %q fallback %v, want transient/true", f.reason, f.fallback)
	}
}

// --- (8) all-failed Retry-After comes from this chain only -------------------

func TestAllFailedRetryAfterFromChainIncludingLocalRPM(t *testing.T) {
	var hitsA, hitsB, hitsC atomic.Int32
	a := mockProvider(t, okHandler(&hitsA, "from-a"))
	b := mockProvider(t, errorHandler(&hitsB, 429, `{"error":{"message":"slow down"}}`,
		map[string]string{"Retry-After": "90"}))
	c := mockProvider(t, okHandler(&hitsC, "from-c")) // not in the chain
	pa := provider("a", a.URL, []string{"key-a"})
	pa.RPM = 1
	cfg := makeConfig(t,
		[]config.Provider{pa, provider("b", b.URL, []string{"key-b"}), provider("c", c.URL, []string{"key-c"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m", "b/m")}},
	)
	r := newTestRouter(cfg)
	fakeNow := time.Now()
	r.now = func() time.Time { return fakeNow }

	if rec := chat(t, r, chatBody("combo:x")); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200 (fills a's RPM window)", rec.Code)
	}
	// An unrelated provider outside the chain is cooling down for 1s; it must
	// not shrink this chain's Retry-After.
	cState := r.states.route("c", "m", "key-c")
	cState.mu.Lock()
	cState.cooldownUntil = fakeNow.Add(time.Second)
	cState.cooldownWhy = "rate_limit"
	cState.mu.Unlock()

	fakeNow = fakeNow.Add(30 * time.Second) // a's RPM slot frees in 30s
	rec := chat(t, r, chatBody("combo:x"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body)
	}
	// Chain waits: a local RPM 30s, b upstream 90s -> smallest is 30.
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q, want 30 (local RPM wait, chain only)", got)
	}
}

// --- (9) client disconnect must not poison cooldown --------------------------

func TestClientDisconnectDuringBodyReadDoesNotPoisonCooldown(t *testing.T) {
	entered := make(chan struct{}, 1)
	var hits atomic.Int32
	a := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) > 1 {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":1}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"choices":[`)
		w.(http.Flusher).Flush()
		// Give the router time to receive headers and block in the body
		// read, so the disconnect lands mid-body, not mid-connect.
		time.Sleep(150 * time.Millisecond)
		entered <- struct{}{}
		<-r.Context().Done()
	})
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	r := newTestRouter(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody("combo:x")))
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testRouterKey)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		r.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after client disconnect")
	}

	st := r.states.route("a", "m", "key-a")
	st.mu.Lock()
	consec, cooldown := st.consecFails, st.cooldownUntil
	st.mu.Unlock()
	if consec != 0 || !cooldown.IsZero() {
		t.Errorf("after disconnect: consecFails=%d cooldownUntil=%v, want 0 and zero", consec, cooldown)
	}
	// The route is immediately usable again.
	if rec := chat(t, r, chatBody("combo:x")); rec.Code != http.StatusOK {
		t.Fatalf("request after disconnect = %d, want 200; body = %s", rec.Code, rec.Body)
	}
}

// --- (14) bad request must not raise consecFails -----------------------------

func TestBadRequestDoesNotRaiseConsecFails(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, errorHandler(&hits, 400,
		`{"error":{"message":"messages is required","code":"invalid_request"}}`, nil))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}},
	)
	r := newTestRouter(cfg)
	if rec := chat(t, r, chatBody("combo:x")); rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	st := r.states.route("a", "m", "key-a")
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.consecFails != 0 {
		t.Errorf("consecFails = %d after bad request, want 0", st.consecFails)
	}
	if !st.cooldownUntil.IsZero() {
		t.Errorf("cooldown set after bad request: %v", st.cooldownUntil)
	}
}

// --- (10) prune stale state; unchanged disabled keys stay disabled -----------

func TestReloadPrunesStaleStateAndKeepsUnchangedDisabledKey(t *testing.T) {
	var hits atomic.Int32
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") == "Bearer dead-key" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":1}}`)
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(content string) {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	withB := fmt.Sprintf(`
auth: {router_keys: ["%s"], admin_key: "%s"}
providers:
  - {name: a, base_url: "%s/v1", api_keys: ["dead-key", "good-key"], models: [{id: m, alias: m-a}]}
  - {name: b, base_url: "%s/v1", api_keys: ["key-b"], models: [{id: m, alias: m-b}]}
combos: {"combo:x": {chain: ["a/m", "b/m"]}}
`, testRouterKey, testAdminKey, srv.URL, srv.URL)
	write(withB)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := New(cfg, path, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.rand01 = func() float64 { return 0.5 }

	// First request disables dead-key, succeeds on good-key.
	if rec := chat(t, r, chatBody("combo:x")); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d", rec.Code)
	}
	// Seed state for provider b so pruning has something to remove.
	_ = r.states.key("b", "key-b")
	_ = r.states.route("b", "m", "key-b")

	// Reload with provider b removed and a's keys unchanged.
	withoutB := fmt.Sprintf(`
auth: {router_keys: ["%s"], admin_key: "%s"}
providers:
  - {name: a, base_url: "%s/v1", api_keys: ["dead-key", "good-key"], models: [m]}
combos: {"combo:x": {chain: ["a/m"]}}
`, testRouterKey, testAdminKey, srv.URL)
	write(withoutB)
	if err := r.Reload(); err != nil {
		t.Fatal(err)
	}

	r.states.mu.Lock()
	for id := range r.states.keys {
		if strings.HasPrefix(id, "b\x00") {
			t.Errorf("stale key state for removed provider b kept: %q", id)
		}
	}
	for id := range r.states.routes {
		if strings.HasPrefix(id, "b\x00") {
			t.Errorf("stale route state for removed provider b kept: %q", id)
		}
	}
	r.states.mu.Unlock()

	// The unchanged dead key must stay disabled across the reload: the next
	// request succeeds in a single attempt instead of re-trying dead-key.
	rec := chat(t, r, chatBody("combo:x"))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Router-Attempts") != "1" {
		t.Errorf("after reload: status/attempts = %d/%q, want 200/1 (dead key still disabled)",
			rec.Code, rec.Header().Get("X-Router-Attempts"))
	}
}

// --- pre-publish review fixes -------------------------------------------------

// Retry-After with an absurd seconds value must be capped at 15 minutes
// before multiplying, not overflow time.Duration into a negative wait.
func TestRetryAfterHugeValueCappedNoOverflow(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := parseRetryAfter("9999999999", now); got != 15*time.Minute {
		t.Errorf("parseRetryAfter(9999999999) = %v, want 15m cap", got)
	}
	f := classifyHTTP(429, http.Header{"Retry-After": {"9999999999"}},
		[]byte(`{"error":{"message":"slow down"}}`), nil, 0, now, func() float64 { return 0.5 })
	if f.cooldown != 15*time.Minute || f.retryAfter != 15*time.Minute {
		t.Errorf("429 huge Retry-After: cooldown/retryAfter = %v/%v, want 15m/15m",
			f.cooldown, f.retryAfter)
	}
}

// Jitter must never push a capped cooldown past its cap: 429 stays within
// 15 minutes and transient failures within 5 minutes, as the README claims.
func TestBackoffJitterNeverExceedsCap(t *testing.T) {
	randHigh := func() float64 { return 0.999 }
	if got := backoff(60*time.Second, 15*time.Minute, 20, randHigh); got > 15*time.Minute {
		t.Errorf("backoff 429 = %v, want <= 15m", got)
	}
	if got := backoff(10*time.Second, 5*time.Minute, 20, randHigh); got > 5*time.Minute {
		t.Errorf("backoff transient = %v, want <= 5m", got)
	}
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	f := classifyHTTP(429, nil, []byte(`{"error":{"message":"slow down"}}`), nil, 20, now, randHigh)
	if f.cooldown > 15*time.Minute || f.retryAfter > 15*time.Minute {
		t.Errorf("429 cooldown/retryAfter = %v/%v, want both <= 15m", f.cooldown, f.retryAfter)
	}
	f = classifyHTTP(500, nil, []byte(`{"error":{"message":"boom"}}`), nil, 20, now, randHigh)
	if f.cooldown > 5*time.Minute {
		t.Errorf("500 cooldown = %v, want <= 5m", f.cooldown)
	}
}

// A client-supplied X-Request-Id is echoed and forwarded upstream, so it is
// only honored when short and from a safe charset; anything else is replaced
// with a generated id.
func TestClientRequestIDSanitized(t *testing.T) {
	var hits atomic.Int32
	a := mockProvider(t, okHandler(&hits, "ok"))
	cfg := makeConfig(t,
		[]config.Provider{provider("a", a.URL, []string{"key-a"})},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	r := newTestRouter(cfg)

	do := func(id string) string {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(chatBody("combo:x")))
		req.Header.Set("Authorization", "Bearer "+testRouterKey)
		if id != "" {
			req.Header.Set("X-Request-Id", id)
		}
		rec := httptest.NewRecorder()
		r.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
		}
		return rec.Header().Get("X-Request-Id")
	}

	if got := do("abc-123_X.y"); got != "abc-123_X.y" {
		t.Errorf("valid client id = %q, want preserved", got)
	}
	long := strings.Repeat("a", 200)
	if got := do(long); got == long || len(got) > 128 || got == "" {
		t.Errorf("overlong client id echoed as %q (len %d), want generated replacement", got, len(got))
	}
	for _, bad := range []string{"bad id", "a/b", "x\ty", "id;drop"} {
		got := do(bad)
		if got == bad || got == "" {
			t.Errorf("unsafe client id %q echoed as %q, want generated replacement", bad, got)
		}
		for _, c := range got {
			ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
				c == '.' || c == '_' || c == '-'
			if !ok {
				t.Errorf("generated id %q contains unsafe char %q", got, c)
			}
		}
	}
	if got := do(""); got == "" {
		t.Error("missing client id: response has no X-Request-Id")
	}
}

// A provider that sends a valid first stream event and then stalls must not
// hold the client connection and concurrency slot forever: the idle timeout
// ends the stream.
func TestStreamIdleTimeoutCutsStalledProvider(t *testing.T) {
	a := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		w.(http.Flusher).Flush()
		// Stall until the router gives up on us (or the test ends).
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	})
	pa := provider("a", a.URL, []string{"key-a"})
	pa.StreamIdleTimeoutSeconds = 1
	cfg := makeConfig(t,
		[]config.Provider{pa},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	r := newTestRouter(cfg)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- chat(t, r, `{"model":"combo:x","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	}()
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (first event was valid); body=%s", rec.Code, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), `"hi"`) {
			t.Errorf("body = %q, want first chunk delivered before cut", rec.Body)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("stalled stream was not cut within 6s despite 1s idle timeout")
	}
}

// A slow stream that keeps making progress must not be cut by the idle
// timeout, even when its total duration exceeds the idle limit.
func TestStreamSlowButProgressingNotCut(t *testing.T) {
	a := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 0; i < 6; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk-%d\"}}]}\n\n", i)
			flusher.Flush()
			time.Sleep(250 * time.Millisecond)
		}
		io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	})
	pa := provider("a", a.URL, []string{"key-a"})
	pa.StreamIdleTimeoutSeconds = 1 // total stream ~1.5s, gaps only 250ms
	cfg := makeConfig(t,
		[]config.Provider{pa},
		map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	r := newTestRouter(cfg)

	rec := chat(t, r, `{"model":"combo:x","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	for i := 0; i < 6; i++ {
		if !strings.Contains(rec.Body.String(), fmt.Sprintf("chunk-%d", i)) {
			t.Errorf("body missing chunk-%d; body = %q", i, rec.Body)
		}
	}
	if !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Errorf("body missing [DONE]; stream was cut early: %q", rec.Body)
	}
}
