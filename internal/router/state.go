package router

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

// keyHash identifies an API key in state maps and logs without ever storing
// or printing the key itself.
func keyHash(key string) string {
	if key == "" {
		return "anonymous"
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// keyState tracks one provider API key across all models: whether it was
// disabled by a 401/403, how many requests are in flight, and the local
// requests-per-minute window used to stay under the provider's rate limit.
type keyState struct {
	mu        sync.Mutex
	disabled  bool
	inFlight  int
	window    []time.Time // request start times inside the last minute
	lastUsed  time.Time
	successes int64
	failures  int64
}

// routeKeyState tracks one provider/model route used with one key: cooldown
// after failures, health counters, latency EWMA and token totals.
type routeKeyState struct {
	mu            sync.Mutex
	cooldownUntil time.Time
	cooldownWhy   string // "rate_limit", "transient", "model_not_found", ...
	consecFails   int
	successes     int64
	failures      int64
	ewmaLatencyMs float64
	totalTokens   int64
	lastError     string
}

// healthScore ranks routes inside one priority tier: lower is healthier.
// Consecutive failures dominate; latency breaks ties.
func (s *routeKeyState) healthScore() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return float64(s.consecFails)*1000 + s.ewmaLatencyMs
}

func (s *routeKeyState) recordSuccess(latency time.Duration, tokens int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consecFails = 0
	s.successes++
	s.totalTokens += tokens
	ms := float64(latency.Milliseconds())
	if s.ewmaLatencyMs == 0 {
		s.ewmaLatencyMs = ms
	} else {
		s.ewmaLatencyMs = 0.8*s.ewmaLatencyMs + 0.2*ms
	}
}

func (s *routeKeyState) recordFailure(now time.Time, cooldown time.Duration, why, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consecFails++
	s.failures++
	s.lastError = message
	if cooldown > 0 {
		until := now.Add(cooldown)
		if until.After(s.cooldownUntil) {
			s.cooldownUntil = until
			s.cooldownWhy = why
		}
	}
}

// recordBadRequest counts a client-caused rejection (400/422) without
// penalizing the route: no consecutive-failure bump, no cooldown. The next
// well-formed request must not find a healthy route demoted by a bad one.
func (s *routeKeyState) recordBadRequest(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures++
	s.lastError = message
}

// stateStore owns all key and route state. It survives config reloads, so
// cooldowns and health history are kept for routes and keys that still exist
// in the new config.
type stateStore struct {
	mu     sync.Mutex
	keys   map[string]*keyState
	routes map[string]*routeKeyState
}

func newStateStore() *stateStore {
	return &stateStore{
		keys:   make(map[string]*keyState),
		routes: make(map[string]*routeKeyState),
	}
}

func (s *stateStore) key(provider, key string) *keyState {
	id := provider + "\x00" + keyHash(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.keys[id]
	if !ok {
		st = &keyState{}
		s.keys[id] = st
	}
	return st
}

func (s *stateStore) route(provider, model, key string) *routeKeyState {
	id := provider + "\x00" + model + "\x00" + keyHash(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.routes[id]
	if !ok {
		st = &routeKeyState{}
		s.routes[id] = st
	}
	return st
}

// prune drops key and route state for providers, models, and keys that are
// no longer in the config, so reloads cannot grow the maps forever. State
// for entries that still exist is untouched — in particular a key disabled
// by 401/403/402 stays disabled while its value is unchanged, while a
// changed key hashes to a fresh entry that starts enabled.
func (s *stateStore) prune(cfg *config.Config) {
	keepKeys := make(map[string]bool)
	keepRoutes := make(map[string]bool)
	for _, p := range cfg.Providers {
		for _, key := range p.APIKeys {
			keepKeys[p.Name+"\x00"+keyHash(key)] = true
			for _, m := range p.Models {
				keepRoutes[p.Name+"\x00"+m.ID+"\x00"+keyHash(key)] = true
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.keys {
		if !keepKeys[id] {
			delete(s.keys, id)
		}
	}
	for id := range s.routes {
		if !keepRoutes[id] {
			delete(s.routes, id)
		}
	}
}

// renameProvider moves key and route state (cooldown, disabled keys,
// health counters) from the old provider name to the new one, so a
// dashboard rename does not reset rate-limit protection.
func (s *stateStore) renameProvider(oldName, newName string) {
	if oldName == newName {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, st := range s.keys {
		if rest, ok := strings.CutPrefix(id, oldName+"\x00"); ok {
			delete(s.keys, id)
			s.keys[newName+"\x00"+rest] = st
		}
	}
	for id, st := range s.routes {
		if rest, ok := strings.CutPrefix(id, oldName+"\x00"); ok {
			delete(s.routes, id)
			s.routes[newName+"\x00"+rest] = st
		}
	}
}
