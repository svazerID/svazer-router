package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

type alertEvent struct {
	Event    string `json:"event"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Reason   string `json:"reason"`
	Message  string `json:"message"`
	Time     string `json:"time"`
}

type alertState struct {
	mu        sync.Mutex
	alerted   map[string]bool
	lastAlert map[string]time.Time
}

func newAlertState() *alertState {
	return &alertState{alerted: map[string]bool{}, lastAlert: map[string]time.Time{}}
}

func alertPayload(cfg config.Alerts, ev alertEvent) []byte {
	text := fmt.Sprintf("svazer-router: %s provider=%s model=%s reason=%s %s", ev.Event, ev.Provider, ev.Model, ev.Reason, ev.Message)
	var payload any
	switch cfg.Format {
	case "discord":
		payload = map[string]any{"content": text}
	case "telegram":
		payload = map[string]any{"chat_id": cfg.TelegramChatID, "text": text}
	default:
		payload = ev
	}
	body, _ := json.Marshal(payload)
	return body
}

func alertRouteKey(provider, model string) string { return provider + "\x00" + model }

// noteAttemptFailure fires provider_down once per route outage, only after
// the route failed MinConsecutiveFailures times in a row (default 3) — a
// single failure never alerts. Anti-spam: one alert per route until that
// route recovers, plus a cooldown between outages of the same route.
func (r *Router) noteAttemptFailure(provider, model, reason, message string, consec int) {
	cfg := r.cfg.Load().Alerts
	if cfg.WebhookURL == "" {
		return
	}
	threshold := cfg.MinConsecutiveFailures
	if threshold <= 0 {
		threshold = 3
	}
	if consec < threshold {
		return
	}
	cooldown := time.Duration(cfg.CooldownMinutes) * time.Minute
	if cooldown <= 0 {
		cooldown = time.Hour
	}
	route := alertRouteKey(provider, model)
	r.alerts.mu.Lock()
	if r.alerts.alerted[route] || !r.alerts.lastAlert[route].IsZero() && r.now().Sub(r.alerts.lastAlert[route]) < cooldown {
		r.alerts.mu.Unlock()
		return
	}
	r.alerts.alerted[route] = true
	r.alerts.lastAlert[route] = r.now()
	r.alerts.mu.Unlock()
	r.sendAlert(cfg, alertEvent{Event: "provider_down", Provider: provider, Model: model, Reason: reason, Message: message, Time: r.now().UTC().Format(time.RFC3339)})
}

func (r *Router) noteAttemptSuccess(provider, model string) {
	cfg := r.cfg.Load().Alerts
	if cfg.WebhookURL == "" {
		return
	}
	route := alertRouteKey(provider, model)
	r.alerts.mu.Lock()
	was := r.alerts.alerted[route]
	r.alerts.alerted[route] = false
	r.alerts.mu.Unlock()
	if was {
		r.sendAlert(cfg, alertEvent{Event: "provider_recovered", Provider: provider, Model: model, Time: r.now().UTC().Format(time.RFC3339)})
	}
}

func (r *Router) sendAlert(cfg config.Alerts, ev alertEvent) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WebhookURL, bytes.NewReader(alertPayload(cfg, ev)))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := r.client.Do(req)
		if err != nil {
			r.logger.Warn("alert webhook failed", "event", ev.Event, "provider", ev.Provider)
			return
		}
		resp.Body.Close()
	}()
}

func (r *Router) handleAdminAlerts(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	a := r.cfg.Load().Alerts
	writeJSON(w, http.StatusOK, map[string]any{
		"webhook_url_set": a.WebhookURL != "", "format": a.Format,
		"telegram_chat_id":         a.TelegramChatID,
		"min_consecutive_failures": a.MinConsecutiveFailures,
		"cooldown_minutes":         a.CooldownMinutes,
	})
}

func (r *Router) handleAdminAlertsUpdate(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	var in struct {
		config.Alerts
		KeepWebhookURL bool `json:"keep_webhook_url"`
	}
	if !decodeAdminBody(w, req, &in) {
		return
	}
	if !r.mutateOverlay(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		alerts := in.Alerts
		if in.KeepWebhookURL {
			alerts.WebhookURL = cfg.Alerts.WebhookURL
		}
		overlay.Alerts = &alerts
		return 0, ""
	}) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true})
}
