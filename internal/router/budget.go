package router

import (
	"fmt"

	"github.com/svazerID/svazer-router/internal/config"
	"net/http"
	"time"
)

type clientKeyCtx struct{}

func budgetDayKey(now time.Time, key string) string {
	return now.UTC().Format("2006-01-02") + "|" + keyHash(key)
}

func (u *usageStore) clientTokensToday(now time.Time, key string) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.data.ByClientKeyDay[budgetDayKey(now, key)]
}

func (u *usageStore) addClientTokens(now time.Time, key string, tokens int64) {
	if key == "" || tokens <= 0 {
		return
	}
	u.mu.Lock()
	if u.data.ByClientKeyDay == nil {
		u.data.ByClientKeyDay = map[string]int64{}
	}
	u.data.ByClientKeyDay[budgetDayKey(now, key)] += tokens
	// Bound history to ~90 days of keys.
	if len(u.data.ByClientKeyDay) > 10000 {
		cutoff := now.UTC().AddDate(0, 0, -90).Format("2006-01-02")
		for k := range u.data.ByClientKeyDay {
			if k[:10] < cutoff {
				delete(u.data.ByClientKeyDay, k)
			}
		}
	}
	u.dirty = true
	if u.path != "" && u.timer == nil {
		u.timer = time.AfterFunc(2*time.Second, u.flush)
	}
	u.mu.Unlock()
}

// checkBudget rejects a request whose client key already spent its daily
// token budget. Usage is provider-reported tokens; a request that crosses
// the line mid-flight completes, the next one is refused.
func (r *Router) checkBudget(w http.ResponseWriter, key string) bool {
	cfg := r.cfg.Load()
	for _, meta := range cfg.Auth.KeyMeta {
		if meta.Key == key && meta.DailyTokenBudget > 0 {
			used := r.usage.clientTokensToday(r.now(), key)
			if used >= meta.DailyTokenBudget {
				w.Header().Set("Retry-After", "3600")
				writeError(w, http.StatusTooManyRequests,
					fmt.Sprintf("daily token budget exceeded for this API key (%d/%d tokens today); resets at UTC midnight", used, meta.DailyTokenBudget),
					"rate_limit_error", "budget_exceeded")
				return false
			}
		}
	}
	return true
}

func (r *Router) handleAdminKeyBudget(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	id := req.PathValue("id")
	var in struct {
		DailyTokenBudget int64 `json:"daily_token_budget"`
	}
	if !decodeAdminBody(w, req, &in) {
		return
	}
	if in.DailyTokenBudget < 0 {
		writeError(w, http.StatusBadRequest, "daily_token_budget must not be negative (0 = unlimited)", "invalid_request_error", "bad_budget")
		return
	}
	if !r.mutateOverlay(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		for i := range overlay.RouterKeys {
			if overlay.RouterKeys[i].ID == id {
				overlay.RouterKeys[i].DailyTokenBudget = in.DailyTokenBudget
				return 0, ""
			}
		}
		return http.StatusNotFound, "key not found or not a dashboard key; budgets apply to dashboard-created keys"
	}) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "daily_token_budget": in.DailyTokenBudget})
}
