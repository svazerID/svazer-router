package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
)

// Admin CRUD for the dashboard. Writes go to the overlay JSON next to the
// config file (see config.Overlay); the YAML base is never rewritten.
// Every mutation is validated as a full candidate config before the
// overlay is saved atomically, so a broken change is rejected and the
// running config keeps serving. Key values are never returned: only a
// count and a masked tail of at most 4 characters. The one exception is
// a freshly generated router key, returned exactly once at creation.

func maskedKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return "••••"
	}
	return "••••" + key[len(key)-4:]
}

func decodeAdminBody(w http.ResponseWriter, req *http.Request, out any) bool {
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body", "invalid_request_error", "bad_request")
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error(), "invalid_request_error", "bad_request")
		return false
	}
	return true
}

// mutateOverlay loads the current overlay, applies fn, validates the
// resulting full config, saves the overlay atomically, and reloads.
// fn returns an HTTP status + message to abort before anything is saved.
func (r *Router) mutateOverlay(w http.ResponseWriter, fn func(cfg *config.Config, overlay *config.Overlay) (int, string)) bool {
	return r.mutateOverlayHook(w, fn, nil)
}

// mutateOverlayHook is mutateOverlay plus a hook run after the new config
// loads but before state pruning, so renames can move runtime state
// (cooldowns, disabled keys, rotation counters) to the new name.
func (r *Router) mutateOverlayHook(w http.ResponseWriter, fn func(cfg *config.Config, overlay *config.Overlay) (int, string), afterLoad func()) bool {
	if r.configPath == "" {
		writeError(w, http.StatusBadRequest, "dashboard editing is disabled: router started without a config path", "invalid_request_error", "editing_disabled")
		return false
	}
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	current, err := config.LoadOverlay(r.configPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "overlay_invalid")
		return false
	}
	candidate := current.Clone()
	if status, msg := fn(r.cfg.Load(), candidate); status != 0 {
		writeError(w, status, msg, "invalid_request_error", "rejected")
		return false
	}
	if _, err := config.LoadWithOverlay(r.configPath, candidate); err != nil {
		writeError(w, http.StatusBadRequest, "change rejected, current config kept: "+err.Error(), "invalid_request_error", "validation_failed")
		return false
	}
	if err := config.SaveOverlay(r.configPath, candidate); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save overlay: "+err.Error(), "api_error", "save_failed")
		return false
	}
	// Reload without re-taking reloadMu (already held).
	cfg, err := config.Load(r.configPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "overlay saved but reload failed: "+err.Error(), "api_error", "reload_failed")
		return false
	}
	r.cfg.Store(cfg)
	LogGeneratedKeys(r.logger, cfg)
	if afterLoad != nil {
		afterLoad()
	}
	r.states.prune(cfg)
	r.pruneRoundRobin(cfg)
	r.logger.Info("overlay updated", "providers", len(cfg.Providers), "combos", len(cfg.Combos))
	return true
}

func removeString(list []string, value string) []string {
	out := list[:0]
	for _, v := range list {
		if v != value {
			out = append(out, v)
		}
	}
	return out
}

// --- providers -------------------------------------------------------------

type providerInput struct {
	Name           string         `json:"name"`
	Type           string         `json:"type"`
	BaseURL        string         `json:"base_url"`
	APIKeys        []string       `json:"api_keys"`
	Models         []config.Model `json:"models"`
	RPM            int            `json:"rpm"`
	MaxConcurrent  int            `json:"max_concurrent"`
	TimeoutSeconds int            `json:"timeout_seconds"`
	Weight         float64        `json:"weight"`
}

func (r *Router) providerView(p config.Provider) map[string]any {
	masked := []string{}
	keyCount := 0
	for _, k := range p.APIKeys {
		if k != "" {
			keyCount++
			masked = append(masked, maskedKey(k))
		}
	}
	now := r.now()
	ready, total := 0, len(p.Models)
	for _, m := range p.Models {
		routeReady := false
		for _, key := range p.APIKeys {
			st := r.states.route(p.Name, m.ID, key)
			st.mu.Lock()
			if !now.Before(st.cooldownUntil) {
				routeReady = true
			}
			st.mu.Unlock()
		}
		if routeReady {
			ready++
		}
	}
	health := "ready"
	if total > 0 && ready == 0 {
		health = "down"
	} else if ready < total {
		health = "degraded"
	}
	models := make([]map[string]any, 0, len(p.Models))
	for _, m := range p.Models {
		models = append(models, map[string]any{"id": m.ID, "alias": m.Alias, "capabilities": m.Capabilities})
	}
	return map[string]any{
		"name": p.Name, "type": p.Type, "base_url": p.BaseURL, "source": p.Source,
		"models": models, "rpm": p.RPM, "max_concurrent": p.MaxConcurrent,
		"timeout_seconds": p.TimeoutSeconds, "weight": p.Weight,
		"key_count": keyCount, "keys_masked": masked,
		"health": health, "routes_ready": ready, "routes_total": total, "probe": r.probeStatus(p.Name),
	}
}

func (r *Router) handleAdminProviders(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	cfg := r.cfg.Load()
	out := make([]map[string]any, 0, len(cfg.Providers))
	for _, p := range cfg.Providers {
		out = append(out, r.providerView(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out})
}

func cleanKeys(keys []string) []string {
	out := []string{}
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}

func (r *Router) handleAdminProviderCreate(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	var in providerInput
	if !decodeAdminBody(w, req, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if !r.mutateOverlay(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		if cfg.ProviderByName(in.Name) != nil {
			return http.StatusConflict, fmt.Sprintf("provider %q already exists; edit it instead", in.Name)
		}
		overlay.DeletedProviders = removeString(overlay.DeletedProviders, in.Name)
		overlay.Providers = append(overlay.Providers, config.Provider{
			Name: in.Name, Type: in.Type, BaseURL: in.BaseURL, APIKeys: cleanKeys(in.APIKeys),
			Models: in.Models, RPM: in.RPM, MaxConcurrent: in.MaxConcurrent,
			TimeoutSeconds: in.TimeoutSeconds, Weight: in.Weight,
		})
		return 0, ""
	}) {
		return
	}
	writeJSON(w, http.StatusCreated, r.providerView(*r.cfg.Load().ProviderByName(in.Name)))
}

func (r *Router) handleAdminProviderUpdate(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	name := req.PathValue("name")
	var in providerInput
	if !decodeAdminBody(w, req, &in) {
		return
	}
	newName := strings.TrimSpace(in.Name)
	if newName == "" {
		newName = name
	}
	if !validEntityName(newName) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("provider name %q is invalid (letters, digits, - _ . : only, no slash or spaces)", newName), "invalid_request_error", "bad_name")
		return
	}
	var afterLoad func()
	if newName != name {
		afterLoad = func() { r.states.renameProvider(name, newName) }
	}
	if !r.mutateOverlayHook(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		existing := cfg.ProviderByName(name)
		if existing == nil {
			return http.StatusNotFound, fmt.Sprintf("provider %q not found", name)
		}
		if newName != name && cfg.ProviderByName(newName) != nil {
			return http.StatusConflict, fmt.Sprintf("provider %q already exists; pick another name", newName)
		}
		updated := config.Provider{
			Name: newName, Type: in.Type, BaseURL: in.BaseURL, Models: in.Models,
			RPM: in.RPM, MaxConcurrent: in.MaxConcurrent,
			TimeoutSeconds: in.TimeoutSeconds, Weight: in.Weight,
		}
		// The overlay entry currently stored under the old name, if any.
		var stored *config.Provider
		for i := range overlay.Providers {
			if overlay.Providers[i].Name == name {
				stored = &overlay.Providers[i]
			}
		}
		if updated.Type == "" {
			updated.Type = existing.Type
		}
		if stored != nil {
			// Fields the form does not carry survive the edit/rename.
			updated.Headers = stored.Headers
			updated.StreamIdleTimeoutSeconds = stored.StreamIdleTimeoutSeconds
		}
		keys := cleanKeys(in.APIKeys)
		switch {
		case len(keys) > 0:
			updated.APIKeys = keys
		case stored != nil:
			// Preserve overlay keys / base-key inheritance already stored.
			updated.APIKeys = stored.APIKeys
			updated.KeepBaseKeys = stored.KeepBaseKeys
			updated.KeepKeysFrom = stored.KeepKeysFrom
			if updated.KeepBaseKeys && updated.KeepKeysFrom == "" && newName != name {
				// Was inheriting from the same-named base provider;
				// after the rename it must keep pointing at that base.
				updated.KeepKeysFrom = name
			}
		default:
			// Empty key field on a base provider: keep base keys by
			// reference, never copy them into the overlay. On rename
			// the reference keeps pointing at the old base name.
			updated.KeepBaseKeys = true
			if newName != name {
				updated.KeepKeysFrom = name
			}
		}
		kept := overlay.Providers[:0]
		for _, p := range overlay.Providers {
			if p.Name != name && p.Name != newName {
				kept = append(kept, p)
			}
		}
		overlay.Providers = append(kept, updated)
		if newName != name {
			// Hide the old base entry; un-hide the new name in case a
			// previously deleted base provider used it.
			if !containsString(overlay.DeletedProviders, name) {
				overlay.DeletedProviders = append(overlay.DeletedProviders, name)
			}
			overlay.DeletedProviders = removeString(overlay.DeletedProviders, newName)
			rewriteChainsForRename(cfg, overlay, name, newName)
		}
		return 0, ""
	}, afterLoad) {
		return
	}
	writeJSON(w, http.StatusOK, r.providerView(*r.cfg.Load().ProviderByName(newName)))
}

// rewriteChainsForRename points every combo chain entry written as
// "old/model" at "new/model". Entries written as a public model name
// (alias or bare id) keep their written form: the public name does not
// change on a provider rename. Combos that change are materialized into
// the overlay, including combos that only existed in the base YAML.
func rewriteChainsForRename(cfg *config.Config, overlay *config.Overlay, oldName, newName string) {
	if overlay.Combos == nil {
		overlay.Combos = map[string]config.Combo{}
	}
	for _, comboName := range cfg.SortedComboNames() {
		combo := cfg.Combos[comboName]
		changed := false
		chain := make([]config.ChainEntry, len(combo.Chain))
		for i, e := range combo.Chain {
			chain[i] = e
			if rest, ok := strings.CutPrefix(e.Route, oldName+"/"); ok {
				chain[i].Route = newName + "/" + rest
				changed = true
			}
		}
		if changed {
			overlay.Combos[comboName] = config.Combo{Strategy: combo.Strategy, Chain: chain}
			overlay.DeletedCombos = removeString(overlay.DeletedCombos, comboName)
		}
	}
}

func (r *Router) handleAdminProviderDelete(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	name := req.PathValue("name")
	if !r.mutateOverlay(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		if cfg.ProviderByName(name) == nil {
			return http.StatusNotFound, fmt.Sprintf("provider %q not found", name)
		}
		var usedBy []string
		for _, comboName := range cfg.SortedComboNames() {
			for _, e := range cfg.Combos[comboName].Chain {
				if e.Provider == name {
					usedBy = append(usedBy, comboName)
					break
				}
			}
		}
		if len(usedBy) > 0 {
			return http.StatusConflict, fmt.Sprintf("provider %q is still used by combo(s): %s — remove it from those chains first", name, strings.Join(usedBy, ", "))
		}
		kept := overlay.Providers[:0]
		for _, p := range overlay.Providers {
			if p.Name != name {
				kept = append(kept, p)
			}
		}
		overlay.Providers = kept
		// Hide the base entry too (harmless if it was overlay-only).
		if !containsString(overlay.DeletedProviders, name) {
			overlay.DeletedProviders = append(overlay.DeletedProviders, name)
		}
		return 0, ""
	}) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

// validEntityName checks a provider/combo name being created or renamed
// to: one safe token, no slash (slash separates provider from model in
// legacy routes) and no spaces.
func validEntityName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '-' || c == ':'
		if !ok {
			return false
		}
	}
	c := name[0]
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func containsString(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

// handleAdminProviderTest fetches {base_url}/models server-side so the
// dashboard form can import model ids. Redirects are not followed (the
// shared client already refuses them) and the key is never echoed.
func (r *Router) handleAdminProviderTest(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	var in struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
		Type    string `json:"type"`
	}
	if !decodeAdminBody(w, req, &in) {
		return
	}
	base := strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		writeError(w, http.StatusBadRequest, "base_url must be an http(s) URL without credentials", "invalid_request_error", "bad_base_url")
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "bad_base_url")
		return
	}
	upstreamReq.Header.Set("Accept", "application/json")
	switch in.Type {
	case "anthropic":
		upstreamReq.Header.Set("x-api-key", in.APIKey)
		upstreamReq.Header.Set("anthropic-version", "2023-06-01")
	case "gemini":
		upstreamReq.Header.Set("x-goog-api-key", in.APIKey)
	default:
		if in.APIKey != "" {
			upstreamReq.Header.Set("Authorization", "Bearer "+in.APIKey)
		}
	}
	resp, err := r.client.Do(upstreamReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "could not reach provider: connection failed or timed out after 10s", "api_error", "provider_unreachable")
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message, _ := parseUpstreamError(body)
		detail := fmt.Sprintf("provider returned HTTP %d", resp.StatusCode)
		if message != "" {
			detail += ": " + sanitizeMessage(message, []string{in.APIKey})
		}
		writeError(w, http.StatusBadGateway, detail, "api_error", "provider_error")
		return
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		writeError(w, http.StatusBadGateway, "provider /models did not return OpenAI-shaped JSON", "api_error", "provider_error")
		return
	}
	models := []string{}
	for _, m := range parsed.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	for _, m := range parsed.Models { // Gemini shape: models/gemini-…
		if name := strings.TrimPrefix(m.Name, "models/"); name != "" {
			models = append(models, name)
		}
	}
	sort.Strings(models)
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

// --- combos ----------------------------------------------------------------

type comboInput struct {
	Name     string              `json:"name"`
	Strategy string              `json:"strategy"`
	Chain    []config.ChainEntry `json:"chain"`
}

func comboView(name string, combo config.Combo) map[string]any {
	chain := make([]map[string]any, 0, len(combo.Chain))
	for _, e := range combo.Chain {
		chain = append(chain, map[string]any{"route": e.Route, "priority": e.Priority, "weight": e.Weight})
	}
	return map[string]any{"name": name, "strategy": combo.Strategy, "source": combo.Source, "chain": chain}
}

func (r *Router) handleAdminCombos(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	cfg := r.cfg.Load()
	out := []map[string]any{}
	for _, name := range cfg.SortedComboNames() {
		out = append(out, comboView(name, cfg.Combos[name]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"combos": out})
}

func (r *Router) saveCombo(w http.ResponseWriter, name string, in comboInput, create bool) {
	r.saveComboAs(w, name, name, in, create)
}

// saveComboAs saves a combo under newName; oldName differs on rename, in
// which case the old entry is removed (overlay) or hidden (base YAML via
// deleted_combos) and the rotation counter moves to the new name.
func (r *Router) saveComboAs(w http.ResponseWriter, oldName, newName string, in comboInput, create bool) {
	var afterLoad func()
	if oldName != newName {
		afterLoad = func() {
			r.rrMu.Lock()
			defer r.rrMu.Unlock()
			if n, ok := r.rr[oldName]; ok {
				r.rr[newName] = n
				delete(r.rr, oldName)
			}
		}
	}
	if !r.mutateOverlayHook(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		_, exists := cfg.Combos[oldName]
		if create && exists {
			return http.StatusConflict, fmt.Sprintf("combo %q already exists; edit it instead", oldName)
		}
		if !create && !exists {
			return http.StatusNotFound, fmt.Sprintf("combo %q not found", oldName)
		}
		if newName != oldName {
			if _, taken := cfg.Combos[newName]; taken {
				return http.StatusConflict, fmt.Sprintf("combo %q already exists; pick another name", newName)
			}
		}
		if overlay.Combos == nil {
			overlay.Combos = map[string]config.Combo{}
		}
		if newName != oldName {
			delete(overlay.Combos, oldName)
			if !containsString(overlay.DeletedCombos, oldName) {
				overlay.DeletedCombos = append(overlay.DeletedCombos, oldName)
			}
		}
		overlay.DeletedCombos = removeString(overlay.DeletedCombos, newName)
		overlay.Combos[newName] = config.Combo{Strategy: in.Strategy, Chain: in.Chain}
		return 0, ""
	}, afterLoad) {
		return
	}
	status := http.StatusOK
	if create {
		status = http.StatusCreated
	}
	writeJSON(w, status, comboView(newName, r.cfg.Load().Combos[newName]))
}

func (r *Router) handleAdminComboCreate(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	var in comboInput
	if !decodeAdminBody(w, req, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		writeError(w, http.StatusBadRequest, "combo name is required", "invalid_request_error", "bad_request")
		return
	}
	if !validEntityName(in.Name) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("combo name %q is invalid (letters, digits, - _ . : only, no slash or spaces)", in.Name), "invalid_request_error", "bad_name")
		return
	}
	r.saveCombo(w, in.Name, in, true)
}

func (r *Router) handleAdminComboUpdate(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	name := req.PathValue("name")
	var in comboInput
	if !decodeAdminBody(w, req, &in) {
		return
	}
	newName := strings.TrimSpace(in.Name)
	if newName == "" {
		newName = name
	}
	if !validEntityName(newName) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("combo name %q is invalid (letters, digits, - _ . : only, no slash or spaces)", newName), "invalid_request_error", "bad_name")
		return
	}
	r.saveComboAs(w, name, newName, in, false)
}

func (r *Router) handleAdminComboDelete(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	name := req.PathValue("name")
	if !r.mutateOverlay(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		if _, ok := cfg.Combos[name]; !ok {
			return http.StatusNotFound, fmt.Sprintf("combo %q not found", name)
		}
		delete(overlay.Combos, name)
		if !containsString(overlay.DeletedCombos, name) {
			overlay.DeletedCombos = append(overlay.DeletedCombos, name)
		}
		return 0, ""
	}) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

// --- usage + playground ------------------------------------------------------

func (r *Router) handleAdminUsage(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	writeJSON(w, http.StatusOK, r.usage.snapshot(r.now()))
}

// handleAdminPlayground runs one chat through the exact routing path
// (fallback, cooldowns, key rotation, request log, usage) and returns
// the answer plus who served it. Content is returned to the admin who
// asked and stored nowhere.
func (r *Router) handleAdminPlayground(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body", "invalid_request_error", "bad_request")
		return
	}
	chatReq, err := parseChatRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "bad_request")
		return
	}
	chatReq.stream = false
	if _, ok := chatReq.fields["messages"]; !ok {
		writeError(w, http.StatusBadRequest, "messages is required", "invalid_request_error", "bad_request")
		return
	}
	started := time.Now()
	requestID := newRequestID()
	rec := httptest.NewRecorder()
	r.serveChat(rec, req, chatReq, requestID, started)
	result := rec.Result()
	respBody, _ := io.ReadAll(result.Body)
	attempts := 0
	fmt.Sscan(result.Header.Get("X-Router-Attempts"), &attempts)
	if result.StatusCode < 200 || result.StatusCode >= 300 {
		var parsed struct {
			Error struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(respBody, &parsed)
		message := parsed.Error.Message
		if message == "" {
			message = fmt.Sprintf("routing failed with HTTP %d", result.StatusCode)
		}
		writeJSON(w, result.StatusCode, map[string]any{"error": map[string]any{
			"message": message, "code": parsed.Error.Code, "attempts": attempts,
		}})
		return
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	content := ""
	if len(parsed.Choices) > 0 {
		content = parsed.Choices[0].Message.Content
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"content":    content,
		"provider":   result.Header.Get("X-Router-Provider"),
		"model":      result.Header.Get("X-Router-Model"),
		"attempts":   attempts,
		"latency_ms": time.Since(started).Milliseconds(),
		"tokens":     usageTokens(parsed.Usage),
	})
}

// --- API keys ----------------------------------------------------------------

func baseKeyID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "base-" + hex.EncodeToString(sum[:4])
}

func (r *Router) handleAdminKeys(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	cfg := r.cfg.Load()
	out := []map[string]any{}
	for _, meta := range cfg.Auth.KeyMeta {
		id := meta.ID
		if id == "" {
			id = baseKeyID(meta.Key)
		}
		used := r.usage.clientTokensToday(r.now(), meta.Key)
		reserved := r.usage.reservedToday(r.now(), meta.Key)
		remaining := int64(-1)
		if meta.DailyTokenBudget > 0 {
			remaining = meta.DailyTokenBudget - used - reserved
			if remaining < 0 {
				remaining = 0
			}
		}
		out = append(out, map[string]any{
			"id": id, "label": meta.Label, "source": meta.Source,
			"masked": maskedKey(meta.Key), "created_at": meta.CreatedAt,
			"daily_token_budget": meta.DailyTokenBudget, "used_today": used, "reserved_today": reserved, "remaining_today": remaining,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

func (r *Router) handleAdminKeyCreate(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	var in struct {
		Label            string `json:"label"`
		DailyTokenBudget int64  `json:"daily_token_budget"`
	}
	if req.ContentLength > 0 && !decodeAdminBody(w, req, &in) {
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		writeError(w, http.StatusInternalServerError, "could not generate key", "api_error", "keygen_failed")
		return
	}
	key := "sk-svazer-" + base64.RawURLEncoding.EncodeToString(raw)
	idBytes := make([]byte, 6)
	_, _ = rand.Read(idBytes)
	id := "key-" + hex.EncodeToString(idBytes)
	createdAt := r.now().UTC().Format(time.RFC3339)
	if !r.mutateOverlay(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		overlay.RouterKeys = append(overlay.RouterKeys, config.OverlayKey{
			ID: id, Label: strings.TrimSpace(in.Label), Key: key, CreatedAt: createdAt, DailyTokenBudget: in.DailyTokenBudget,
		})
		return 0, ""
	}) {
		return
	}
	// Returned exactly once; listings only ever show the masked tail.
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": id, "label": strings.TrimSpace(in.Label), "key": key, "created_at": createdAt,
	})
}

func (r *Router) handleAdminKeyDelete(w http.ResponseWriter, req *http.Request) {
	if !r.authorizeAdmin(w, req) {
		return
	}
	id := req.PathValue("id")
	if !r.mutateOverlay(w, func(cfg *config.Config, overlay *config.Overlay) (int, string) {
		for _, meta := range cfg.Auth.KeyMeta {
			metaID := meta.ID
			if metaID == "" {
				metaID = baseKeyID(meta.Key)
			}
			if metaID == id && meta.Source == "base" {
				return http.StatusBadRequest, "this key comes from the YAML config (auth.router_keys) and cannot be revoked from the dashboard; remove it from the config file and reload"
			}
			if metaID == id && meta.Source == "generated" {
				return http.StatusBadRequest, "this key was generated on first run and lives in the keys file next to the config; set auth.router_keys in the config (or delete the keys file while stopped) to replace it"
			}
		}
		kept := overlay.RouterKeys[:0]
		found := false
		for _, k := range overlay.RouterKeys {
			if k.ID == id {
				found = true
				continue
			}
			kept = append(kept, k)
		}
		if !found {
			return http.StatusNotFound, fmt.Sprintf("key %q not found", id)
		}
		overlay.RouterKeys = kept
		return 0, ""
	}) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": id})
}
