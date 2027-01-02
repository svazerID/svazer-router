// Package router implements the Svazer Router HTTP API: an OpenAI-compatible
// front door that routes chat completions through combo chains of upstream
// providers with automatic fallback, cooldowns and key rotation.
package router

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

// Router is the HTTP handler and routing engine. It is safe for concurrent
// use; the active config can be swapped atomically by Reload.
type Router struct {
	cfg        atomic.Pointer[config.Config]
	configPath string
	version    string
	states     *stateStore
	reqLog     *requestLog
	alerts     *alertState
	probes     *probeStore
	usage      *usageStore
	client     *http.Client
	logger     *slog.Logger
	startedAt  time.Time

	// Injectable for tests.
	now    func() time.Time
	rand01 func() float64

	rrMu   sync.Mutex
	rr     map[string]int
	pickMu sync.Mutex

	reloadMu sync.Mutex
}

// New builds a Router serving cfg. configPath is used for hot reloads and may
// be empty to disable reloading. A nil logger uses slog's default.
func New(cfg *config.Config, configPath, version string, logger *slog.Logger) *Router {
	if logger == nil {
		logger = slog.Default()
	}
	transport := &http.Transport{
		// Honor HTTP_PROXY/HTTPS_PROXY/NO_PROXY so the router works behind
		// an egress proxy exactly like other tools on the host.
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	r := &Router{
		configPath: configPath,
		version:    version,
		states:     newStateStore(),
		reqLog:     newRequestLog(requestLogCapacity),
		alerts:     newAlertState(),
		probes:     &probeStore{m: map[string]probeResult{}},
		usage:      newUsageStore(configPath),
		// No total client timeout: streaming responses may legitimately run
		// for minutes. Per-attempt timeouts are enforced with contexts.
		// Redirects are never followed: a 3xx from a provider is a failed
		// attempt (fallback), and custom provider headers must not leak to
		// whatever host a Location header points at.
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		logger:    logger,
		startedAt: time.Now(),
		now:       time.Now,
		rand01:    mathrand.Float64,
		rr:        make(map[string]int),
	}
	r.cfg.Store(cfg)
	return r
}

// Handler returns the HTTP routing table.
func (r *Router) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", r.handleLanding)
	mux.HandleFunc("GET /dashboard", r.handleDashboard)
	mux.HandleFunc("GET /docs", r.handleDocs)
	mux.HandleFunc("GET /landing", r.handleLandingRedirect)
	mux.HandleFunc("GET /favicon.svg", r.handleFavicon)
	mux.HandleFunc("GET /apple-touch-icon.png", r.handleAppleTouchIcon)
	mux.HandleFunc("GET /og.png", r.handleOGImage)
	mux.HandleFunc("GET /logo.jpg", r.handleLogo)
	mux.HandleFunc("GET /health", r.handleHealth)
	mux.HandleFunc("GET /v1/models", r.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", r.handleChat)
	mux.HandleFunc("POST /v1/embeddings", r.handleEmbeddings)
	mux.HandleFunc("POST /mcp", r.handleMCPHTTP)
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "MCP endpoint accepts POST only", "invalid_request_error", "method_not_allowed")
	})
	mux.HandleFunc("GET /admin/status", r.handleAdminStatus)
	mux.HandleFunc("POST /admin/reload", r.handleAdminReload)
	mux.HandleFunc("GET /admin/providers", r.handleAdminProviders)
	mux.HandleFunc("POST /admin/providers", r.handleAdminProviderCreate)
	mux.HandleFunc("POST /admin/providers/test", r.handleAdminProviderTest)
	mux.HandleFunc("PUT /admin/providers/{name}", r.handleAdminProviderUpdate)
	mux.HandleFunc("DELETE /admin/providers/{name}", r.handleAdminProviderDelete)
	mux.HandleFunc("GET /admin/combos", r.handleAdminCombos)
	mux.HandleFunc("POST /admin/combos", r.handleAdminComboCreate)
	mux.HandleFunc("PUT /admin/combos/{name}", r.handleAdminComboUpdate)
	mux.HandleFunc("DELETE /admin/combos/{name}", r.handleAdminComboDelete)
	mux.HandleFunc("GET /admin/usage", r.handleAdminUsage)
	mux.HandleFunc("GET /admin/alerts", r.handleAdminAlerts)
	mux.HandleFunc("PUT /admin/alerts", r.handleAdminAlertsUpdate)
	mux.HandleFunc("POST /admin/playground", r.handleAdminPlayground)
	mux.HandleFunc("GET /admin/keys", r.handleAdminKeys)
	mux.HandleFunc("POST /admin/keys", r.handleAdminKeyCreate)
	mux.HandleFunc("DELETE /admin/keys/{id}", r.handleAdminKeyDelete)
	mux.HandleFunc("PUT /admin/keys/{id}/budget", r.handleAdminKeyBudget)
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		writeError(w, http.StatusNotFound, "not found: "+req.URL.Path, "invalid_request_error", "not_found")
	})
	return mux
}

// Config returns the currently active config.
func (r *Router) Config() *config.Config { return r.cfg.Load() }

// LogGeneratedKeys prints keys generated on first run exactly once,
// with the keys-file path and a save warning. It is a no-op when the
// load generated nothing (config already had keys, or stored keys were
// read back), so restarts and reloads never re-print a secret. This is
// the one deliberate exception to "keys never reach the logs": the
// operator has no other way to learn a key the router just invented.
func LogGeneratedKeys(logger *slog.Logger, cfg *config.Config) {
	if cfg == nil || cfg.GeneratedKeys == nil {
		return
	}
	g := cfg.GeneratedKeys
	attrs := []any{"keys_file", g.Path}
	if g.AdminKey != "" {
		attrs = append(attrs, "admin_key", g.AdminKey)
	}
	if g.RouterKey != "" {
		attrs = append(attrs, "router_key", g.RouterKey)
	}
	logger.Warn("generated missing auth keys on first run; save them now — they are printed only this once and stored in the keys file (mode 0600), set auth.admin_key/auth.router_keys in the config to use your own instead", attrs...)
}

// Reload re-reads the .env file and the config file, validates the result
// fully, and only then swaps it in. A broken new config leaves the old one
// serving. Variables that came from .env are refreshed (real environment
// variables still win), so fixing a key in .env plus a reload is enough —
// no restart. Route/key state is preserved for entries that still exist and
// pruned for entries that were removed; a key disabled by 401/403/402 stays
// disabled while its value is unchanged, and a changed key starts fresh.
// Note: server.addr changes need a restart; everything else applies live.
func (r *Router) Reload() error {
	if r.configPath == "" {
		return fmt.Errorf("reload is disabled: no config path")
	}
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	if err := config.LoadDotEnv(r.configPath); err != nil {
		return fmt.Errorf("reload .env: %w", err)
	}
	cfg, err := config.Load(r.configPath)
	if err != nil {
		return err
	}
	old := r.cfg.Load()
	r.cfg.Store(cfg)
	r.states.prune(cfg)
	r.pruneRoundRobin(cfg)
	LogGeneratedKeys(r.logger, cfg)
	if old != nil && old.Server.Addr != cfg.Server.Addr {
		r.logger.Warn("server.addr changed in config; restart required to apply",
			"old", old.Server.Addr, "new", cfg.Server.Addr)
	}
	r.logger.Info("config reloaded", "providers", len(cfg.Providers), "combos", len(cfg.Combos))
	return nil
}

// WatchConfig polls the config file's and the .env file's modification times
// and reloads on change until ctx is cancelled, so fixing a key in .env
// alone is enough. Reload errors are logged and the previous config keeps
// serving.
func (r *Router) WatchConfig(ctx context.Context) {
	if r.configPath == "" {
		return
	}
	modTime := func(path string) time.Time {
		if info, err := os.Stat(path); err == nil {
			return info.ModTime()
		}
		return time.Time{}
	}
	lastConfigMod := modTime(r.configPath)
	lastDotEnvMod := modTime(config.DotEnvPath(r.configPath))
	lastOverlayMod := modTime(config.OverlayPath(r.configPath))
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			configMod := modTime(r.configPath)
			dotEnvMod := modTime(config.DotEnvPath(r.configPath))
			overlayMod := modTime(config.OverlayPath(r.configPath))
			if configMod.Equal(lastConfigMod) && dotEnvMod.Equal(lastDotEnvMod) && overlayMod.Equal(lastOverlayMod) {
				continue
			}
			lastConfigMod, lastDotEnvMod, lastOverlayMod = configMod, dotEnvMod, overlayMod
			if err := r.Reload(); err != nil {
				r.logger.Error("config reload failed; keeping previous config", "error", err.Error())
			}
		}
	}
}

// pruneRoundRobin drops rotation counters for combos that no longer exist.
func (r *Router) pruneRoundRobin(cfg *config.Config) {
	r.rrMu.Lock()
	defer r.rrMu.Unlock()
	for name := range r.rr {
		if _, ok := cfg.Combos[name]; !ok {
			delete(r.rr, name)
		}
	}
}

// --- helpers ---------------------------------------------------------------

// validClientRequestID reports whether a client-supplied X-Request-Id may
// be honored. The id is echoed to the client, forwarded upstream, and
// written to logs, so only a short token from a safe charset is accepted;
// anything else is replaced with a generated id.
func validClientRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError emits the OpenAI error envelope {error:{message,type,code}}.
func writeError(w http.ResponseWriter, status int, message, errType, code string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
		},
	})
}

func bearerToken(req *http.Request) string {
	auth := req.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(auth, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// keyMatches compares in constant time against every configured key.
func keyMatches(token string, keys []string) bool {
	if token == "" {
		return false
	}
	matched := false
	for _, k := range keys {
		if subtle.ConstantTimeCompare([]byte(token), []byte(k)) == 1 {
			matched = true
		}
	}
	return matched
}

// authorizeRouter checks the client-facing API key.
func (r *Router) authorizeRouter(w http.ResponseWriter, req *http.Request) bool {
	cfg := r.cfg.Load()
	if len(cfg.Auth.RouterKeys) == 0 && cfg.Auth.AllowNoAuth {
		return true
	}
	if keyMatches(bearerToken(req), cfg.Auth.RouterKeys) {
		return true
	}
	writeError(w, http.StatusUnauthorized, "invalid or missing API key", "invalid_request_error", "invalid_api_key")
	return false
}

// authorizeAdmin checks the admin key. A config loaded from disk always
// has one (generated on first run when unset); the empty case only
// remains for configs built in code, where admin endpoints answer 404
// so they cannot be probed.
func (r *Router) authorizeAdmin(w http.ResponseWriter, req *http.Request) bool {
	cfg := r.cfg.Load()
	if cfg.Auth.AdminKey == "" {
		writeError(w, http.StatusNotFound, "not found", "invalid_request_error", "not_found")
		return false
	}
	if keyMatches(bearerToken(req), []string{cfg.Auth.AdminKey}) {
		return true
	}
	writeError(w, http.StatusUnauthorized, "invalid or missing admin key", "invalid_request_error", "invalid_api_key")
	return false
}

// --- simple endpoints --------------------------------------------------------

func (r *Router) handleHealth(w http.ResponseWriter, req *http.Request) {
	cfg := r.cfg.Load()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           "ok",
		"version":          r.version,
		"config_loaded_at": cfg.LoadedAt.UTC().Format(time.RFC3339),
		"uptime_seconds":   int(time.Since(r.startedAt).Seconds()),
	})
}

func (r *Router) handleModels(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeRouter(w, req) {
		return
	}
	cfg := r.cfg.Load()
	type modelInfo struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := []modelInfo{}
	comboNames := make([]string, 0, len(cfg.Combos))
	for name := range cfg.Combos {
		comboNames = append(comboNames, name)
	}
	sort.Strings(comboNames)
	for _, name := range comboNames {
		data = append(data, modelInfo{ID: name, Object: "model", OwnedBy: "svazer-router"})
	}
	// Public names only: alias when set, otherwise the bare model id.
	// The provider name is never part of a model name.
	for _, p := range cfg.Providers {
		for _, m := range p.Models {
			data = append(data, modelInfo{ID: m.PublicName(), Object: "model", OwnedBy: p.Name})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (r *Router) handleAdminReload(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	if err := r.Reload(); err != nil {
		writeError(w, http.StatusBadRequest, "reload failed, previous config kept: "+err.Error(), "invalid_request_error", "reload_failed")
		return
	}
	cfg := r.cfg.Load()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           "reloaded",
		"config_loaded_at": cfg.LoadedAt.UTC().Format(time.RFC3339),
		"providers":        len(cfg.Providers),
		"combos":           len(cfg.Combos),
	})
}

func (r *Router) handleAdminStatus(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	cfg := r.cfg.Load()
	now := r.now()

	type keyInfo struct {
		Index     int   `json:"index"`
		Disabled  bool  `json:"disabled"`
		InFlight  int   `json:"in_flight"`
		RPMWindow int   `json:"rpm_window"`
		Successes int64 `json:"successes"`
		Failures  int64 `json:"failures"`
	}
	type routeInfo struct {
		Model                    string  `json:"model"`
		CooldownRemainingSeconds float64 `json:"cooldown_remaining_seconds"`
		ConsecutiveFailures      int     `json:"consecutive_failures"`
		Successes                int64   `json:"successes"`
		Failures                 int64   `json:"failures"`
		EWMALatencyMs            float64 `json:"ewma_latency_ms"`
		TotalTokens              int64   `json:"total_tokens"`
		LastError                string  `json:"last_error,omitempty"`
	}
	type providerInfo struct {
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
		// Local per-key limits from config; 0 means unlimited. The
		// dashboard reads key usage against these as a quota.
		RPMLimit         int         `json:"rpm_limit"`
		ConcurrencyLimit int         `json:"concurrency_limit"`
		Keys             []keyInfo   `json:"keys"`
		Routes           []routeInfo `json:"routes"`
	}

	providers := []providerInfo{}
	for _, p := range cfg.Providers {
		pi := providerInfo{Name: p.Name, BaseURL: p.BaseURL, RPMLimit: p.RPM, ConcurrencyLimit: p.MaxConcurrent}
		for i, key := range p.APIKeys {
			st := r.states.key(p.Name, key)
			st.mu.Lock()
			pi.Keys = append(pi.Keys, keyInfo{
				Index: i, Disabled: st.disabled, InFlight: st.inFlight,
				RPMWindow: len(st.window), Successes: st.successes, Failures: st.failures,
			})
			st.mu.Unlock()
		}
		for _, m := range p.Models {
			ri := routeInfo{Model: m.ID, CooldownRemainingSeconds: -1}
			for _, key := range p.APIKeys {
				st := r.states.route(p.Name, m.ID, key)
				st.mu.Lock()
				remaining := st.cooldownUntil.Sub(now).Seconds()
				if remaining < 0 {
					remaining = 0
				}
				// The route is available as soon as one key is out of
				// cooldown, so report the smallest remaining wait.
				if ri.CooldownRemainingSeconds < 0 || remaining < ri.CooldownRemainingSeconds {
					ri.CooldownRemainingSeconds = remaining
				}
				if st.consecFails > ri.ConsecutiveFailures {
					ri.ConsecutiveFailures = st.consecFails
				}
				ri.Successes += st.successes
				ri.Failures += st.failures
				ri.TotalTokens += st.totalTokens
				if st.ewmaLatencyMs > 0 && (ri.EWMALatencyMs == 0 || st.ewmaLatencyMs < ri.EWMALatencyMs) {
					ri.EWMALatencyMs = st.ewmaLatencyMs
				}
				if st.lastError != "" {
					ri.LastError = st.lastError
				}
				st.mu.Unlock()
			}
			if ri.CooldownRemainingSeconds < 0 {
				ri.CooldownRemainingSeconds = 0
			}
			pi.Routes = append(pi.Routes, ri)
		}
		providers = append(providers, pi)
	}

	combos := map[string]any{}
	for name, combo := range cfg.Combos {
		chain := make([]string, len(combo.Chain))
		for i, e := range combo.Chain {
			chain[i] = e.Route
		}
		combos[name] = map[string]any{"strategy": combo.Strategy, "chain": chain}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":          r.version,
		"config_loaded_at": cfg.LoadedAt.UTC().Format(time.RFC3339),
		"uptime_seconds":   int(time.Since(r.startedAt).Seconds()),
		"providers":        providers,
		"combos":           combos,
		"recent_requests":  r.reqLog.snapshot(),
	})
}

// --- ordering ----------------------------------------------------------------

// routeScore is the best (lowest) health score across a route's keys.
func (r *Router) routeScore(cfg *config.Config, e config.ChainEntry) float64 {
	p := cfg.ProviderByName(e.Provider)
	if p == nil {
		return math.MaxFloat64
	}
	best := math.MaxFloat64
	for _, key := range p.APIKeys {
		if score := r.states.route(e.Provider, e.Model, key).healthScore(); score < best {
			best = score
		}
	}
	return best
}

// orderEntries decides the attempt order for one request.
//
//   - priority: chain order; entries sharing a priority are sorted by health.
//   - round_robin: chain order rotated by one position per request, which
//     spreads load (and rate-limit pressure) across the chain.
//   - weighted: random order weighted by entry/provider weight, without
//     repetition, so heavier routes are tried first more often.
func (r *Router) orderEntries(cfg *config.Config, comboName, strategy string, chain []config.ChainEntry) []config.ChainEntry {
	entries := make([]config.ChainEntry, len(chain))
	copy(entries, chain)

	switch strategy {
	case "round_robin":
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].Priority < entries[j].Priority })
		if len(entries) > 1 {
			r.rrMu.Lock()
			start := r.rr[comboName] % len(entries)
			r.rr[comboName]++
			r.rrMu.Unlock()
			rotated := make([]config.ChainEntry, 0, len(entries))
			rotated = append(rotated, entries[start:]...)
			rotated = append(rotated, entries[:start]...)
			entries = rotated
		}
	case "weighted":
		type scored struct {
			entry config.ChainEntry
			key   float64
		}
		scoredEntries := make([]scored, len(entries))
		for i, e := range entries {
			weight := e.Weight
			if weight == 0 {
				if p := cfg.ProviderByName(e.Provider); p != nil {
					weight = p.Weight
				}
			}
			if weight == 0 {
				weight = 1
			}
			// Exponential race: smaller key wins, probability proportional
			// to weight. Zero-weight entries sort last via +Inf.
			key := math.Inf(1)
			if e.Weight > 0 || weight > 0 {
				u := r.rand01()
				if u >= 1 {
					u = 0.999999
				}
				key = -math.Log(1-u) / weight
			}
			scoredEntries[i] = scored{entry: e, key: key}
		}
		sort.SliceStable(scoredEntries, func(i, j int) bool { return scoredEntries[i].key < scoredEntries[j].key })
		for i := range scoredEntries {
			entries[i] = scoredEntries[i].entry
		}
	default: // priority
		scores := make(map[string]float64, len(entries))
		for _, e := range entries {
			scores[e.Route] = r.routeScore(cfg, e)
		}
		sort.SliceStable(entries, func(i, j int) bool {
			if entries[i].Priority != entries[j].Priority {
				return entries[i].Priority < entries[j].Priority
			}
			return scores[entries[i].Route] < scores[entries[j].Route]
		})
	}
	return entries
}
