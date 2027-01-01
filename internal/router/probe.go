package router

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

type probeKeyResult struct {
	Key        string `json:"key"` // masked, never the raw key
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code"`
	Error      string `json:"error,omitempty"`
}

type probeResult struct {
	OK         bool             `json:"ok"`
	StatusCode int              `json:"status_code"`
	CheckedAt  string           `json:"checked_at"`
	Error      string           `json:"error,omitempty"`
	Keys       []probeKeyResult `json:"keys,omitempty"`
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

// probeProvider checks every key of the provider, not just the first:
// a dead key is disabled/cooled per key while healthy keys keep the
// provider usable. Provider OK means at least one key answered 2xx.
func (r *Router) probeProvider(ctx context.Context, provider *config.Provider) {
	keys := provider.APIKeys
	if len(keys) == 0 {
		keys = []string{""}
	}
	result := probeResult{CheckedAt: r.now().UTC().Format(time.RFC3339)}
	anyOK := false
	for _, key := range keys {
		kr := r.probeKey(ctx, provider, key)
		result.Keys = append(result.Keys, kr)
		if kr.OK {
			anyOK = true
			ks := r.states.key(provider.Name, key)
			ks.mu.Lock()
			ks.disabled = false
			ks.mu.Unlock()
			for _, m := range provider.Models {
				rs := r.states.route(provider.Name, m.ID, key)
				rs.mu.Lock()
				rs.cooldownUntil = time.Time{}
				rs.consecFails = 0
				rs.mu.Unlock()
				r.noteAttemptSuccess(provider.Name, m.ID)
			}
			continue
		}
		result.StatusCode = kr.StatusCode
		result.Error = kr.Error
		if kr.StatusCode == 401 || kr.StatusCode == 403 || kr.StatusCode == 402 {
			ks := r.states.key(provider.Name, key)
			ks.mu.Lock()
			ks.disabled = true
			ks.mu.Unlock()
		}
		// Short cooldown: probes re-check soon. Alert threshold counts
		// consecutive probe failures per route like real attempts.
		for _, m := range provider.Models {
			rs := r.states.route(provider.Name, m.ID, key)
			rs.recordFailure(r.now(), time.Minute, "probe_failed", "health probe failed: "+kr.Error)
			rs.mu.Lock()
			consec := rs.consecFails
			rs.mu.Unlock()
			r.noteAttemptFailure(provider.Name, m.ID, "probe_failed", kr.Error, consec)
		}
	}
	result.OK = anyOK
	if anyOK {
		result.Error = ""
		if len(result.Keys) > 0 {
			for _, kr := range result.Keys {
				if kr.OK {
					result.StatusCode = kr.StatusCode
					break
				}
			}
		}
	}
	r.probes.mu.Lock()
	r.probes.m[provider.Name] = result
	r.probes.mu.Unlock()
}

func (r *Router) probeKey(ctx context.Context, provider *config.Provider, key string) probeKeyResult {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, provider.BaseURL+"/models", nil)
	if err != nil {
		return probeKeyResult{Key: maskedKey(key), Error: "connection failed"}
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
	kr := probeKeyResult{Key: maskedKey(key)}
	if err != nil {
		kr.Error = "connection failed"
		return kr
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	kr.StatusCode = resp.StatusCode
	kr.OK = resp.StatusCode >= 200 && resp.StatusCode < 300
	if !kr.OK {
		kr.Error = http.StatusText(resp.StatusCode)
	}
	return kr
}
