package router

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Usage aggregates finished requests for the dashboard. It stores counts
// only — never prompts, response content, or keys — and persists to
// <config>.usage.json (mode 0600) with throttled atomic writes. Tokens
// are whatever providers reported; a provider that reports no usage
// contributes 0, never an estimate.
type usageBucket struct {
	Requests       int64 `json:"requests"`
	OK             int64 `json:"ok"`
	Errors         int64 `json:"errors"`
	Tokens         int64 `json:"tokens"`
	LatencyTotalMs int64 `json:"latency_total_ms"`
}

type usageData struct {
	Totals         usageBucket             `json:"totals"`
	ByProvider     map[string]*usageBucket `json:"by_provider"`
	ByModel        map[string]*usageBucket `json:"by_model"`
	ByCombo        map[string]*usageBucket `json:"by_combo"`
	Hourly         map[string]*usageBucket `json:"hourly"`                      // UTC hour, RFC3339 truncated
	ByClientKeyDay map[string]int64        `json:"by_client_key_day,omitempty"` // date|keyhash -> tokens
}

type usageStore struct {
	mu       sync.Mutex
	reserved map[string]int64 // in-flight budget reservations, not persisted
	path     string
	data     usageData
	dirty    bool
	timer    *time.Timer
}

func newUsageStore(configPath string) *usageStore {
	u := &usageStore{data: usageData{
		ByProvider:     map[string]*usageBucket{},
		ByModel:        map[string]*usageBucket{},
		ByCombo:        map[string]*usageBucket{},
		Hourly:         map[string]*usageBucket{},
		ByClientKeyDay: map[string]int64{},
	}}
	if configPath == "" {
		return u
	}
	u.path = configPath + ".usage.json"
	if raw, err := os.ReadFile(u.path); err == nil {
		var loaded usageData
		if json.Unmarshal(raw, &loaded) == nil {
			u.data = loaded
			if u.data.ByProvider == nil {
				u.data.ByProvider = map[string]*usageBucket{}
			}
			if u.data.ByModel == nil {
				u.data.ByModel = map[string]*usageBucket{}
			}
			if u.data.ByCombo == nil {
				u.data.ByCombo = map[string]*usageBucket{}
			}
			if u.data.Hourly == nil {
				u.data.Hourly = map[string]*usageBucket{}
			}
			if u.data.ByClientKeyDay == nil {
				u.data.ByClientKeyDay = map[string]int64{}
			}
		}
		// A corrupt usage file starts empty rather than blocking the
		// router; usage is statistics, not configuration.
	}
	return u
}

func bucketFor(m map[string]*usageBucket, key string) *usageBucket {
	b, ok := m[key]
	if !ok {
		b = &usageBucket{}
		m[key] = b
	}
	return b
}

func (b *usageBucket) add(ok bool, tokens, latencyMs int64) {
	b.Requests++
	if ok {
		b.OK++
	} else {
		b.Errors++
	}
	b.Tokens += tokens
	b.LatencyTotalMs += latencyMs
}

// add records one finished request. requestedModel is what the client
// asked for; provider names the answering provider and upstreamModel
// is the public model name (alias or bare id).
func (u *usageStore) add(now time.Time, requestedModel, provider, upstreamModel string, isCombo, ok bool, tokens, latencyMs int64) {
	u.mu.Lock()
	u.data.Totals.add(ok, tokens, latencyMs)
	if provider != "" {
		bucketFor(u.data.ByProvider, provider).add(ok, tokens, latencyMs)
		modelKey := upstreamModel
		if modelKey == "" {
			modelKey = provider
		}
		bucketFor(u.data.ByModel, modelKey).add(ok, tokens, latencyMs)
	}
	if isCombo {
		bucketFor(u.data.ByCombo, requestedModel).add(ok, tokens, latencyMs)
	}
	hour := now.UTC().Truncate(time.Hour).Format(time.RFC3339)
	bucketFor(u.data.Hourly, hour).add(ok, tokens, latencyMs)
	// Keep hourly history bounded to roughly 90 days.
	if len(u.data.Hourly) > 24*90 {
		keys := make([]string, 0, len(u.data.Hourly))
		for k := range u.data.Hourly {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys[:len(keys)-24*90] {
			delete(u.data.Hourly, k)
		}
	}
	u.dirty = true
	if u.path != "" && u.timer == nil {
		u.timer = time.AfterFunc(2*time.Second, u.flush)
	}
	u.mu.Unlock()
}

// flush persists pending aggregates atomically. Safe to call anytime.
func (u *usageStore) flush() {
	u.mu.Lock()
	if u.timer != nil {
		u.timer.Stop()
		u.timer = nil
	}
	if u.path == "" || !u.dirty {
		u.mu.Unlock()
		return
	}
	data, err := json.Marshal(u.data)
	u.dirty = false
	path := u.path
	u.mu.Unlock()
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".usage-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if tmp.Chmod(0o600) != nil {
		tmp.Close()
		return
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return
	}
	if tmp.Close() != nil {
		return
	}
	_ = os.Rename(tmpName, path)
}

type usageBucketView struct {
	Name         string  `json:"name,omitempty"`
	Hour         string  `json:"hour,omitempty"`
	Requests     int64   `json:"requests"`
	OK           int64   `json:"ok"`
	Errors       int64   `json:"errors"`
	Tokens       int64   `json:"tokens"`
	SuccessRate  float64 `json:"success_rate"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
}

func bucketView(name string, b *usageBucket) usageBucketView {
	v := usageBucketView{Name: name}
	if b == nil {
		return v
	}
	v.Requests, v.OK, v.Errors, v.Tokens = b.Requests, b.OK, b.Errors, b.Tokens
	if b.Requests > 0 {
		v.SuccessRate = float64(b.OK) / float64(b.Requests)
		v.AvgLatencyMs = float64(b.LatencyTotalMs) / float64(b.Requests)
	}
	return v
}

func sortedBucketViews(m map[string]*usageBucket) []usageBucketView {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]usageBucketView, 0, len(names))
	for _, name := range names {
		out = append(out, bucketView(name, m[name]))
	}
	return out
}

// snapshot renders GET /admin/usage: totals, breakdowns, and the last 24
// hourly buckets (zero-filled, oldest first).
func (u *usageStore) snapshot(now time.Time) map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	hourly := make([]usageBucketView, 0, 24)
	start := now.UTC().Truncate(time.Hour).Add(-23 * time.Hour)
	for i := 0; i < 24; i++ {
		hour := start.Add(time.Duration(i) * time.Hour)
		key := hour.Format(time.RFC3339)
		v := bucketView("", u.data.Hourly[key])
		v.Hour = key
		hourly = append(hourly, v)
	}
	return map[string]any{
		"totals":      bucketView("", &u.data.Totals),
		"by_provider": sortedBucketViews(u.data.ByProvider),
		"by_model":    sortedBucketViews(u.data.ByModel),
		"by_combo":    sortedBucketViews(u.data.ByCombo),
		"hourly":      hourly,
	}
}
