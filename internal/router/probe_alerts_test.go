package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

func TestProbeAllKeys(t *testing.T) {
	up := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer bad-key-1234" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"message":"invalid key"}}`)
			return
		}
		io.WriteString(w, `{"data":[]}`)
	})
	p := provider("a", up.URL, []string{"good-key-5678", "bad-key-1234"})
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	r := newTestRouter(cfg)
	r.probeOnce(context.Background())
	st := r.probeStatus("a")
	if !st.OK {
		t.Fatalf("probe should be ok when one key works: %+v", st)
	}
	if len(st.Keys) != 2 {
		t.Fatalf("probe keys detail = %+v, want 2 entries", st.Keys)
	}
	bad := r.states.key("a", "bad-key-1234")
	bad.mu.Lock()
	disabled := bad.disabled
	bad.mu.Unlock()
	if !disabled {
		t.Fatal("401 key not disabled by probe")
	}
	good := r.states.key("a", "good-key-5678")
	good.mu.Lock()
	goodDisabled := good.disabled
	good.mu.Unlock()
	if goodDisabled {
		t.Fatal("good key disabled by probe")
	}
	rsBad := r.states.route("a", "m", "bad-key-1234")
	rsBad.mu.Lock()
	cooling := rsBad.cooldownUntil.After(r.now())
	rsBad.mu.Unlock()
	if !cooling {
		t.Fatal("bad key route not cooling after probe")
	}
	rsGood := r.states.route("a", "m", "good-key-5678")
	rsGood.mu.Lock()
	goodCooling := rsGood.cooldownUntil.After(r.now())
	rsGood.mu.Unlock()
	if goodCooling {
		t.Fatal("good key route cooling after successful probe")
	}
}

func TestAlertPerRouteThreshold(t *testing.T) {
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
	p := provider("a", "http://127.0.0.1:1", []string{"k"})
	cfg := makeConfig(t, []config.Provider{p}, map[string]config.Combo{"combo:x": {Chain: chain("a/m")}})
	cfg.Alerts = config.Alerts{WebhookURL: hook.URL, Format: "generic", MinConsecutiveFailures: 3, CooldownMinutes: 60}
	r := newTestRouter(cfg)
	// Route m1 crosses threshold, m2 does not yet: exactly one alert.
	r.noteAttemptFailure("a", "m1", "transient", "down", 1)
	r.noteAttemptFailure("a", "m1", "transient", "down", 2)
	r.noteAttemptFailure("a", "m2", "transient", "down", 2)
	r.noteAttemptFailure("a", "m1", "transient", "down", 3)
	r.noteAttemptFailure("a", "m1", "transient", "down", 4) // anti-spam
	// m2 crossing later alerts separately (per-route, not per-provider).
	r.noteAttemptFailure("a", "m2", "transient", "down", 3)
	// Recovery is per-route too.
	r.noteAttemptSuccess("a", "m1")
	r.noteAttemptSuccess("a", "m1") // no repeat
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(payloads)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 3 {
		t.Fatalf("want down(m1)+down(m2)+recovered(m1), got %d: %v", len(payloads), payloads)
	}
	// Webhook sends are async; compare as a set.
	got := map[[2]string]bool{}
	for _, p := range payloads {
		got[[2]string{p["event"].(string), p["model"].(string)}] = true
	}
	for _, w := range [][2]string{{"provider_down", "m1"}, {"provider_down", "m2"}, {"provider_recovered", "m1"}} {
		if !got[w] {
			t.Fatalf("missing alert %v in %v", w, payloads)
		}
	}
}
