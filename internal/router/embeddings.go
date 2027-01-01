package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

// handleEmbeddings routes POST /v1/embeddings through the same combos and
// fallback as chat. OpenAI providers get /embeddings, Gemini providers get
// embedContent translated; Anthropic has no embeddings API and is skipped.
func (r *Router) handleEmbeddings(w http.ResponseWriter, httpReq *http.Request) {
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
	body, err := io.ReadAll(io.LimitReader(httpReq.Body, (int64(cfg.Server.MaxBodyMB)<<20)+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body", "invalid_request_error", "bad_request")
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		writeError(w, http.StatusBadRequest, "request body is not valid JSON", "invalid_request_error", "bad_request")
		return
	}
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	if model == "" || fields["input"] == nil {
		writeError(w, http.StatusBadRequest, "model and input are required", "invalid_request_error", "bad_request")
		return
	}
	entries, strategy, comboName, found := resolveRoutes(cfg, model)
	if !found {
		writeError(w, http.StatusNotFound, fmt.Sprintf("model %q not found", model), "invalid_request_error", "model_not_found")
		return
	}
	reservation, ok := r.reserveBudget(w, clientKey, int64(len(fields["input"])/4)+1)
	if !ok {
		return
	}
	defer reservation.release()
	ordered := r.orderEntries(cfg, comboName, strategy, entries)
	attempts := 0
	var records []attemptRecord
	for _, entry := range ordered {
		provider := cfg.ProviderByName(entry.Provider)
		if provider.Type == "anthropic" {
			records = append(records, attemptRecord{Provider: entry.Provider, Model: entry.Model, Reason: "capability", Message: "anthropic providers have no embeddings API"})
			continue
		}
		tried := map[string]bool{}
		for {
			key, ks, rs, skip := r.pickKey(provider, entry, tried)
			if skip != nil {
				records = append(records, *skip)
				break
			}
			tried[keyHash(key)] = true
			attempts++
			outcome := r.doEmbeddingAttempt(httpReq.Context(), w, fields, provider, entry, key, requestID, attempts)
			r.releaseKey(ks)
			if outcome.aborted {
				return
			}
			if outcome.fail == nil {
				rs.recordSuccess(outcome.latency, outcome.tokens)
				if reservation != nil {
					reservation.settle(r.now(), outcome.tokens)
				} else {
					r.usage.addClientTokens(r.now(), clientKey, outcome.tokens)
				}
				r.noteAttemptSuccess(entry.Provider, entry.Model)
				r.recordRequest(requestID, model, entry.Provider, entry.Model, attempts, 200, outcome.tokens, false, started)
				return
			}
			fail := outcome.fail
			rs.recordFailure(r.now(), fail.cooldown, fail.reason, fail.message)
			r.noteAttemptFailure(entry.Provider, entry.Model, fail.reason, fail.message, r.consecFails(provider, entry, key))
			records = append(records, attemptRecord{Provider: entry.Provider, Model: entry.Model, Status: fail.status, Reason: fail.reason, Message: fail.message, wait: fail.retryAfter})
			if !fail.fallback {
				writeError(w, fail.status, fail.message, "invalid_request_error", "bad_request")
				return
			}
			if fail.reason != "auth" && fail.reason != "rate_limit" {
				break
			}
		}
	}
	chatReq := &chatRequest{model: model}
	status := r.writeAllFailed(w, chatReq, records, attempts, started, requestID)
	r.recordRequest(requestID, model, "", "", attempts, status, 0, false, started)
}

func (r *Router) doEmbeddingAttempt(ctx context.Context, w http.ResponseWriter, fields map[string]json.RawMessage, provider *config.Provider, entry config.ChainEntry, key, requestID string, attemptNo int) attemptOutcome {
	started := time.Now()
	secrets := append([]string{key}, provider.APIKeys...)
	consec := r.consecFails(provider, entry, key)
	var endpoint string
	var body []byte
	headers := map[string]string{}
	if provider.Type == "gemini" {
		var input any
		_ = json.Unmarshal(fields["input"], &input)
		texts := []string{}
		switch v := input.(type) {
		case string:
			texts = []string{v}
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					texts = append(texts, s)
				}
			}
		}
		if len(texts) > 100 {
			f := classifyInvalidResponse("too many embedding inputs (max 100)", consec, r.rand01)
			f.fallback = false
			f.reason = "bad_request"
			f.status = 400
			return attemptOutcome{fail: &f, latency: time.Since(started)}
		}
		if len(texts) == 0 {
			f := classifyInvalidResponse("gemini embeddings need string input", consec, r.rand01)
			f.fallback = false
			f.reason = "bad_request"
			f.status = 400
			return attemptOutcome{fail: &f, latency: time.Since(started)}
		}
		// One embedContent call per input is the portable path; batch is
		// model-dependent. Sequential is fine for router-scale traffic.
		data := []map[string]any{}
		var totalTokens int64
		for i, text := range texts {
			payload, _ := json.Marshal(map[string]any{"content": map[string]any{"parts": []map[string]any{{"text": text}}}})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.BaseURL+"/models/"+entry.Model+":embedContent", bytes.NewReader(payload))
			if err != nil {
				f := classifyNetwork(err, consec, r.rand01)
				return attemptOutcome{fail: &f, latency: time.Since(started)}
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-goog-api-key", key)
			resp, err := r.client.Do(req)
			if err != nil {
				f := classifyNetwork(err, consec, r.rand01)
				return attemptOutcome{fail: &f, latency: time.Since(started)}
			}
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody))
			resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				f := classifyHTTP(resp.StatusCode, resp.Header, respBody, secrets, consec, r.now(), r.rand01)
				return attemptOutcome{fail: &f, latency: time.Since(started)}
			}
			var parsed struct {
				Embedding struct {
					Values []float64 `json:"values"`
				} `json:"embedding"`
				UsageMetadata struct {
					PromptTokenCount int64 `json:"promptTokenCount"`
					TotalTokenCount  int64 `json:"totalTokenCount"`
				} `json:"usageMetadata"`
			}
			if json.Unmarshal(respBody, &parsed) != nil || len(parsed.Embedding.Values) == 0 {
				f := classifyInvalidResponse("gemini embedding response invalid", consec, r.rand01)
				return attemptOutcome{fail: &f, latency: time.Since(started)}
			}
			// Gemini embedContent often omits usageMetadata; estimate
			// honestly (~4 chars/token, min 1) so budget/usage never see 0.
			tokens := parsed.UsageMetadata.TotalTokenCount
			if tokens == 0 {
				tokens = parsed.UsageMetadata.PromptTokenCount
			}
			if tokens == 0 {
				tokens = int64(len([]rune(text))/4) + 1
				if len([]rune(text))%4 == 0 && len(text) > 0 {
					tokens--
				}
			}
			totalTokens += tokens
			data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": parsed.Embedding.Values})
		}
		out, _ := json.Marshal(map[string]any{"object": "list", "data": data, "model": entry.Model, "usage": map[string]any{"prompt_tokens": totalTokens, "total_tokens": totalTokens}})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Router-Provider", entry.Provider)
		w.Header().Set("X-Router-Attempts", fmt.Sprint(attemptNo))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return attemptOutcome{latency: time.Since(started), tokens: totalTokens}
	}
	clone := map[string]json.RawMessage{}
	for k, v := range fields {
		clone[k] = v
	}
	encoded, _ := json.Marshal(entry.Model)
	clone["model"] = encoded
	body, _ = json.Marshal(clone)
	endpoint = provider.BaseURL + "/embeddings"
	timeout := time.Duration(provider.TimeoutSeconds) * time.Second
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		f := classifyNetwork(err, consec, r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}
	for name, value := range provider.Headers {
		req.Header.Set(name, value)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("X-Request-Id", requestID)
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return attemptOutcome{aborted: true, latency: time.Since(started)}
		}
		f := classifyNetwork(err, consec, r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		f := classifyHTTP(resp.StatusCode, resp.Header, respBody, secrets, consec, r.now(), r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}
	var parsed struct {
		Data  []json.RawMessage `json:"data"`
		Usage json.RawMessage   `json:"usage"`
		Error json.RawMessage   `json:"error"`
	}
	if json.Unmarshal(respBody, &parsed) != nil || len(parsed.Data) == 0 {
		f := classifyInvalidResponse("upstream embedding response invalid", consec, r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Router-Provider", entry.Provider)
	w.Header().Set("X-Router-Model", entry.Model)
	w.Header().Set("X-Router-Attempts", fmt.Sprint(attemptNo))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBody)
	return attemptOutcome{latency: time.Since(started), tokens: usageTokens(parsed.Usage)}
}
