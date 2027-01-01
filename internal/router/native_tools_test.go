package router

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

const toolChatBody = `{"model":"combo:utama","tool_choice":{"type":"function","function":{"name":"get_weather"}},
"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],
"messages":[
{"role":"user","content":[{"type":"text","text":"cuaca?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw=="}},{"type":"image_url","image_url":{"url":"https://example.com/cat.jpg"}}]},
{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Banda Aceh\"}"}}]},
{"role":"tool","tool_call_id":"call_1","content":"cerah 31C"}]}`

func TestAnthropicToolsVisionRoundTrip(t *testing.T) {
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		for _, want := range []string{
			`"tools":[{`, `"name":"get_weather"`, `"input_schema"`,
			`"tool_choice":{"name":"get_weather","type":"tool"}`,
			`"source":{"data":"iVBORw==","media_type":"image/png","type":"base64"},"type":"image"`,
			`"source":{"type":"url","url":"https://example.com/cat.jpg"}`,
			`"id":"call_1","input":{"city":"Banda Aceh"},"name":"get_weather","type":"tool_use"`,
			`"tool_use_id":"call_1","type":"tool_result"`, `cerah 31C`,
		} {
			if !strings.Contains(s, want) {
				t.Errorf("anthropic request missing %s in %s", want, s)
			}
		}
		if strings.Contains(s, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n")
			io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_9\",\"name\":\"get_weather\",\"input\":{}}}\n\n")
			io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"city\\\":\"}}\n\n")
			io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"Medan\\\"}\"}}\n\n")
			io.WriteString(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":4}}\n\n")
			return
		}
		io.WriteString(w, `{"content":[{"type":"tool_use","id":"toolu_9","name":"get_weather","input":{"city":"Medan"}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":4}}`)
	})
	p := config.Provider{Name: "anth", Type: "anthropic", BaseURL: srv.URL + "/v1", APIKeys: []string{"ak"}, Models: []config.Model{{ID: "claude-x"}}}
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:utama": {Chain: chain("anth/claude-x")}})
	r := newTestRouter(cfg)
	rec := chat(t, r, toolChatBody)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"finish_reason":"tool_calls"`) ||
		!strings.Contains(rec.Body.String(), `"id":"toolu_9"`) ||
		!strings.Contains(rec.Body.String(), `"arguments":"{\"city\":\"Medan\"}"`) {
		t.Fatalf("anthropic tool reply %d %s", rec.Code, rec.Body)
	}
	streamBody := strings.Replace(toolChatBody, `"model":"combo:utama"`, `"model":"combo:utama","stream":true`, 1)
	rec = chat(t, r, streamBody)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tool_calls"`) ||
		!strings.Contains(rec.Body.String(), `toolu_9`) ||
		!strings.Contains(rec.Body.String(), `\"city\":`) ||
		!strings.Contains(rec.Body.String(), `"finish_reason":"tool_calls"`) {
		t.Fatalf("anthropic tool stream %d %s", rec.Code, rec.Body)
	}
}

func TestGeminiToolsVisionRoundTrip(t *testing.T) {
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		for _, want := range []string{
			`"functionDeclarations":[{"description":"weather","name":"get_weather","parameters"`,
			`"functionCallingConfig":{"allowedFunctionNames":["get_weather"],"mode":"ANY"}`,
			`"inlineData":{"data":"iVBORw==","mimeType":"image/png"}`,
			`"fileData":{"fileUri":"https://example.com/cat.jpg","mimeType":"image/jpeg"}`,
			`"functionCall":{"args":{"city":"Banda Aceh"},"name":"get_weather"}`,
			`"functionResponse":{"name":"get_weather","response":{"result":"cerah 31C"}}`,
		} {
			if !strings.Contains(s, want) {
				t.Errorf("gemini request missing %s in %s", want, s)
			}
		}
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"get_weather\",\"args\":{\"city\":\"Medan\"}}}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":4}}\n\n")
			return
		}
		io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Medan"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":4}}`)
	})
	p := config.Provider{Name: "gem", Type: "gemini", BaseURL: srv.URL + "/v1beta", APIKeys: []string{"gk"}, Models: []config.Model{{ID: "gem-x"}}}
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:utama": {Chain: chain("gem/gem-x")}})
	r := newTestRouter(cfg)
	rec := chat(t, r, toolChatBody)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"finish_reason":"tool_calls"`) ||
		!strings.Contains(rec.Body.String(), `"name":"get_weather"`) ||
		!strings.Contains(rec.Body.String(), `"arguments":"{\"city\":\"Medan\"}"`) {
		t.Fatalf("gemini tool reply %d %s", rec.Code, rec.Body)
	}
	streamBody := strings.Replace(toolChatBody, `"model":"combo:utama"`, `"model":"combo:utama","stream":true`, 1)
	rec = chat(t, r, streamBody)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tool_calls"`) ||
		!strings.Contains(rec.Body.String(), `"finish_reason":"tool_calls"`) {
		t.Fatalf("gemini tool stream %d %s", rec.Code, rec.Body)
	}
}
