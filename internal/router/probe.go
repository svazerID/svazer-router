package router

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

type probeResult struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code"`
	CheckedAt  string `json:"checked_at"`
	Error      string `json:"error,omitempty"`
}

type probeStore struct {
	mu sync.Mutex
	m  map[string]probeResult
}

func (r *Router) probeStatus(provider string) probeResult {
	r.probes.mu.Lock()
	defer r.probes.mu.Unlock()
	return r.probes.m[provider]
}

// StartProbes runs scheduled provider health probes until ctx ends.
// Interval comes from server.health_probe_seconds (0 = off, the default,
// so a fresh install never spends provider quota unasked).
func (r *Router) StartProbes(ctx context.Context) {
	secs := r.cfg.Load().Server.HealthProbeSeconds
	if secs <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Duration(secs) * time.Second)
		defer ticker.Stop()
		r.probeOnce(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.probeOnce(ctx)
			}
		}
	}()
}

func (r *Router) probeOnce(ctx context.Context) {
	cfg := r.cfg.Load()
	for i := range cfg.Providers {
		r.probeProvider(ctx, &cfg.Providers[i])
	}
}

func (r *Router) probeProvider(ctx context.Context, provider *config.Provider) {
	key := ""
	if len(provider.APIKeys) > 0 {
		key = provider.APIKeys[0]
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, provider.BaseURL+"/models", nil)
	if err != nil {
		return
	}
	for name, value := range provider.Headers {
		req.Header.Set(name, value)
	}
	switch provider.Type {
	case "anthropic":
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
	case "gemini":
		req.Header.Set("x-goog-api-key", key)
	default:
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	resp, err := r.client.Do(req)
	result := probeResult{CheckedAt: r.now().UTC().Format(time.RFC3339)}
	if err != nil {
		result.Error = "connection failed"
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		result.StatusCode = resp.StatusCode
		result.OK = resp.StatusCode >= 200 && resp.StatusCode < 300
		if !result.OK {
			result.Error = http.StatusText(resp.StatusCode)
		}
	}
	r.probes.mu.Lock()
	r.probes.m[provider.Name] = result
	r.probes.mu.Unlock()
	if result.OK {
		for _, m := range provider.Models {
			rs := r.states.route(provider.Name, m.ID, key)
			rs.mu.Lock()
			rs.cooldownUntil = time.Time{}
			rs.consecFails = 0
			rs.mu.Unlock()
		}
		r.noteAttemptSuccess(provider.Name, "")
		return
	}
	// A failing probe cools every route of the provider briefly so the
	// dashboard and routing agree the provider is sick before a real
	// request has to discover it. Short cooldown: probes re-check soon.
	for _, m := range provider.Models {
		rs := r.states.route(provider.Name, m.ID, key)
		rs.recordFailure(r.now(), time.Minute, "probe_failed", "health probe failed: "+result.Error)
	}
	r.noteAttemptFailure(provider.Name, "", "probe_failed", result.Error, 99)
}
