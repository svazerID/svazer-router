package router

import (
	"sync"
	"time"
)

// requestLogCapacity bounds the in-memory recent-request ring. It is a
// visibility aid for the dashboard, not an audit store: nothing is
// persisted, and entries hold no prompt, response content, or key.
const requestLogCapacity = 100

// requestLogEntry is one finished chat request as shown in
// GET /admin/status recent_requests. Provider/UpstreamModel name the
// route that answered, or the last route tried when all failed.
type requestLogEntry struct {
	Timestamp     string `json:"timestamp"`
	RequestID     string `json:"request_id"`
	Model         string `json:"model"`
	Provider      string `json:"provider,omitempty"`
	UpstreamModel string `json:"upstream_model,omitempty"`
	Attempts      int    `json:"attempts"`
	Status        string `json:"status"` // "ok" or "error"
	StatusCode    int    `json:"status_code"`
	LatencyMs     int64  `json:"latency_ms"`
	Tokens        int64  `json:"tokens"`
	Stream        bool   `json:"stream"`
}

// requestLog is a fixed-capacity, thread-safe ring buffer, newest first
// on snapshot. Adding past capacity overwrites the oldest entry.
type requestLog struct {
	mu      sync.Mutex
	entries []requestLogEntry
	next    int
	full    bool
}

func newRequestLog(capacity int) *requestLog {
	if capacity < 1 {
		capacity = 1
	}
	return &requestLog{entries: make([]requestLogEntry, capacity)}
}

func (l *requestLog) add(entry requestLogEntry) {
	l.mu.Lock()
	l.entries[l.next] = entry
	l.next = (l.next + 1) % len(l.entries)
	if l.next == 0 {
		l.full = true
	}
	l.mu.Unlock()
}

// snapshot returns a copy, newest first. Never nil, so the JSON field
// renders as [] before the first request.
func (l *requestLog) snapshot() []requestLogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := l.next
	if l.full {
		count = len(l.entries)
	}
	out := make([]requestLogEntry, 0, count)
	for i := 0; i < count; i++ {
		idx := (l.next - 1 - i + len(l.entries)) % len(l.entries)
		out = append(out, l.entries[idx])
	}
	return out
}

// recordRequest appends one finished request to the ring. Only requests
// that passed auth, parsed, and resolved to a route are recorded;
// auth rejections, malformed bodies, and unknown models are not (they
// never reached routing and would flood the log with probe noise).
func (r *Router) recordRequest(requestID, model, provider, upstreamModel string, attempts, statusCode int, tokens int64, stream bool, started time.Time) {
	status := "ok"
	if statusCode < 200 || statusCode >= 300 {
		status = "error"
	}
	cfg := r.cfg.Load()
	_, isCombo := cfg.Combos[model]
	// Usage is keyed by the public model name (alias or bare id),
	// never provider/model.
	publicModel := upstreamModel
	if p := cfg.ProviderByName(provider); p != nil {
		if m := p.ModelOf(upstreamModel); m != nil {
			publicModel = m.PublicName()
		}
	}
	r.usage.add(r.now(), model, provider, publicModel, isCombo,
		status == "ok", tokens, time.Since(started).Milliseconds())
	r.reqLog.add(requestLogEntry{
		Timestamp:     r.now().UTC().Format(time.RFC3339),
		RequestID:     requestID,
		Model:         model,
		Provider:      provider,
		UpstreamModel: upstreamModel,
		Attempts:      attempts,
		Status:        status,
		StatusCode:    statusCode,
		LatencyMs:     time.Since(started).Milliseconds(),
		Tokens:        tokens,
		Stream:        stream,
	})
}
