package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

const (
	// Upstream non-streaming bodies are capped so a broken provider cannot
	// exhaust memory.
	maxUpstreamBody = 64 << 20
	// Error bodies only need enough room for the message.
	maxErrorBody = 1 << 20
	// Streaming: buffer at most this much while checking the first SSE event.
	maxFirstEventBuffer = 64 << 10
)

// attemptRecord is one entry in the failure summary returned to clients. It
// never contains keys or prompt content.
type attemptRecord struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Status   int    `json:"status,omitempty"`
	Reason   string `json:"reason"`
	Message  string `json:"message,omitempty"`

	// wait is how long until this route could succeed again, when known
	// (upstream Retry-After, local RPM window, cooldown). It feeds the
	// all-rate-limited Retry-After and is not serialized.
	wait time.Duration `json:"-"`
}

// chatRequest is the parsed view of a client request. The original JSON is
// kept as raw fields so unknown parameters pass through untouched; only the
// model field is rewritten per attempt.
type chatRequest struct {
	model  string
	stream bool
	needs  map[string]bool // capabilities the request requires
	fields map[string]json.RawMessage
}

func parseChatRequest(body []byte) (*chatRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("request body is not valid JSON")
	}
	req := &chatRequest{fields: fields, needs: map[string]bool{}}
	if raw, ok := fields["model"]; ok {
		_ = json.Unmarshal(raw, &req.model)
	}
	if req.model == "" {
		return nil, fmt.Errorf("model is required")
	}
	if raw, ok := fields["stream"]; ok {
		_ = json.Unmarshal(raw, &req.stream)
	}
	if raw, ok := fields["tools"]; ok && string(raw) != "null" && string(raw) != "[]" {
		req.needs["tools"] = true
	}
	if raw, ok := fields["response_format"]; ok && string(raw) != "null" {
		var rf struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &rf); err == nil && rf.Type != "" && rf.Type != "text" {
			req.needs["json"] = true
		}
	}
	if raw, ok := fields["messages"]; ok && messagesNeedVision(raw) {
		req.needs["vision"] = true
	}
	return req, nil
}

// messagesNeedVision scans message content parts for image inputs.
func messagesNeedVision(raw json.RawMessage) bool {
	var messages []struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &messages); err != nil {
		return false
	}
	for _, m := range messages {
		var parts []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			continue // plain string content
		}
		for _, part := range parts {
			if part.Type == "image_url" || part.Type == "image" || part.Type == "input_image" {
				return true
			}
		}
	}
	return false
}

// bodyForModel renders the request body with the upstream model id swapped in.
func (req *chatRequest) bodyForModel(model string) ([]byte, error) {
	fields := make(map[string]json.RawMessage, len(req.fields))
	for k, v := range req.fields {
		fields[k] = v
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	fields["model"] = encoded
	return json.Marshal(fields)
}

func (r *Router) handleChat(w http.ResponseWriter, httpReq *http.Request) {
	started := time.Now()
	cfg := r.cfg.Load()
	requestID := httpReq.Header.Get("X-Request-Id")
	if !validClientRequestID(requestID) {
		requestID = newRequestID()
	}
	w.Header().Set("X-Request-Id", requestID)

	if !r.authorizeRouter(w, httpReq) {
		return
	}
	clientKey := bearerToken(httpReq)
	httpReq = httpReq.WithContext(context.WithValue(httpReq.Context(), clientKeyCtx{}, clientKey))
	maxBody := int64(cfg.Server.MaxBodyMB) << 20
	body, err := io.ReadAll(io.LimitReader(httpReq.Body, maxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body", "invalid_request_error", "bad_request")
		return
	}
	if int64(len(body)) > maxBody {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("request body exceeds %d MB limit", cfg.Server.MaxBodyMB),
			"invalid_request_error", "request_too_large")
		return
	}
	chatReq, err := parseChatRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "bad_request")
		return
	}
	reservation, ok := r.reserveBudget(w, clientKey, estimateChatTokens(chatReq))
	if !ok {
		return
	}
	defer reservation.release()
	httpReq = httpReq.WithContext(context.WithValue(httpReq.Context(), budgetReservationCtx{}, reservation))
	r.serveChat(w, httpReq, chatReq, requestID, started)
}

// serveChat runs one parsed chat request through routing and fallback,
// writing the OpenAI-shaped response. handleChat (client key) and the
// admin playground share it, so both get identical fallback behavior.
func (r *Router) serveChat(w http.ResponseWriter, httpReq *http.Request, chatReq *chatRequest, requestID string, started time.Time) {
	cfg := r.cfg.Load()
	entries, strategy, comboName, found := resolveRoutes(cfg, chatReq.model)
	if !found {
		writeError(w, http.StatusNotFound,
			fmt.Sprintf("model %q not found: use a combo name or provider/model from /v1/models", chatReq.model),
			"invalid_request_error", "model_not_found")
		return
	}
	ordered := r.orderEntries(cfg, comboName, strategy, entries)

	var records []attemptRecord
	attempts := 0
	lastProvider, lastModel := "", ""
	for _, entry := range ordered {
		lastProvider, lastModel = entry.Provider, entry.Model
		provider := cfg.ProviderByName(entry.Provider)
		model := provider.ModelOf(entry.Model)

		// Capability filter: a model that declares capabilities but lacks a
		// required one is skipped. Undeclared means unknown, so it is tried.
		if missing := missingCapability(model, chatReq.needs); missing != "" {
			records = append(records, attemptRecord{
				Provider: entry.Provider, Model: entry.Model,
				Reason:  "capability",
				Message: fmt.Sprintf("model does not declare %q capability", missing),
			})
			continue
		}

		triedKeys := map[string]bool{}
		entryAttempted := false
		for {
			key, ks, rs, skip := r.pickKey(provider, entry, triedKeys)
			if skip != nil {
				if !entryAttempted {
					records = append(records, *skip)
				}
				break
			}
			triedKeys[keyHash(key)] = true
			entryAttempted = true
			attempts++

			outcome := r.doAttempt(httpReq.Context(), w, chatReq, provider, entry, key, requestID, attempts)
			r.releaseKey(ks)

			if outcome.aborted {
				// Client went away mid-request; nothing useful to send.
				r.recordRequest(requestID, chatReq.model, entry.Provider, entry.Model, attempts, 499, outcome.tokens, chatReq.stream, started)
				r.logger.Info("request aborted by client",
					"request_id", requestID, "model", chatReq.model,
					"provider", entry.Provider, "upstream_model", entry.Model,
					"attempts", attempts, "latency_ms", time.Since(started).Milliseconds())
				return
			}
			if outcome.fail == nil {
				rs.recordSuccess(outcome.latency, outcome.tokens)
				if res, _ := httpReq.Context().Value(budgetReservationCtx{}).(*budgetReservation); res != nil {
					res.settle(r.now(), outcome.tokens)
				} else if ck, _ := httpReq.Context().Value(clientKeyCtx{}).(string); ck != "" {
					r.usage.addClientTokens(r.now(), ck, outcome.tokens)
				}
				r.noteAttemptSuccess(entry.Provider, entry.Model)
				ks.mu.Lock()
				ks.successes++
				ks.mu.Unlock()
				r.recordRequest(requestID, chatReq.model, entry.Provider, entry.Model, attempts, http.StatusOK, outcome.tokens, chatReq.stream, started)
				r.logger.Info("request completed",
					"request_id", requestID, "model", chatReq.model,
					"provider", entry.Provider, "upstream_model", entry.Model,
					"status", http.StatusOK, "attempts", attempts,
					"tokens", outcome.tokens,
					"latency_ms", time.Since(started).Milliseconds())
				return
			}

			fail := outcome.fail
			if fail.reason == "bad_request" {
				rs.recordBadRequest(fail.message)
			} else {
				rs.recordFailure(r.now(), fail.cooldown, fail.reason, fail.message)
				r.noteAttemptFailure(entry.Provider, entry.Model, fail.reason, fail.message, r.consecFails(provider, entry, key))
			}
			ks.mu.Lock()
			ks.failures++
			if fail.disableKey {
				ks.disabled = true
			}
			ks.mu.Unlock()
			r.logger.Warn("upstream attempt failed",
				"request_id", requestID, "model", chatReq.model,
				"provider", entry.Provider, "upstream_model", entry.Model,
				"status", fail.status, "reason", fail.reason,
				"attempt", attempts, "latency_ms", outcome.latency.Milliseconds())
			wait := fail.retryAfter
			if wait == 0 {
				wait = fail.cooldown
			}
			records = append(records, attemptRecord{
				Provider: entry.Provider, Model: entry.Model,
				Status: fail.status, Reason: fail.reason, Message: fail.message,
				wait: wait,
			})

			if !fail.fallback {
				// The request itself is bad; other providers would reject
				// it too. Return the provider's error as-is.
				w.Header().Set("X-Router-Provider", entry.Provider)
				w.Header().Set("X-Router-Model", entry.Model)
				w.Header().Set("X-Router-Attempts", fmt.Sprint(attempts))
				code := fail.code
				if code == "" {
					code = "bad_request"
				}
				r.recordRequest(requestID, chatReq.model, entry.Provider, entry.Model, attempts, fail.status, 0, chatReq.stream, started)
				writeError(w, fail.status, fail.message, "invalid_request_error", code)
				return
			}
			// Key-specific failures (dead key, per-key rate limit) may
			// succeed with another key of the same provider. Route-level
			// failures move straight to the next chain entry.
			if fail.reason != "auth" && fail.reason != "rate_limit" {
				break
			}
		}
	}

	status := r.writeAllFailed(w, chatReq, records, attempts, started, requestID)
	r.recordRequest(requestID, chatReq.model, lastProvider, lastModel, attempts, status, 0, chatReq.stream, started)
}

// resolveRoutes maps a requested model to chain entries: a combo name, a
// public model name (alias or bare id), or a legacy provider/model route
// (accepted for backward compatibility, never listed).
func resolveRoutes(cfg *config.Config, model string) (entries []config.ChainEntry, strategy, comboName string, found bool) {
	if combo, ok := cfg.Combos[model]; ok {
		return combo.Chain, combo.Strategy, model, true
	}
	if providerName, modelID, ok := cfg.PublicRoute(model); ok {
		return []config.ChainEntry{{Route: providerName + "/" + modelID, Provider: providerName, Model: modelID}}, "priority", "", true
	}
	providerName, modelID, ok := strings.Cut(model, "/")
	if !ok {
		return nil, "", "", false
	}
	p := cfg.ProviderByName(providerName)
	if p == nil || p.ModelOf(modelID) == nil {
		return nil, "", "", false
	}
	return []config.ChainEntry{{Route: model, Provider: providerName, Model: modelID}}, "priority", "", true
}

func missingCapability(model *config.Model, needs map[string]bool) string {
	if model == nil || len(model.Capabilities) == 0 {
		return ""
	}
	for _, capability := range []string{"vision", "tools", "json"} {
		if needs[capability] && !model.HasCapability(capability) {
			return capability
		}
	}
	return ""
}

// pickKey chooses and reserves a usable key for a route. A key is usable when
// it is not disabled, its route is out of cooldown, and local RPM/concurrency
// limits have room. Among usable keys the least busy, then longest idle, wins.
// When none is usable it returns a skip record explaining why, so the caller
// can move to the next route instead of queueing.
func (r *Router) pickKey(provider *config.Provider, entry config.ChainEntry, tried map[string]bool) (string, *keyState, *routeKeyState, *attemptRecord) {
	// Selection and reservation must be atomic, otherwise two concurrent
	// requests could both pass the RPM/concurrency checks on the same key.
	r.pickMu.Lock()
	defer r.pickMu.Unlock()
	now := r.now()
	var bestKey string
	var bestKS *keyState
	var bestRS *routeKeyState

	sawDisabled, sawCooldown, sawRateLimit, sawConcurrency := false, false, false, false
	var earliestWait time.Duration

	for _, key := range provider.APIKeys {
		if tried[keyHash(key)] {
			continue
		}
		ks := r.states.key(provider.Name, key)
		rs := r.states.route(provider.Name, entry.Model, key)

		rs.mu.Lock()
		cooldownUntil, cooldownWhy := rs.cooldownUntil, rs.cooldownWhy
		rs.mu.Unlock()
		if now.Before(cooldownUntil) {
			sawCooldown = true
			if cooldownWhy == "rate_limit" {
				sawRateLimit = true
			}
			if wait := cooldownUntil.Sub(now); earliestWait == 0 || wait < earliestWait {
				earliestWait = wait
			}
			continue
		}

		ks.mu.Lock()
		// Prune the RPM window.
		cutoff := now.Add(-time.Minute)
		kept := ks.window[:0]
		for _, t := range ks.window {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		ks.window = kept
		switch {
		case ks.disabled:
			sawDisabled = true
			ks.mu.Unlock()
			continue
		case provider.RPM > 0 && len(ks.window) >= provider.RPM:
			sawRateLimit = true
			if len(ks.window) > 0 {
				if wait := ks.window[0].Add(time.Minute).Sub(now); wait > 0 && (earliestWait == 0 || wait < earliestWait) {
					earliestWait = wait
				}
			}
			ks.mu.Unlock()
			continue
		case provider.MaxConcurrent > 0 && ks.inFlight >= provider.MaxConcurrent:
			sawConcurrency = true
			ks.mu.Unlock()
			continue
		}
		// Candidate: compare with the current best without reserving yet.
		better := bestKS == nil
		if !better {
			bestKS.mu.Lock()
			better = ks.inFlight < bestKS.inFlight ||
				(ks.inFlight == bestKS.inFlight && ks.lastUsed.Before(bestKS.lastUsed))
			bestKS.mu.Unlock()
		}
		ks.mu.Unlock()
		if better {
			bestKey, bestKS, bestRS = key, ks, rs
		}
	}

	if bestKS == nil {
		reason, message := "unavailable", "no usable API key for this route"
		switch {
		case sawRateLimit:
			reason, message = "rate_limit", "route is rate limited or cooling down after HTTP 429"
		case sawCooldown:
			reason, message = "cooldown", "route is cooling down after recent failures"
		case sawConcurrency:
			reason, message = "concurrency", "local max_concurrent limit reached"
		case sawDisabled:
			reason, message = "auth", "all API keys disabled after HTTP 401/403/402; fix keys and reload"
		}
		return "", nil, nil, &attemptRecord{
			Provider: entry.Provider, Model: entry.Model,
			Reason: reason, Message: message, wait: earliestWait,
		}
	}

	// Reserve the chosen key.
	bestKS.mu.Lock()
	bestKS.inFlight++
	bestKS.window = append(bestKS.window, now)
	bestKS.lastUsed = now
	bestKS.mu.Unlock()
	return bestKey, bestKS, bestRS, nil
}

func (r *Router) releaseKey(ks *keyState) {
	ks.mu.Lock()
	if ks.inFlight > 0 {
		ks.inFlight--
	}
	ks.mu.Unlock()
}

// writeAllFailed reports that every route failed or was skipped. When every
// failure was rate limiting, the client gets 429 with the smallest known
// Retry-After; otherwise 502. The body summarizes each attempt.
func (r *Router) writeAllFailed(w http.ResponseWriter, chatReq *chatRequest, records []attemptRecord, attempts int, started time.Time, requestID string) int {
	allRateLimited := len(records) > 0
	allCapability := attempts == 0 && len(records) > 0
	var summary []string
	for _, rec := range records {
		if rec.Reason != "rate_limit" {
			allRateLimited = false
		}
		if rec.Reason != "capability" {
			allCapability = false
		}
		summary = append(summary, fmt.Sprintf("%s/%s: %s", rec.Provider, rec.Model, rec.Reason))
	}
	message := "all routes failed (" + strings.Join(summary, "; ") + ")"

	status, errType, code := http.StatusBadGateway, "api_error", "all_routes_failed"
	if allRateLimited {
		status, errType, code = http.StatusTooManyRequests, "rate_limit_error", "rate_limited"
		// Smallest known wait among this request's own chain attempts
		// (upstream Retry-After, local RPM window, cooldown). Providers
		// outside the chain never influence this value.
		var wait time.Duration
		for _, rec := range records {
			if rec.wait > 0 && (wait == 0 || rec.wait < wait) {
				wait = rec.wait
			}
		}
		if wait > 0 {
			seconds := int(math.Ceil(wait.Seconds()))
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", fmt.Sprint(seconds))
		}
	}
	if allCapability {
		status, errType, code = http.StatusBadRequest, "invalid_request_error", "no_capable_model"
		message = "no model in this combo declares the capabilities this request needs (" + strings.Join(summary, "; ") + ")"
	}
	w.Header().Set("X-Router-Attempts", fmt.Sprint(attempts))
	r.logger.Warn("all routes failed",
		"request_id", requestID, "model", chatReq.model, "status", status,
		"attempts", attempts, "latency_ms", time.Since(started).Milliseconds())
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message":  message,
			"type":     errType,
			"code":     code,
			"attempts": records,
		},
	})
	return status
}

// --- upstream attempt --------------------------------------------------------

type attemptOutcome struct {
	fail    *failure      // nil on success
	aborted bool          // client disconnected; response not (fully) written
	latency time.Duration // total for non-stream, time-to-first-event for stream
	tokens  int64
}

// doAttempt performs one upstream call. On success it writes the response to
// w itself (streaming requires it) and returns fail == nil.
func (r *Router) doAttempt(ctx context.Context, w http.ResponseWriter, chatReq *chatRequest, provider *config.Provider, entry config.ChainEntry, key, requestID string, attemptNo int) attemptOutcome {
	started := time.Now()
	secrets := append([]string{key}, provider.APIKeys...)
	consec := r.consecFails(provider, entry, key)

	native := provider.Type == "anthropic" || provider.Type == "gemini"
	var body []byte
	var err error
	endpoint := provider.BaseURL + "/chat/completions"
	var nativeHeaders map[string]string
	if native {
		endpoint, body, nativeHeaders, err = nativeRequest(provider, entry, chatReq, key)
	} else {
		body, err = chatReq.bodyForModel(entry.Model)
	}
	if err != nil {
		f := classifyInvalidResponse("could not encode upstream request", consec, r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}

	timeout := time.Duration(provider.TimeoutSeconds) * time.Second
	attemptCtx, cancel := context.WithCancel(ctx)
	var timer *time.Timer
	if chatReq.stream {
		// Only time-to-first-event is bounded; a healthy stream may run long.
		timer = time.AfterFunc(timeout, cancel)
	} else {
		attemptCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	if timer != nil {
		defer timer.Stop()
	}

	upstreamReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost,
		endpoint, bytes.NewReader(body))
	if err != nil {
		f := classifyNetwork(err, consec, r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}
	for name, value := range provider.Headers {
		upstreamReq.Header.Set(name, value)
	}
	upstreamReq.Header.Set("Content-Type", "application/json")
	if chatReq.stream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	} else {
		upstreamReq.Header.Set("Accept", "application/json")
	}
	if native {
		for name, value := range nativeHeaders {
			if value != "" {
				upstreamReq.Header.Set(name, value)
			}
		}
	} else if key != "" {
		upstreamReq.Header.Set("Authorization", "Bearer "+key)
	}
	upstreamReq.Header.Set("X-Request-Id", requestID)

	resp, err := r.client.Do(upstreamReq)
	if err != nil {
		if ctx.Err() != nil {
			return attemptOutcome{aborted: true, latency: time.Since(started)}
		}
		f := classifyNetwork(err, consec, r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		if ctx.Err() != nil {
			return attemptOutcome{aborted: true, latency: time.Since(started)}
		}
		f := classifyHTTP(resp.StatusCode, resp.Header, errBody, secrets,
			consec, r.now(), r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}

	if chatReq.stream {
		if native {
			if timer != nil {
				timer.Stop()
			}
			return r.nativeStream(ctx, w, resp, provider, entry, secrets, attemptNo, started, consec, cancel)
		}
		return r.streamResponse(ctx, w, resp, provider, entry, secrets, attemptNo, started, timer, cancel, consec)
	}
	if native {
		return r.nativeBuffered(ctx, w, resp, provider, entry, secrets, attemptNo, started, consec)
	}
	return r.bufferedResponse(ctx, w, resp, provider, entry, secrets, attemptNo, started, consec)
}

func (r *Router) consecFails(provider *config.Provider, entry config.ChainEntry, key string) int {
	st := r.states.route(provider.Name, entry.Model, key)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.consecFails
}

// usageTokens extracts total tokens from a usage object.
func usageTokens(raw json.RawMessage) int64 {
	var usage struct {
		TotalTokens      int64 `json:"total_tokens"`
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	}
	if err := json.Unmarshal(raw, &usage); err != nil {
		return 0
	}
	if usage.TotalTokens > 0 {
		return usage.TotalTokens
	}
	return usage.PromptTokens + usage.CompletionTokens
}

// bufferedResponse validates and forwards a non-streaming 2xx reply. A 200
// carrying an error envelope, broken JSON, or no choices counts as failure so
// the chain can fall back instead of poisoning the client.
func (r *Router) bufferedResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, provider *config.Provider, entry config.ChainEntry, secrets []string, attemptNo int, started time.Time, consec int) attemptOutcome {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	latency := time.Since(started)
	if err != nil {
		if ctx.Err() != nil {
			// The client went away mid-body; that says nothing about the
			// provider's health, so it must not poison the cooldown.
			return attemptOutcome{aborted: true, latency: latency}
		}
		f := classifyNetwork(err, consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}
	if ctx.Err() != nil {
		return attemptOutcome{aborted: true, latency: latency}
	}
	if int64(len(body)) > maxUpstreamBody {
		f := classifyInvalidResponse("upstream response too large", consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}
	var parsed struct {
		Choices []json.RawMessage `json:"choices"`
		Error   json.RawMessage   `json:"error"`
		Usage   json.RawMessage   `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		f := classifyInvalidResponse("upstream returned invalid JSON with HTTP 200", consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}
	if len(parsed.Error) > 0 && string(parsed.Error) != "null" {
		message, _ := parseUpstreamError(body)
		detail := "upstream returned an error inside HTTP 200"
		if message != "" {
			detail += ": " + sanitizeMessage(message, secrets)
		}
		f := classifyInvalidResponse(detail, consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}
	if len(parsed.Choices) == 0 {
		f := classifyInvalidResponse("upstream returned HTTP 200 with no choices", consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Router-Provider", entry.Provider)
	w.Header().Set("X-Router-Model", entry.Model)
	w.Header().Set("X-Router-Attempts", fmt.Sprint(attemptNo))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return attemptOutcome{latency: latency, tokens: usageTokens(parsed.Usage)}
}

// streamResponse forwards an SSE stream. Events are buffered until the
// first data event, which must be valid JSON carrying choices before
// anything reaches the client, so a provider that fails immediately —
// error event, [DONE] first, non-JSON data, or pings then EOF — can still
// fall back instead of being counted as success. Once headers are sent
// fallback is impossible; a mid-stream break simply ends the stream and is
// logged.
func (r *Router) streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, provider *config.Provider, entry config.ChainEntry, secrets []string, attemptNo int, started time.Time, ttfbTimer *time.Timer, cancel context.CancelFunc, consec int) attemptOutcome {
	reader := bufio.NewReaderSize(resp.Body, 32<<10)
	var first bytes.Buffer
	segmentStart := 0
	verdict := verdictWait
	var verdictMessage, verdictCode string
	var readErr error
	for first.Len() < maxFirstEventBuffer {
		// ReadSlice bounds each fragment, so a provider sending one endless
		// line cannot exhaust memory before the buffer cap applies.
		fragment, err := reader.ReadSlice('\n')
		first.Write(fragment)
		if bytes.HasSuffix(first.Bytes(), []byte("\n\n")) ||
			bytes.HasSuffix(first.Bytes(), []byte("\r\n\r\n")) {
			segment := first.Bytes()[segmentStart:]
			verdict, verdictMessage, verdictCode = firstEventVerdict(segment)
			if verdict != verdictWait {
				break
			}
			// Comment/ping event: keep reading, the real first event (or an
			// error) may still follow and fallback must stay possible.
			segmentStart = first.Len()
		}
		if err != nil && err != bufio.ErrBufferFull {
			readErr = err
			break
		}
	}
	// The first data event (or the end of the stream) has been reached:
	// stop the time-to-first-byte timer before validating, so it cannot
	// fire during validation and kill a healthy stream.
	if ttfbTimer != nil {
		ttfbTimer.Stop()
	}
	latency := time.Since(started)

	if verdict == verdictWait {
		if readErr != nil && readErr != io.EOF {
			if ctx.Err() != nil {
				return attemptOutcome{aborted: true, latency: latency}
			}
			// Timeout or connection break before a complete first event.
			f := classifyNetwork(readErr, consec, r.rand01)
			return attemptOutcome{fail: &f, latency: latency}
		}
		if readErr == io.EOF {
			// Judge whatever partial segment remains; pings or nothing at
			// all mean the stream ended before any content.
			verdict, verdictMessage, verdictCode = firstEventVerdict(first.Bytes()[segmentStart:])
			if verdict == verdictWait {
				verdict = verdictInvalid
				verdictMessage = "upstream stream ended before the first content event"
			}
		} else if !hasDataPayload(first.Bytes()[segmentStart:]) {
			// Buffer cap reached on pings/comments alone: no content is
			// coming in any reasonable time.
			verdict = verdictInvalid
			verdictMessage = "upstream stream sent no content event"
		}
		// Otherwise the cap was reached inside a large first data event;
		// commit and stream it rather than rejecting a legitimate reply.
	}
	if ctx.Err() != nil && verdict != verdictGood {
		return attemptOutcome{aborted: true, latency: latency}
	}
	switch verdict {
	case verdictError:
		detail := "upstream stream started with an error event"
		if verdictMessage != "" {
			detail += ": " + sanitizeMessage(verdictMessage, secrets)
		}
		f := classifyInvalidResponse(detail, consec, r.rand01)
		if strings.Contains(strings.ToLower(verdictCode+" "+verdictMessage), "rate") || verdictCode == "429" {
			f.reason = "rate_limit"
			f.rateLimited = true
			f.cooldown = backoff(60*time.Second, 15*time.Minute, consec, r.rand01)
			f.retryAfter = f.cooldown
		}
		return attemptOutcome{fail: &f, latency: latency}
	case verdictInvalid:
		f := classifyInvalidResponse(verdictMessage, consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}

	// First data event is a valid chunk with choices: commit.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Router-Provider", entry.Provider)
	w.Header().Set("X-Router-Model", entry.Model)
	w.Header().Set("X-Router-Attempts", fmt.Sprint(attemptNo))
	w.WriteHeader(http.StatusOK)
	flusher := http.NewResponseController(w)
	if _, err := w.Write(first.Bytes()); err != nil {
		return attemptOutcome{aborted: true, latency: latency}
	}
	_ = flusher.Flush()

	tokens := scanUsage(first.Bytes())

	// Idle timeout: after the first event, a provider that stops sending
	// must not hold the client connection and its concurrency slot forever.
	// The timer resets on every chunk received, so a slow but progressing
	// stream is never cut; only a stall longer than the limit ends it.
	idle := time.Duration(provider.StreamIdleTimeoutSeconds) * time.Second
	var idleTimer *time.Timer
	if idle > 0 && cancel != nil {
		idleTimer = time.AfterFunc(idle, cancel)
		defer idleTimer.Stop()
	}

	var tail []byte
	buf := make([]byte, 32<<10)
	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			if idleTimer != nil {
				idleTimer.Reset(idle)
			}
			chunk := buf[:n]
			if _, err := w.Write(chunk); err != nil {
				return attemptOutcome{aborted: true, latency: latency, tokens: tokens}
			}
			_ = flusher.Flush()
			tail = append(tail, chunk...)
			for {
				idx := bytes.IndexByte(tail, '\n')
				if idx < 0 {
					break
				}
				if t := scanUsage(tail[:idx+1]); t > 0 {
					tokens = t
				}
				tail = tail[idx+1:]
			}
			if len(tail) > 1<<20 {
				tail = tail[len(tail)-(1<<20):]
			}
		}
		if readErr != nil {
			if readErr != io.EOF && ctx.Err() == nil {
				r.logger.Warn("upstream stream broke mid-response; stream ended without fallback",
					"provider", entry.Provider, "upstream_model", entry.Model)
			}
			break
		}
	}
	return attemptOutcome{latency: latency, tokens: tokens}
}

// hasDataPayload reports whether an SSE event carries a data payload, as
// opposed to a comment/ping keepalive.
func hasDataPayload(event []byte) bool {
	for _, line := range strings.Split(string(event), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") &&
			strings.TrimSpace(strings.TrimPrefix(line, "data:")) != "" {
			return true
		}
	}
	return false
}

// streamVerdict is the judgment on one SSE segment while waiting for the
// first content event.
type streamVerdict int

const (
	verdictWait    streamVerdict = iota // ping/comment only; keep reading
	verdictGood                         // valid JSON chunk with choices
	verdictError                        // error envelope
	verdictInvalid                      // [DONE], non-JSON, or no choices
)

// firstEventVerdict judges one SSE segment. The first data event of a
// healthy stream is a JSON chunk with a non-empty choices array; anything
// else ([DONE] first, non-JSON data, JSON without choices) means the
// provider produced no answer and the chain should fall back. Segments
// without a data payload are keepalives and return verdictWait.
func firstEventVerdict(event []byte) (streamVerdict, string, string) {
	var payloads []string
	for _, line := range strings.Split(string(event), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			payloads = append(payloads, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if len(payloads) == 0 {
		return verdictWait, "", ""
	}
	payload := strings.Join(payloads, "\n")
	if payload == "" {
		return verdictWait, "", ""
	}
	if payload == "[DONE]" {
		return verdictInvalid, "upstream stream sent [DONE] before any content", ""
	}
	var parsed struct {
		Choices []json.RawMessage `json:"choices"`
		Error   json.RawMessage   `json:"error"`
	}
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		return verdictInvalid, "upstream stream first event is not valid JSON", ""
	}
	if len(parsed.Error) > 0 && string(parsed.Error) != "null" {
		message, code := parseUpstreamError([]byte(payload))
		return verdictError, message, code
	}
	if len(parsed.Choices) == 0 {
		return verdictInvalid, "upstream stream first event has no choices", ""
	}
	return verdictGood, "", ""
}

// scanUsage extracts token usage from SSE data lines when the provider sends
// a final usage chunk (stream_options.include_usage).
func scanUsage(data []byte) int64 {
	var tokens int64
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var parsed struct {
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &parsed); err == nil && len(parsed.Usage) > 0 {
			if t := usageTokens(parsed.Usage); t > 0 {
				tokens = t
			}
		}
	}
	return tokens
}
