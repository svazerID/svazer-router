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

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []oaToolCall    `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type oaPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	ImageURL json.RawMessage `json:"image_url"`
}

func (m oaMessage) parts() []oaPart {
	var parts []oaPart
	if json.Unmarshal(m.Content, &parts) == nil {
		return parts
	}
	if text := messageText(m.Content); text != "" {
		return []oaPart{{Type: "text", Text: text}}
	}
	return nil
}

func partImageURL(p oaPart) string {
	var s string
	if json.Unmarshal(p.ImageURL, &s) == nil {
		return s
	}
	var obj struct {
		URL string `json:"url"`
	}
	_ = json.Unmarshal(p.ImageURL, &obj)
	return obj.URL
}

// splitDataURI returns media type and base64 payload for data: URIs.
func splitDataURI(url string) (string, string, bool) {
	if !strings.HasPrefix(url, "data:") {
		return "", "", false
	}
	rest := url[5:]
	semi := strings.Index(rest, ";base64,")
	if semi < 0 {
		return "", "", false
	}
	return rest[:semi], rest[semi+8:], true
}

func mimeFromURL(url string) string {
	lower := strings.ToLower(url)
	for ext, mime := range map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"} {
		if strings.Contains(lower, ext) {
			return mime
		}
	}
	return "image/jpeg"
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

func (req *chatRequest) tools() []oaTool {
	var tools []oaTool
	_ = json.Unmarshal(req.fields["tools"], &tools)
	return tools
}

// toolChoice returns mode (auto/none/required) and forced tool name.
func (req *chatRequest) toolChoice() (string, string) {
	raw := req.fields["tool_choice"]
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, ""
	}
	var obj struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(raw, &obj)
	name := obj.Function.Name
	if name == "" {
		name = obj.Name
	}
	if name != "" {
		return "required", name
	}
	return "auto", ""
}

func argsObject(arguments string) any {
	var v any
	if json.Unmarshal([]byte(arguments), &v) == nil && v != nil {
		return v
	}
	return map[string]any{}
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
	var turns []oaMessage
	toolNames := map[string]string{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			toolNames[tc.ID] = tc.Function.Name
		}
		if m.Role == "system" || m.Role == "developer" {
			system = append(system, messageText(m.Content))
		} else {
			turns = append(turns, m)
		}
	}
	tools := chatReq.tools()
	choiceMode, choiceName := chatReq.toolChoice()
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
		if len(tools) > 0 {
			var ts []map[string]any
			for _, t := range tools {
				schema := json.RawMessage(t.Function.Parameters)
				if len(schema) == 0 {
					schema = json.RawMessage(`{"type":"object","properties":{}}`)
				}
				ts = append(ts, map[string]any{"name": t.Function.Name, "description": t.Function.Description, "input_schema": schema})
			}
			out["tools"] = ts
			switch choiceMode {
			case "none":
				out["tool_choice"] = map[string]any{"type": "none"}
			case "required":
				if choiceName != "" {
					out["tool_choice"] = map[string]any{"type": "tool", "name": choiceName}
				} else {
					out["tool_choice"] = map[string]any{"type": "any"}
				}
			default:
				out["tool_choice"] = map[string]any{"type": "auto"}
			}
		}
		var ms []map[string]any
		for _, m := range turns {
			role := "user"
			if m.Role == "assistant" {
				role = "assistant"
			}
			var blocks []map[string]any
			if m.Role == "tool" {
				blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": messageText(m.Content)})
			} else {
				for _, part := range m.parts() {
					switch part.Type {
					case "text", "input_text":
						if part.Text != "" {
							blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
						}
					case "image_url", "input_image", "image":
						url := partImageURL(part)
						if media, data, ok := splitDataURI(url); ok {
							blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": media, "data": data}})
						} else if url != "" {
							blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": url}})
						}
					}
				}
				for _, tc := range m.ToolCalls {
					blocks = append(blocks, map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": argsObject(tc.Function.Arguments)})
				}
			}
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{"type": "text", "text": ""})
			}
			// Anthropic requires alternating roles: merge consecutive.
			if n := len(ms); n > 0 && ms[n-1]["role"] == role {
				prev, _ := ms[n-1]["content"].([]map[string]any)
				if prev == nil {
					prev = []map[string]any{{"type": "text", "text": ms[n-1]["content"]}}
				}
				ms[n-1]["content"] = append(prev, blocks...)
				continue
			}
			if len(blocks) == 1 && blocks[0]["type"] == "text" {
				ms = append(ms, map[string]any{"role": role, "content": blocks[0]["text"]})
			} else {
				ms = append(ms, map[string]any{"role": role, "content": blocks})
			}
		}
		out["messages"] = ms
		body, err := json.Marshal(out)
		headers["x-api-key"] = key
		headers["anthropic-version"] = "2023-06-01"
		return provider.BaseURL + "/messages", body, headers, err
	case "gemini":
		var contents []map[string]any
		for _, m := range turns {
			role := "user"
			if m.Role == "assistant" {
				role = "model"
			}
			var parts []map[string]any
			if m.Role == "tool" {
				name := toolNames[m.ToolCallID]
				if name == "" {
					name = "tool"
				}
				parts = append(parts, map[string]any{"functionResponse": map[string]any{"name": name, "response": map[string]any{"result": messageText(m.Content)}}})
			} else {
				for _, part := range m.parts() {
					switch part.Type {
					case "text", "input_text":
						if part.Text != "" {
							parts = append(parts, map[string]any{"text": part.Text})
						}
					case "image_url", "input_image", "image":
						url := partImageURL(part)
						if media, data, ok := splitDataURI(url); ok {
							parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": media, "data": data}})
						} else if url != "" {
							parts = append(parts, map[string]any{"fileData": map[string]any{"mimeType": mimeFromURL(url), "fileUri": url}})
						}
					}
				}
				for _, tc := range m.ToolCalls {
					parts = append(parts, map[string]any{"functionCall": map[string]any{"name": tc.Function.Name, "args": argsObject(tc.Function.Arguments)}})
				}
			}
			if len(parts) == 0 {
				parts = append(parts, map[string]any{"text": ""})
			}
			if n := len(contents); n > 0 && contents[n-1]["role"] == role {
				prev, _ := contents[n-1]["parts"].([]map[string]any)
				contents[n-1]["parts"] = append(prev, parts...)
				continue
			}
			contents = append(contents, map[string]any{"role": role, "parts": parts})
		}
		out := map[string]any{"contents": contents}
		if len(system) > 0 {
			out["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": strings.Join(system, "\n")}}}
		}
		if len(tools) > 0 {
			var decls []map[string]any
			for _, t := range tools {
				params := json.RawMessage(t.Function.Parameters)
				if len(params) == 0 {
					params = json.RawMessage(`{"type":"object","properties":{}}`)
				}
				decls = append(decls, map[string]any{"name": t.Function.Name, "description": t.Function.Description, "parameters": params})
			}
			out["tools"] = []map[string]any{{"functionDeclarations": decls}}
			mode := "AUTO"
			fcc := map[string]any{}
			switch choiceMode {
			case "none":
				mode = "NONE"
			case "required":
				mode = "ANY"
				if choiceName != "" {
					fcc["allowedFunctionNames"] = []string{choiceName}
				}
			}
			fcc["mode"] = mode
			out["toolConfig"] = map[string]any{"functionCallingConfig": fcc}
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

func toolCallOut(id, name, arguments string) map[string]any {
	if arguments == "" {
		arguments = "{}"
	}
	return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}
}

func openAICompletion(model, text, finish string, promptTokens, completionTokens int64, toolCalls []map[string]any) []byte {
	if finish == "" {
		finish = "stop"
	}
	message := map[string]any{"role": "assistant", "content": text}
	if text == "" && len(toolCalls) > 0 {
		message["content"] = nil
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	out := map[string]any{
		"id": "chatcmpl-native", "object": "chat.completion", "model": model,
		"choices": []map[string]any{{"index": 0, "message": message, "finish_reason": finish}},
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
				Type  string          `json:"type"`
				Text  string          `json:"text"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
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
		var toolCalls []map[string]any
		for _, c := range resp.Content {
			switch c.Type {
			case "text":
				text.WriteString(c.Text)
			case "tool_use":
				toolCalls = append(toolCalls, toolCallOut(c.ID, c.Name, string(c.Input)))
			}
		}
		if text.Len() == 0 && len(toolCalls) == 0 {
			return nil, 0, fmt.Errorf("anthropic response has no text or tool content")
		}
		finish := "stop"
		if resp.StopReason == "max_tokens" {
			finish = "length"
		} else if len(toolCalls) > 0 {
			finish = "tool_calls"
		}
		return openAICompletion(entry.Model, text.String(), finish, resp.Usage.InputTokens, resp.Usage.OutputTokens, toolCalls),
			resp.Usage.InputTokens + resp.Usage.OutputTokens, nil
	case "gemini":
		text, finish, prompt, completion, toolCalls, err := parseGemini(body)
		if err != nil {
			return nil, 0, err
		}
		if text == "" && len(toolCalls) == 0 {
			return nil, 0, fmt.Errorf("gemini response has no text or tool content")
		}
		if len(toolCalls) > 0 && finish == "stop" {
			finish = "tool_calls"
		}
		return openAICompletion(entry.Model, text, finish, prompt, completion, toolCalls), prompt + completion, nil
	}
	return nil, 0, fmt.Errorf("unknown provider type %q", provider.Type)
}

func parseGemini(body []byte) (string, string, int64, int64, []map[string]any, error) {
	var resp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						ID   string          `json:"id"`
						Name string          `json:"name"`
						Args json.RawMessage `json:"args"`
					} `json:"functionCall"`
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
		return "", "", 0, 0, nil, err
	}
	if len(resp.Candidates) == 0 {
		return "", "", 0, 0, nil, fmt.Errorf("gemini response has no candidates")
	}
	var text strings.Builder
	var toolCalls []map[string]any
	for _, p := range resp.Candidates[0].Content.Parts {
		text.WriteString(p.Text)
		if p.FunctionCall != nil {
			id := p.FunctionCall.ID
			if id == "" {
				id = fmt.Sprintf("call_%s_%d", p.FunctionCall.Name, len(toolCalls))
			}
			toolCalls = append(toolCalls, toolCallOut(id, p.FunctionCall.Name, string(p.FunctionCall.Args)))
		}
	}
	finish := "stop"
	if resp.Candidates[0].FinishReason == "MAX_TOKENS" {
		finish = "length"
	}
	return text.String(), finish, resp.UsageMetadata.PromptTokenCount, resp.UsageMetadata.CandidatesTokenCount, toolCalls, nil
}

func openAIChunk(model, text, finish string, toolDeltas []map[string]any) []byte {
	delta := map[string]any{}
	if text != "" {
		delta["content"] = text
	}
	if len(toolDeltas) > 0 {
		delta["tool_calls"] = toolDeltas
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
	sawTool := false
	evState := &nativeEventState{blockTool: map[int]int{}}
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
			ev := nativeEvent(provider.Type, payload, evState)
			text, finish, usage, isErr := ev.text, ev.finish, ev.tokens, ev.errMsg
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
			if len(ev.toolDeltas) > 0 {
				sawTool = true
			}
			if finish == "stop" && sawTool {
				finish = "tool_calls"
			}
			if finish != "" && !sawText && !sawTool && !committed {
				f := classifyInvalidResponse("upstream stream finished with no content", consec, r.rand01)
				return attemptOutcome{fail: &f, latency: time.Since(started)}
			}
			if text != "" || finish != "" || len(ev.toolDeltas) > 0 {
				if !emit(openAIChunk(entry.Model, text, finish, ev.toolDeltas)) {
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

type nativeEventResult struct {
	text, finish string
	tokens       int64
	errMsg       string
	toolDeltas   []map[string]any
}

type nativeEventState struct {
	blockTool map[int]int // anthropic content block index -> tool call index
	nextTool  int
}

func toolDelta(index int, id, name, arguments string) map[string]any {
	fn := map[string]any{}
	if name != "" {
		fn["name"] = name
	}
	if arguments != "" {
		fn["arguments"] = arguments
	}
	d := map[string]any{"index": index, "function": fn}
	if id != "" {
		d["id"] = id
		d["type"] = "function"
	}
	return d
}

func nativeEvent(providerType string, payload []byte, st *nativeEventState) nativeEventResult {
	if providerType == "anthropic" {
		var ev struct {
			Type         string `json:"type"`
			Index        int    `json:"index"`
			ContentBlock struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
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
			return nativeEventResult{}
		}
		switch ev.Type {
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" {
				idx := st.nextTool
				st.nextTool++
				st.blockTool[ev.Index] = idx
				return nativeEventResult{toolDeltas: []map[string]any{toolDelta(idx, ev.ContentBlock.ID, ev.ContentBlock.Name, "")}}
			}
		case "content_block_delta":
			if ev.Delta.Type == "input_json_delta" {
				idx, ok := st.blockTool[ev.Index]
				if !ok {
					idx = 0
				}
				return nativeEventResult{toolDeltas: []map[string]any{toolDelta(idx, "", "", ev.Delta.PartialJSON)}}
			}
			return nativeEventResult{text: ev.Delta.Text}
		case "message_delta":
			f := "stop"
			if ev.Delta.StopReason == "max_tokens" {
				f = "length"
			} else if ev.Delta.StopReason == "tool_use" {
				f = "tool_calls"
			}
			return nativeEventResult{finish: f, tokens: ev.Usage.OutputTokens}
		case "message_start":
			return nativeEventResult{tokens: ev.Message.Usage.InputTokens}
		case "error":
			return nativeEventResult{errMsg: ev.Error.Message}
		}
		return nativeEventResult{}
	}
	text, finish, prompt, completion, toolCalls, err := parseGemini(payload)
	if err != nil {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(payload, &e)
		return nativeEventResult{errMsg: e.Error.Message}
	}
	if finish == "stop" {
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
		} else if len(toolCalls) > 0 {
			finish = "tool_calls"
		}
	}
	var deltas []map[string]any
	for _, tc := range toolCalls {
		fn, _ := tc["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		id, _ := tc["id"].(string)
		deltas = append(deltas, toolDelta(st.nextTool, id, name, args))
		st.nextTool++
	}
	return nativeEventResult{text: text, finish: finish, tokens: prompt + completion, toolDeltas: deltas}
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
