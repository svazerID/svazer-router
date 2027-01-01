package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

// Native Anthropic/Gemini providers: clients always speak OpenAI format,
// the router translates request and response (including SSE streams).

type oaMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func messageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func (req *chatRequest) messages() []oaMessage {
	var msgs []oaMessage
	_ = json.Unmarshal(req.fields["messages"], &msgs)
	return msgs
}

func (req *chatRequest) floatField(name string) (float64, bool) {
	var v float64
	if raw, ok := req.fields[name]; ok && json.Unmarshal(raw, &v) == nil {
		return v, true
	}
	return 0, false
}

// nativeRequest builds endpoint, body and auth headers for a native provider.
func nativeRequest(provider *config.Provider, entry config.ChainEntry, chatReq *chatRequest, key string) (string, []byte, map[string]string, error) {
	msgs := chatReq.messages()
	var system []string
	type turn struct{ role, text string }
	var turns []turn
	for _, m := range msgs {
		text := messageText(m.Content)
		switch m.Role {
		case "system", "developer":
			system = append(system, text)
		case "assistant":
			turns = append(turns, turn{"assistant", text})
		default:
			turns = append(turns, turn{"user", text})
		}
	}
	headers := map[string]string{}
	switch provider.Type {
	case "anthropic":
		out := map[string]any{"model": entry.Model, "stream": chatReq.stream}
		maxTokens := 4096
		if v, ok := chatReq.floatField("max_tokens"); ok && v > 0 {
			maxTokens = int(v)
		} else if v, ok := chatReq.floatField("max_completion_tokens"); ok && v > 0 {
			maxTokens = int(v)
		}
		out["max_tokens"] = maxTokens
		if len(system) > 0 {
			out["system"] = strings.Join(system, "\n")
		}
		if v, ok := chatReq.floatField("temperature"); ok {
			out["temperature"] = v
		}
		var ms []map[string]any
		for _, t := range turns {
			ms = append(ms, map[string]any{"role": t.role, "content": t.text})
		}
		out["messages"] = ms
		body, err := json.Marshal(out)
		headers["x-api-key"] = key
		headers["anthropic-version"] = "2023-06-01"
		return provider.BaseURL + "/messages", body, headers, err
	case "gemini":
		var contents []map[string]any
		for _, t := range turns {
			role := "user"
			if t.role == "assistant" {
				role = "model"
			}
			contents = append(contents, map[string]any{"role": role, "parts": []map[string]any{{"text": t.text}}})
		}
		out := map[string]any{"contents": contents}
		if len(system) > 0 {
			out["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": strings.Join(system, "\n")}}}
		}
		gen := map[string]any{}
		if v, ok := chatReq.floatField("temperature"); ok {
			gen["temperature"] = v
		}
		if v, ok := chatReq.floatField("max_tokens"); ok && v > 0 {
			gen["maxOutputTokens"] = int(v)
		}
		if len(gen) > 0 {
			out["generationConfig"] = gen
		}
		body, err := json.Marshal(out)
		headers["x-goog-api-key"] = key
		action := "generateContent"
		if chatReq.stream {
			action = "streamGenerateContent?alt=sse"
		}
		return provider.BaseURL + "/models/" + entry.Model + ":" + action, body, headers, err
	}
	return "", nil, nil, fmt.Errorf("unknown provider type %q", provider.Type)
}

func openAICompletion(model, text, finish string, promptTokens, completionTokens int64) []byte {
	if finish == "" {
		finish = "stop"
	}
	out := map[string]any{
		"id": "chatcmpl-native", "object": "chat.completion", "model": model,
		"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": promptTokens, "completion_tokens": completionTokens, "total_tokens": promptTokens + completionTokens},
	}
	body, _ := json.Marshal(out)
	return body
}

func translateNativeBody(provider *config.Provider, entry config.ChainEntry, body []byte) ([]byte, int64, error) {
	switch provider.Type {
	case "anthropic":
		var resp struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StopReason string `json:"stop_reason"`
			Usage      struct {
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, 0, err
		}
		var text strings.Builder
		for _, c := range resp.Content {
			if c.Type == "text" {
				text.WriteString(c.Text)
			}
		}
		if text.Len() == 0 {
			return nil, 0, fmt.Errorf("anthropic response has no text content")
		}
		finish := "stop"
		if resp.StopReason == "max_tokens" {
			finish = "length"
		}
		return openAICompletion(entry.Model, text.String(), finish, resp.Usage.InputTokens, resp.Usage.OutputTokens),
			resp.Usage.InputTokens + resp.Usage.OutputTokens, nil
	case "gemini":
		text, finish, prompt, completion, err := parseGemini(body)
		if err != nil {
			return nil, 0, err
		}
		if text == "" {
			return nil, 0, fmt.Errorf("gemini response has no text content")
		}
		return openAICompletion(entry.Model, text, finish, prompt, completion), prompt + completion, nil
	}
	return nil, 0, fmt.Errorf("unknown provider type %q", provider.Type)
}

func parseGemini(body []byte) (string, string, int64, int64, error) {
	var resp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount     int64 `json:"promptTokenCount"`
			CandidatesTokenCount int64 `json:"candidatesTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", "", 0, 0, err
	}
	if len(resp.Candidates) == 0 {
		return "", "", 0, 0, fmt.Errorf("gemini response has no candidates")
	}
	var text strings.Builder
	for _, p := range resp.Candidates[0].Content.Parts {
		text.WriteString(p.Text)
	}
	finish := "stop"
	if resp.Candidates[0].FinishReason == "MAX_TOKENS" {
		finish = "length"
	}
	return text.String(), finish, resp.UsageMetadata.PromptTokenCount, resp.UsageMetadata.CandidatesTokenCount, nil
}

func openAIChunk(model, text, finish string) []byte {
	delta := map[string]any{}
	if text != "" {
		delta["content"] = text
	}
	choice := map[string]any{"index": 0, "delta": delta}
	if finish != "" {
		choice["finish_reason"] = finish
	} else {
		choice["finish_reason"] = nil
	}
	out := map[string]any{"id": "chatcmpl-native", "object": "chat.completion.chunk", "model": model,
		"choices": []map[string]any{choice}}
	body, _ := json.Marshal(out)
	return append(append([]byte("data: "), body...), []byte("\n\n")...)
}

// nativeStream translates a native SSE stream into OpenAI chunks. The first
// content event is validated before headers are sent so fallback still works.
func (r *Router) nativeStream(ctx context.Context, w http.ResponseWriter, resp *http.Response, provider *config.Provider, entry config.ChainEntry, secrets []string, attemptNo int, started time.Time, consec int, cancel context.CancelFunc) attemptOutcome {
	reader := bufio.NewReaderSize(resp.Body, 32<<10)
	idle := time.Duration(provider.StreamIdleTimeoutSeconds) * time.Second
	var idleTimer *time.Timer
	if idle > 0 && cancel != nil {
		idleTimer = time.AfterFunc(idle, cancel)
		defer idleTimer.Stop()
	}
	var pending [][]byte
	var tokens int64
	sawText := false
	committed := false
	flusher := http.NewResponseController(w)
	commit := func() bool {
		if committed {
			return true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("X-Router-Provider", entry.Provider)
		w.Header().Set("X-Router-Model", entry.Model)
		w.Header().Set("X-Router-Attempts", fmt.Sprint(attemptNo))
		w.WriteHeader(http.StatusOK)
		committed = true
		for _, chunk := range pending {
			if _, err := w.Write(chunk); err != nil {
				return false
			}
		}
		pending = nil
		_ = flusher.Flush()
		return true
	}
	emit := func(chunk []byte) bool {
		if !committed {
			pending = append(pending, chunk)
			return commit()
		}
		if _, err := w.Write(chunk); err != nil {
			return false
		}
		_ = flusher.Flush()
		return true
	}
	for {
		line, err := readBoundedLine(reader, 1<<20)
		if idleTimer != nil && len(line) > 0 {
			idleTimer.Reset(idle)
		}
		if err == errLineTooLong && !committed {
			f := classifyInvalidResponse("upstream stream line too large", consec, r.rand01)
			return attemptOutcome{fail: &f, latency: time.Since(started)}
		}
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) {
			payload := bytes.TrimSpace(line[5:])
			text, finish, usage, isErr := nativeEvent(provider.Type, payload)
			if isErr != "" && !committed {
				f := classifyInvalidResponse("upstream stream started with an error event: "+sanitizeMessage(isErr, secrets), consec, r.rand01)
				return attemptOutcome{fail: &f, latency: time.Since(started)}
			}
			if isErr != "" && committed {
				// Headers already sent; end stream without counting success.
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				_ = flusher.Flush()
				return attemptOutcome{aborted: true, latency: time.Since(started), tokens: tokens}
			}
			if usage > 0 {
				tokens += usage
			}
			if text != "" {
				sawText = true
			}
			if finish != "" && !sawText && !committed {
				f := classifyInvalidResponse("upstream stream finished with no content", consec, r.rand01)
				return attemptOutcome{fail: &f, latency: time.Since(started)}
			}
			if text != "" || finish != "" {
				if !emit(openAIChunk(entry.Model, text, finish)) {
					return attemptOutcome{aborted: true, latency: time.Since(started), tokens: tokens}
				}
			}
		}
		if err != nil {
			break
		}
	}
	if !committed {
		f := classifyInvalidResponse("upstream stream ended before the first content event", consec, r.rand01)
		return attemptOutcome{fail: &f, latency: time.Since(started)}
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	_ = flusher.Flush()
	return attemptOutcome{latency: time.Since(started), tokens: tokens}
}

func nativeEvent(providerType string, payload []byte) (text, finish string, tokens int64, errMsg string) {
	if providerType == "anthropic" {
		var ev struct {
			Type  string `json:"type"`
			Delta struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Message struct {
				Usage struct {
					InputTokens int64 `json:"input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			Usage struct {
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(payload, &ev) != nil {
			return "", "", 0, ""
		}
		switch ev.Type {
		case "content_block_delta":
			return ev.Delta.Text, "", 0, ""
		case "message_delta":
			f := "stop"
			if ev.Delta.StopReason == "max_tokens" {
				f = "length"
			}
			return "", f, ev.Usage.OutputTokens, ""
		case "message_start":
			return "", "", ev.Message.Usage.InputTokens, ""
		case "error":
			return "", "", 0, ev.Error.Message
		}
		return "", "", 0, ""
	}
	text, finish, prompt, completion, err := parseGemini(payload)
	if err != nil {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(payload, &e)
		return "", "", 0, e.Error.Message
	}
	if finish == "stop" && text != "" {
		// Gemini sends finishReason only on the last chunk; parseGemini
		// defaults to stop, so only treat explicit reasons as finish.
		var raw struct {
			Candidates []struct {
				FinishReason string `json:"finishReason"`
			} `json:"candidates"`
		}
		_ = json.Unmarshal(payload, &raw)
		if len(raw.Candidates) == 0 || raw.Candidates[0].FinishReason == "" {
			finish = ""
		}
	}
	return text, finish, prompt + completion, ""
}

var _ = io.Discard

// nativeBuffered translates a non-streaming native reply to OpenAI format.
func (r *Router) nativeBuffered(ctx context.Context, w http.ResponseWriter, resp *http.Response, provider *config.Provider, entry config.ChainEntry, secrets []string, attemptNo int, started time.Time, consec int) attemptOutcome {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	latency := time.Since(started)
	if err != nil || int64(len(body)) > maxUpstreamBody {
		f := classifyInvalidResponse("upstream native response unreadable or too large", consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}
	translated, tokens, err := translateNativeBody(provider, entry, body)
	if err != nil {
		f := classifyInvalidResponse("upstream native response invalid: "+sanitizeMessage(err.Error(), secrets), consec, r.rand01)
		return attemptOutcome{fail: &f, latency: latency}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Router-Provider", entry.Provider)
	w.Header().Set("X-Router-Model", entry.Model)
	w.Header().Set("X-Router-Attempts", fmt.Sprint(attemptNo))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(translated)
	return attemptOutcome{latency: latency, tokens: tokens}
}

var errLineTooLong = fmt.Errorf("line too long")

func readBoundedLine(reader *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if len(line) > max {
			return line, errLineTooLong
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}
