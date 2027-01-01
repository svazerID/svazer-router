package router

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestAlertWebhookDownAndRecovered(t *testing.T) {
	var mu sync.Mutex
	var payloads []map[string]any
	hook := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		payloads = append(payloads, p)
		mu.Unlock()
		w.WriteHeader(204)
	})
	var fail atomic.Bool
	fail.Store(true)
	up := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"down"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":1}}`)
	})
	p := provider("a", up.URL, []string{"k"})
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	cfg.Alerts = config.Alerts{WebhookURL: hook.URL, Format: "generic", MinConsecutiveFailures: 2, CooldownMinutes: 60}
	r := newTestRouter(cfg)
	// cooldown between attempts would skip route; clear by advancing clock
	now := time.Now()
	r.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		chat(t, r, chatBody("combo:x"))
		now = now.Add(2 * time.Hour)
	}
	fail.Store(false)
	chat(t, r, chatBody("combo:x"))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(payloads)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("want exactly down+recovered alerts, got %d: %v", len(payloads), payloads)
	}
	if payloads[0]["event"] != "provider_down" || payloads[1]["event"] != "provider_recovered" {
		t.Fatalf("bad events %v", payloads)
	}
	if strings.Contains(payloads[0]["message"].(string), "k") && payloads[0]["provider"] != "a" {
		t.Fatalf("bad payload %v", payloads[0])
	}
}

func TestAlertPayloadFormats(t *testing.T) {
	ev := alertEvent{Event: "provider_down", Provider: "a", Model: "m", Reason: "transient", Message: "down"}
	discord := alertPayload(config.Alerts{Format: "discord"}, ev)
	if !strings.Contains(string(discord), `"content"`) {
		t.Fatalf("discord payload %s", discord)
	}
	telegram := alertPayload(config.Alerts{Format: "telegram", TelegramChatID: "42"}, ev)
	if !strings.Contains(string(telegram), `"chat_id":"42"`) || !strings.Contains(string(telegram), `"text"`) {
		t.Fatalf("telegram payload %s", telegram)
	}
}
