package router

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestAnthropicNativeChatAndStream(t *testing.T) {
	var hits atomic.Int32
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "ak" || r.Header.Get("anthropic-version") == "" {
			t.Errorf("bad anthropic request %s key=%q ver=%q", r.URL.Path, r.Header.Get("x-api-key"), r.Header.Get("anthropic-version"))
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		if req["system"] != "be brief" || req["max_tokens"] == nil {
			t.Errorf("system/max_tokens not translated: %s", body)
		}
		if req["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n")
			io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"halo\"}}\n\n")
			io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
			io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		io.WriteString(w, `{"id":"msg_1","type":"message","model":"claude-x","content":[{"type":"text","text":"halo anthropic"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":4}}`)
	})
	p := config.Provider{Name: "anth", Type: "anthropic", BaseURL: srv.URL + "/v1", APIKeys: []string{"ak"}, Models: []config.Model{{ID: "claude-x", Alias: "claude-x"}}}
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:utama": {Chain: chain("anth/claude-x")}})
	r := newTestRouter(cfg)
	rec := chat(t, r, `{"model":"combo:utama","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "halo anthropic") || !strings.Contains(rec.Body.String(), `"total_tokens":7`) {
		t.Fatalf("anthropic chat %d %s", rec.Code, rec.Body)
	}
	rec = chat(t, r, `{"model":"claude-x","stream":true,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"content":"halo"`) || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("anthropic stream %d %s", rec.Code, rec.Body)
	}
}

func TestGeminiNativeChatStreamAndFallback(t *testing.T) {
	srv := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/models/gem-x:generateContent") && !strings.Contains(r.URL.Path, ":streamGenerateContent") {
			t.Errorf("bad gemini path %s", r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != "gk" {
			t.Errorf("gemini key header missing")
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "systemInstruction") {
			t.Errorf("systemInstruction missing: %s", body)
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"halo\"}]}}]}\n\n")
			io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\" gemini\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2,\"totalTokenCount\":5}}\n\n")
			return
		}
		io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"halo gemini"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"totalTokenCount":7}}`)
	})
	p := config.Provider{Name: "gem", Type: "gemini", BaseURL: srv.URL + "/v1beta", APIKeys: []string{"gk"}, Models: []config.Model{{ID: "gem-x", Alias: "gem-x"}}}
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:utama": {Chain: chain("gem/gem-x")}})
	r := newTestRouter(cfg)
	rec := chat(t, r, `{"model":"gem-x","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "halo gemini") {
		t.Fatalf("gemini chat %d %s", rec.Code, rec.Body)
	}
	rec = chat(t, r, `{"model":"gem-x","stream":true,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "halo") || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("gemini stream %d %s", rec.Code, rec.Body)
	}
}
