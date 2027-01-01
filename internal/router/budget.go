package router

import (
	"fmt"
	"sync"

	"github.com/svazerID/svazer-router/internal/config"
	"net/http"
	"time"
)

type clientKeyCtx struct{}

type budgetReservationCtx struct{}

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

// budgetReservation is an atomic hold on part of a key's daily budget,
// taken before the upstream call and settled to actual provider-reported
// tokens after. Concurrent requests reserve against the same counter, so
// they cannot all pass the check before any of them spends.
type budgetReservation struct {
	store     *usageStore
	dayKey    string
	clientKey string
	amount    int64
	once      sync.Once
}

func (res *budgetReservation) settle(now time.Time, actual int64) {
	if res == nil {
		return
	}
	res.once.Do(func() {
		res.store.mu.Lock()
		res.store.reserved[res.dayKey] -= res.amount
		if res.store.reserved[res.dayKey] <= 0 {
			delete(res.store.reserved, res.dayKey)
		}
		res.store.mu.Unlock()
		res.store.addClientTokens(now, res.clientKey, actual)
	})
}

func (res *budgetReservation) release() {
	if res == nil {
		return
	}
	res.once.Do(func() {
		res.store.mu.Lock()
		res.store.reserved[res.dayKey] -= res.amount
		if res.store.reserved[res.dayKey] <= 0 {
			delete(res.store.reserved, res.dayKey)
		}
		res.store.mu.Unlock()
	})
}

func (u *usageStore) reservedToday(now time.Time, key string) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.reserved[budgetDayKey(now, key)]
}

// estimateChatTokens approximates a chat request's spend: prompt size
// plus the requested completion cap (1024 when uncapped).
func estimateChatTokens(req *chatRequest) int64 {
	estimate := int64(len(req.fields["messages"])/4) + 1
	if v, ok := req.floatField("max_tokens"); ok && v > 0 {
		estimate += int64(v)
	} else if v, ok := req.floatField("max_completion_tokens"); ok && v > 0 {
		estimate += int64(v)
	} else {
		estimate += 1024
	}
	return estimate
}

// reserveBudget atomically holds up to estimate tokens of the key's daily
// budget. A single request may reserve the whole remainder (its actual
// spend can still cross the line once, then the next request is refused),
// but parallel requests see each other's holds and are refused with 429
// instead of collectively overshooting.
func (r *Router) reserveBudget(w http.ResponseWriter, key string, estimate int64) (*budgetReservation, bool) {
	cfg := r.cfg.Load()
	for _, meta := range cfg.Auth.KeyMeta {
		if meta.Key != key || meta.DailyTokenBudget <= 0 {
			continue
		}
		now := r.now()
		dayKey := budgetDayKey(now, key)
		r.usage.mu.Lock()
		if r.usage.reserved == nil {
			r.usage.reserved = map[string]int64{}
		}
		used := r.usage.data.ByClientKeyDay[dayKey]
		held := r.usage.reserved[dayKey]
		remaining := meta.DailyTokenBudget - used - held
		// With requests already in flight, a new one must fit its whole
		// estimate in what is left; alone, it may reserve the remainder
		// and cross the line once (next request refused).
		if remaining <= 0 || held > 0 && estimate > remaining {
			r.usage.mu.Unlock()
			w.Header().Set("Retry-After", "3600")
			writeError(w, http.StatusTooManyRequests,
				fmt.Sprintf("daily token budget exceeded for this API key (%d/%d tokens today, %d reserved by in-flight requests); resets at UTC midnight", used, meta.DailyTokenBudget, held),
				"rate_limit_error", "budget_exceeded")
			return nil, false
		}
		amount := estimate
		if amount > remaining {
			amount = remaining
		}
		if amount < 1 {
			amount = 1
		}
		r.usage.reserved[dayKey] += amount
		r.usage.mu.Unlock()
		return &budgetReservation{store: r.usage, dayKey: dayKey, clientKey: key, amount: amount}, true
	}
	return nil, true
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
