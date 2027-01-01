// Package config loads and validates the Svazer Router YAML configuration.
//
// Secrets never live in the YAML file itself: any key value may reference an
// environment variable with ${NAME} syntax, and loading fails fast when a
// referenced variable is missing so a half-configured router never starts.
package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Default values applied when the config leaves a field unset.
const (
	DefaultAddr           = "127.0.0.1:8787"
	DefaultMaxBodyMB      = 10
	DefaultTimeoutSeconds = 120
	// DefaultStreamIdleTimeoutSeconds bounds the gap between stream chunks
	// after the first event, so a stalled provider cannot hold a client
	// connection and concurrency slot forever.
	DefaultStreamIdleTimeoutSeconds = 120
)

// Valid capability names a model may declare.
var validCapabilities = map[string]bool{
	"vision": true,
	"tools":  true,
	"json":   true,
}

// Config is the fully validated runtime configuration.
type Config struct {
	Server    Server           `yaml:"server"`
	Auth      Auth             `yaml:"auth"`
	Providers []Provider       `yaml:"providers"`
	Combos    map[string]Combo `yaml:"combos"`
	Alerts    Alerts           `yaml:"alerts"`

	// LoadedAt is when this config was loaded; set by Load, not from YAML.
	LoadedAt time.Time `yaml:"-"`
	// Path is the file this config came from; set by Load, not from YAML.
	Path string `yaml:"-"`
	// Overlay is the dashboard overlay merged into this config, if any.
	Overlay *Overlay `yaml:"-"`
	// GeneratedKeys is set only when this Load generated a missing
	// admin/router key on first run, so the caller prints it once.
	GeneratedKeys *GeneratedKeys `yaml:"-"`
}

// Alerts configures provider down/recovered webhook notifications.
type Alerts struct {
	WebhookURL             string `yaml:"webhook_url" json:"webhook_url,omitempty"`
	Format                 string `yaml:"format" json:"format,omitempty"` // generic|discord|telegram
	TelegramChatID         string `yaml:"telegram_chat_id" json:"telegram_chat_id,omitempty"`
	MinConsecutiveFailures int    `yaml:"min_consecutive_failures" json:"min_consecutive_failures,omitempty"`
	CooldownMinutes        int    `yaml:"cooldown_minutes" json:"cooldown_minutes,omitempty"`
}

// Server holds HTTP listener settings.
type Server struct {
	Addr      string `yaml:"addr"`
	MaxBodyMB int    `yaml:"max_body_mb"`
	// HealthProbeSeconds >0 enables scheduled provider probes.
	HealthProbeSeconds int `yaml:"health_probe_seconds"`
}

// Auth holds the router's own credentials. RouterKeys authenticate API
// clients; AdminKey separately guards /admin/* endpoints.
type Auth struct {
	RouterKeys  []string `yaml:"router_keys"`
	AdminKey    string   `yaml:"admin_key"`
	AllowNoAuth bool     `yaml:"allow_no_auth"`

	// KeyMeta parallels RouterKeys with source/label after overlay merge.
	KeyMeta []RouterKeyMeta `yaml:"-"`
}

// RouterKeyMeta describes one router API key and where it came from.
type RouterKeyMeta struct {
	ID               string
	Label            string
	Source           string // "base" or "overlay"
	Key              string
	CreatedAt        string
	DailyTokenBudget int64 // 0 = unlimited
}

// Provider is one upstream OpenAI-compatible API.
type Provider struct {
	Name string `yaml:"name" json:"name"`
	// Type is the upstream wire format: "openai" (default), "anthropic"
	// (/v1/messages) or "gemini" (generateContent). Clients always speak
	// OpenAI format; native providers are translated both ways.
	Type           string   `yaml:"type" json:"type,omitempty"`
	BaseURL        string   `yaml:"base_url" json:"base_url"`
	APIKeys        []string `yaml:"api_keys" json:"api_keys,omitempty"`
	Models         []Model  `yaml:"models" json:"models"`
	RPM            int      `yaml:"rpm" json:"rpm,omitempty"`
	MaxConcurrent  int      `yaml:"max_concurrent" json:"max_concurrent,omitempty"`
	TimeoutSeconds int      `yaml:"timeout_seconds" json:"timeout_seconds,omitempty"`
	// StreamIdleTimeoutSeconds is the max gap between stream chunks after
	// the first event before the router ends the stream (default 120).
	StreamIdleTimeoutSeconds int               `yaml:"stream_idle_timeout_seconds" json:"stream_idle_timeout_seconds,omitempty"`
	Weight                   float64           `yaml:"weight" json:"weight,omitempty"`
	Headers                  map[string]string `yaml:"headers" json:"headers,omitempty"`

	// KeepBaseKeys is overlay-only: inherit the base provider's keys
	// instead of storing copies of them in the overlay file.
	KeepBaseKeys bool `yaml:"-" json:"keep_base_keys,omitempty"`
	// KeepKeysFrom is overlay-only: the base provider whose keys (and
	// headers / stream idle timeout) this entry inherits. It differs
	// from Name after a dashboard rename of a base provider, so the
	// base keys keep working without ever being copied into the overlay.
	KeepKeysFrom string `yaml:"-" json:"keep_keys_from,omitempty"`
	// Source is "base" or "overlay" after overlay merge.
	Source string `yaml:"-" json:"-"`

	// anonymousKey marks the placeholder key Validate adds to a
	// keyless provider, so validating twice (before/after generated
	// auth keys are applied) does not reject its own placeholder.
	// An explicit empty key in YAML still errors.
	anonymousKey bool
}

// Model is one upstream model. In YAML it may be a plain string or an object
// with declared capabilities. Empty Capabilities means "unknown": the router
// still tries the model for any request.
type Model struct {
	ID string `yaml:"id" json:"id"`
	// Alias is an optional unique call name for this model, e.g.
	// "deepseek-flash" for dl/deepseek/deepseek-v4.1-flash-1214, so
	// clients never fight over long or colliding upstream ids. The real
	// provider/model route keeps working alongside the alias.
	Alias        string   `yaml:"alias" json:"alias,omitempty"`
	Capabilities []string `yaml:"capabilities" json:"capabilities,omitempty"`
}

// UnmarshalJSON accepts either "model-id" or {id, alias, capabilities}.
func (m *Model) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &m.ID)
	}
	type plain Model
	return json.Unmarshal(data, (*plain)(m))
}

// checkMappingKeys rejects unknown fields in an object-form YAML node.
// KnownFields on the top-level decoder does not reach inside custom
// unmarshalers, so a typo like "capabilites:" would otherwise be silently
// ignored and the intended setting quietly lost.
func checkMappingKeys(value *yaml.Node, what string, allowed ...string) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("%s must be a string or an object with fields %s",
			what, strings.Join(allowed, ", "))
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		ok := false
		for _, name := range allowed {
			if key == name {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("%s: unknown field %q (valid: %s)",
				what, key, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// UnmarshalYAML accepts either "model-id" or {id: model-id, alias: name, capabilities: [...]}.
func (m *Model) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		m.ID = value.Value
		return nil
	}
	if err := checkMappingKeys(value, "model", "id", "alias", "capabilities"); err != nil {
		return err
	}
	type plain Model
	return value.Decode((*plain)(m))
}

// HasCapability reports whether the model declares the given capability.
func (m Model) HasCapability(capability string) bool {
	for _, c := range m.Capabilities {
		if c == capability {
			return true
		}
	}
	return false
}

// Combo is a virtual model: an ordered chain of provider/model routes.
type Combo struct {
	Strategy string       `yaml:"strategy" json:"strategy"`
	Chain    []ChainEntry `yaml:"chain" json:"chain"`

	// Source is "base" or "overlay" after overlay merge.
	Source string `yaml:"-" json:"-"`
}

// ChainEntry is one route in a combo chain. In YAML it may be a plain
// "provider/model" string or an object {route, priority, weight}. The model
// part may itself contain slashes; only the first slash separates provider.
type ChainEntry struct {
	Route       string  `yaml:"route" json:"route"`
	Priority    int     `yaml:"priority" json:"priority"`
	Weight      float64 `yaml:"weight" json:"weight,omitempty"`
	HasPriority bool    `yaml:"-" json:"has_priority,omitempty"`
	Provider    string  `yaml:"-" json:"-"`
	Model       string  `yaml:"-" json:"-"`
}

// UnmarshalJSON accepts either "provider/model" or {route, priority, weight}.
func (e *ChainEntry) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &e.Route)
	}
	var raw struct {
		Route       string  `json:"route"`
		Priority    *int    `json:"priority"`
		Weight      float64 `json:"weight"`
		HasPriority bool    `json:"has_priority"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	e.Route, e.Weight, e.HasPriority = raw.Route, raw.Weight, raw.HasPriority
	if raw.Priority != nil {
		e.Priority = *raw.Priority
		e.HasPriority = true
	}
	return nil
}

// UnmarshalYAML accepts either "provider/model" or an object form.
func (e *ChainEntry) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		e.Route = value.Value
		return nil
	}
	if err := checkMappingKeys(value, "chain entry", "route", "priority", "weight"); err != nil {
		return err
	}
	var raw struct {
		Route    string  `yaml:"route"`
		Priority *int    `yaml:"priority"`
		Weight   float64 `yaml:"weight"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	e.Route = raw.Route
	e.Weight = raw.Weight
	if raw.Priority != nil {
		e.Priority = *raw.Priority
		e.HasPriority = true
	}
	return nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${NAME} references. A missing variable is an error:
// silently sending an empty key upstream would only produce confusing 401s.
func expandEnv(value, field string) (string, error) {
	var missing string
	out := envRef.ReplaceAllStringFunc(value, func(ref string) string {
		name := envRef.FindStringSubmatch(ref)[1]
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = name
			return ref
		}
		return v
	})
	if missing != "" {
		return "", fmt.Errorf("%s: environment variable %s is not set", field, missing)
	}
	if strings.Contains(out, "${") {
		return "", fmt.Errorf("%s: malformed environment reference in %q", field, value)
	}
	return out, nil
}

// Load reads, expands, merges the dashboard overlay (if present), and
// validates the config file at path. When the config provides no admin
// key and/or no router key, the missing key is read from
// <config>.keys.json, generating and storing it there (mode 0600) on
// first run; cfg.GeneratedKeys then reports what was created so the
// caller can print it exactly once. A config with both keys never
// touches the keys file.
func Load(path string) (*Config, error) {
	overlay, err := LoadOverlay(path)
	if err != nil {
		return nil, err
	}
	return loadWithOverlay(path, overlay, modeGenerate)
}

// LoadForCheck validates the config the way serving would — including
// keys already stored in <config>.keys.json, and a minimal config that
// would generate its keys on first serve — without writing anything
// or printing a secret. The returned config is for inspection only;
// do not serve with it.
func LoadForCheck(path string) (*Config, error) {
	overlay, err := LoadOverlay(path)
	if err != nil {
		return nil, err
	}
	return loadWithOverlay(path, overlay, modeCheck)
}

// LoadWithOverlay is Load with a caller-supplied overlay, so the
// dashboard can validate a candidate overlay fully before saving it.
// Stored generated keys are applied so validation matches the live
// config, but a candidate check never generates or writes keys.
func LoadWithOverlay(path string, overlay *Overlay) (*Config, error) {
	return loadWithOverlay(path, overlay, modeCandidate)
}

func loadWithOverlay(path string, overlay *Overlay, mode loadMode) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.Path = path
	cfg.LoadedAt = time.Now()
	if err := cfg.expandSecrets(); err != nil {
		return nil, err
	}
	if err := ValidateOverlayShape(overlay); err != nil {
		return nil, err
	}
	mergeOverlay(&cfg, overlay)
	// Validate everything else before generating keys, so a broken
	// config never creates a keys file (or prints a secret) on its
	// way to failing.
	if err := cfg.validate(true); err != nil {
		return nil, err
	}
	if err := cfg.applyKeys(mode); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) expandSecrets() error {
	for i, k := range c.Auth.RouterKeys {
		v, err := expandEnv(k, fmt.Sprintf("auth.router_keys[%d]", i))
		if err != nil {
			return err
		}
		c.Auth.RouterKeys[i] = v
	}
	if c.Auth.AdminKey != "" {
		v, err := expandEnv(c.Auth.AdminKey, "auth.admin_key")
		if err != nil {
			return err
		}
		c.Auth.AdminKey = v
	}
	for i := range c.Providers {
		p := &c.Providers[i]
		for j, k := range p.APIKeys {
			v, err := expandEnv(k, fmt.Sprintf("providers[%s].api_keys[%d]", p.Name, j))
			if err != nil {
				return err
			}
			p.APIKeys[j] = v
		}
		for name, v := range p.Headers {
			expanded, err := expandEnv(v, fmt.Sprintf("providers[%s].headers[%s]", p.Name, name))
			if err != nil {
				return err
			}
			p.Headers[name] = expanded
		}
	}
	return nil
}

// validateAddr checks server.addr is a host:port pair with a numeric port
// in range, so -check catches a broken address before listen time. The host
// may be empty (all interfaces), a hostname, or an IP (IPv6 in brackets).
func validateAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("server.addr %q is not a valid host:port address: %w", addr, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("server.addr %q: port must be a number between 0 and 65535", addr)
	}
	return nil
}

// Validate checks the whole config and applies defaults. It is also safe to
// call on a Config built in code (tests, embedding).
func (c *Config) Validate() error { return c.validate(false) }

// validate is Validate plus, when allowMissingKeys is set, tolerance
// for a not-yet-generated router key (see loadWithOverlay).
func (c *Config) validate(allowMissingKeys bool) error {
	if c.Server.Addr == "" {
		c.Server.Addr = DefaultAddr
	}
	if err := validateAddr(c.Server.Addr); err != nil {
		return err
	}
	if c.Server.MaxBodyMB < 0 {
		return fmt.Errorf("server.max_body_mb must not be negative")
	}
	if c.Server.MaxBodyMB > 1024 {
		return fmt.Errorf("server.max_body_mb must not exceed 1024")
	}
	if c.Server.HealthProbeSeconds < 0 || c.Server.HealthProbeSeconds > 86400 {
		return fmt.Errorf("server.health_probe_seconds must be between 0 (off) and 86400")
	}
	switch c.Alerts.Format {
	case "", "generic", "discord", "telegram":
	default:
		return fmt.Errorf("alerts.format %q unknown (valid: generic, discord, telegram)", c.Alerts.Format)
	}
	if c.Alerts.WebhookURL != "" {
		u, err := url.Parse(c.Alerts.WebhookURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("alerts.webhook_url must be an http(s) URL")
		}
	}
	if c.Server.MaxBodyMB == 0 {
		c.Server.MaxBodyMB = DefaultMaxBodyMB
	}
	for i, k := range c.Auth.RouterKeys {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("auth.router_keys[%d] is empty", i)
		}
	}
	if len(c.Auth.RouterKeys) == 0 && !c.Auth.AllowNoAuth && !allowMissingKeys {
		return fmt.Errorf("auth.router_keys is empty: set at least one key, or set auth.allow_no_auth: true to run without authentication (not recommended)")
	}
	if c.Auth.AdminKey != "" {
		for _, k := range c.Auth.RouterKeys {
			if c.Auth.AdminKey == k {
				return fmt.Errorf("auth.admin_key must differ from every auth.router_keys entry, otherwise any API client also holds admin access")
			}
		}
	}
	if len(c.Providers) == 0 {
		return fmt.Errorf("at least one provider is required")
	}
	if len(c.Combos) == 0 {
		return fmt.Errorf("at least one combo is required")
	}

	providers := make(map[string]*Provider, len(c.Providers))
	for i := range c.Providers {
		p := &c.Providers[i]
		if err := validateProvider(p); err != nil {
			return err
		}
		if _, dup := providers[p.Name]; dup {
			return fmt.Errorf("duplicate provider name %q", p.Name)
		}
		providers[p.Name] = p
	}

	if err := c.validatePublicNames(); err != nil {
		return err
	}

	// Sort combo names so validation errors are deterministic.
	names := make([]string, 0, len(c.Combos))
	for name := range c.Combos {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		combo := c.Combos[name]
		if err := validateCombo(name, &combo, providers, c); err != nil {
			return err
		}
		c.Combos[name] = combo
	}
	return nil
}

func validateProvider(p *Provider) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("provider name is empty")
	}
	if strings.Contains(p.Name, "/") {
		return fmt.Errorf("provider %q: name must not contain '/'", p.Name)
	}
	switch p.Type {
	case "", "openai":
		p.Type = "openai"
	case "anthropic", "gemini":
	default:
		return fmt.Errorf("provider %q: unknown type %q (valid: openai, anthropic, gemini)", p.Name, p.Type)
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil {
		return fmt.Errorf("provider %q: invalid base_url: %w", p.Name, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("provider %q: base_url must start with http:// or https://", p.Name)
	}
	if u.Host == "" {
		return fmt.Errorf("provider %q: base_url has no host", p.Name)
	}
	if u.User != nil {
		return fmt.Errorf("provider %q: base_url must not contain credentials; use api_keys", p.Name)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("provider %q: base_url must not contain a query or fragment", p.Name)
	}
	p.BaseURL = strings.TrimRight(p.BaseURL, "/")

	if p.RPM < 0 || p.MaxConcurrent < 0 || p.TimeoutSeconds < 0 || p.Weight < 0 {
		return fmt.Errorf("provider %q: rpm, max_concurrent, timeout_seconds and weight must not be negative", p.Name)
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = DefaultTimeoutSeconds
	}
	if p.StreamIdleTimeoutSeconds < 0 || p.StreamIdleTimeoutSeconds > 3600 {
		return fmt.Errorf("provider %q: stream_idle_timeout_seconds must be between 0 (default %d) and 3600", p.Name, DefaultStreamIdleTimeoutSeconds)
	}
	if p.StreamIdleTimeoutSeconds == 0 {
		p.StreamIdleTimeoutSeconds = DefaultStreamIdleTimeoutSeconds
	}
	seenKeys := make(map[string]bool, len(p.APIKeys))
	for i, k := range p.APIKeys {
		if p.anonymousKey && i == 0 && k == "" {
			continue
		}
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("provider %q: api_keys[%d] is empty", p.Name, i)
		}
		if seenKeys[k] {
			return fmt.Errorf("provider %q: duplicate api key at index %d", p.Name, i)
		}
		seenKeys[k] = true
	}
	// A provider with no keys is allowed for local servers that need no auth;
	// it is treated as one anonymous key.
	if len(p.APIKeys) == 0 {
		p.APIKeys = []string{""}
		p.anonymousKey = true
	}
	for name, value := range p.Headers {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "\r\n:") {
			return fmt.Errorf("provider %q: invalid header name %q", p.Name, name)
		}
		if strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("provider %q: header %q value must not contain CR or LF", p.Name, name)
		}
	}
	if len(p.Models) == 0 {
		return fmt.Errorf("provider %q: at least one model is required", p.Name)
	}
	seen := make(map[string]bool, len(p.Models))
	for _, m := range p.Models {
		if strings.TrimSpace(m.ID) == "" {
			return fmt.Errorf("provider %q: model id is empty", p.Name)
		}
		if seen[m.ID] {
			return fmt.Errorf("provider %q: duplicate model %q", p.Name, m.ID)
		}
		seen[m.ID] = true
		for _, capability := range m.Capabilities {
			if !validCapabilities[capability] {
				return fmt.Errorf("provider %q model %q: unknown capability %q (valid: vision, tools, json)", p.Name, m.ID, capability)
			}
		}
	}
	return nil
}

var aliasPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:-]*$`)

// PublicName is the name clients see and call: the alias when set,
// otherwise the bare model id. The provider name is never part of it.
func (m Model) PublicName() string {
	if m.Alias != "" {
		return m.Alias
	}
	return m.ID
}

// validatePublicNames enforces globally unique public model names: a
// public name (alias or bare id) must not collide with another model's
// public name, a combo name, or any legacy provider/model route,
// otherwise a client call would be ambiguous. The same bare id on two
// providers is rejected unless aliases tell them apart. Errors name
// the conflicting name so the operator can find it immediately.
func (c *Config) validatePublicNames() error {
	routes := map[string]bool{}
	for _, p := range c.Providers {
		for _, m := range p.Models {
			routes[p.Name+"/"+m.ID] = true
		}
	}
	seen := map[string]string{} // public name -> route that claimed it
	for i := range c.Providers {
		p := &c.Providers[i]
		for j := range p.Models {
			m := &p.Models[j]
			m.Alias = strings.TrimSpace(m.Alias)
			route := p.Name + "/" + m.ID
			if m.Alias != "" && !aliasPattern.MatchString(m.Alias) {
				return fmt.Errorf("provider %q model %q: alias %q is invalid (letters, digits, - _ . / : only, starting with a letter or digit)", p.Name, m.ID, m.Alias)
			}
			if m.Alias == route {
				return fmt.Errorf("alias %q for %s conflicts with the existing route %q", m.Alias, route, m.Alias)
			}
			name := m.PublicName()
			if prev, dup := seen[name]; dup {
				return fmt.Errorf("model name %q conflicts: claimed by both %s and %s; give one of them a unique alias", name, prev, route)
			}
			if _, isCombo := c.Combos[name]; isCombo {
				return fmt.Errorf("model name %q for %s conflicts with the combo of the same name; give the model a unique alias", name, route)
			}
			if routes[name] && name != route {
				return fmt.Errorf("model name %q for %s conflicts with the existing route %q; give the model a unique alias", name, route, name)
			}
			seen[name] = route
		}
	}
	return nil
}

// PublicRoute resolves a public model name (alias or bare id) to its
// provider and real model id.
func (c *Config) PublicRoute(name string) (providerName, modelID string, ok bool) {
	for _, p := range c.Providers {
		for _, m := range p.Models {
			if m.PublicName() == name {
				return p.Name, m.ID, true
			}
		}
	}
	return "", "", false
}

func validateCombo(name string, combo *Combo, providers map[string]*Provider, cfg *Config) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("combo name is empty")
	}
	switch combo.Strategy {
	case "":
		combo.Strategy = "priority"
	case "priority", "round_robin", "weighted":
	default:
		return fmt.Errorf("combo %q: unknown strategy %q (valid: priority, round_robin, weighted)", name, combo.Strategy)
	}
	if len(combo.Chain) == 0 {
		return fmt.Errorf("combo %q: chain is empty", name)
	}
	for i := range combo.Chain {
		e := &combo.Chain[i]
		// A chain entry may name a public model name (alias or bare id);
		// it resolves to the real route while keeping the written name.
		if providerName, modelID, isAlias := cfg.PublicRoute(e.Route); isAlias {
			if e.Weight < 0 {
				return fmt.Errorf("combo %q: chain entry %q weight must not be negative", name, e.Route)
			}
			e.Provider = providerName
			e.Model = modelID
			if !e.HasPriority {
				e.Priority = i
			}
			continue
		}
		providerName, modelID, ok := strings.Cut(e.Route, "/")
		if !ok || providerName == "" || modelID == "" {
			return fmt.Errorf("combo %q: chain entry %q must be a public model name (alias or bare id) or a provider/model route", name, e.Route)
		}
		p, exists := providers[providerName]
		if !exists {
			return fmt.Errorf("combo %q: chain entry %q references unknown provider %q", name, e.Route, providerName)
		}
		found := false
		for _, m := range p.Models {
			if m.ID == modelID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("combo %q: chain entry %q references model %q which provider %q does not declare", name, e.Route, modelID, providerName)
		}
		if e.Weight < 0 {
			return fmt.Errorf("combo %q: chain entry %q weight must not be negative", name, e.Route)
		}
		e.Provider = providerName
		e.Model = modelID
		if !e.HasPriority {
			e.Priority = i
		}
	}
	return nil
}

// ProviderByName returns the named provider, or nil.
func (c *Config) ProviderByName(name string) *Provider {
	for i := range c.Providers {
		if c.Providers[i].Name == name {
			return &c.Providers[i]
		}
	}
	return nil
}

// ModelOf returns the declared model of a provider, or nil.
func (p *Provider) ModelOf(id string) *Model {
	for i := range p.Models {
		if p.Models[i].ID == id {
			return &p.Models[i]
		}
	}
	return nil
}

// dotEnvFileVars tracks variables whose current value came from the .env
// file, with the value the file last supplied. Only those variables are
// refreshed when the file changes; variables from the real process
// environment always win and are never stomped by a reload.
var (
	dotEnvMu       sync.Mutex
	dotEnvFileVars = map[string]string{}
)

// DotEnvPath returns the .env file LoadDotEnv would read for configPath: one
// next to the config file if it exists, else ./.env, else the would-be path
// next to the config (so a watcher can notice it being created).
func DotEnvPath(configPath string) string {
	if dir := filepath.Dir(configPath); dir != "" && dir != "." {
		candidate := filepath.Join(dir, ".env")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		if _, err := os.Stat(".env"); err != nil {
			return candidate
		}
	}
	return ".env"
}

func parseDotEnvFile(path string) (map[string]string, error) {
	values := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return values, nil
		}
		return nil, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if key == "" {
			continue
		}
		values[key] = value
	}
	return values, scanner.Err()
}

// LoadDotEnv loads KEY=VALUE pairs from a .env file next to the config file
// (falling back to the working directory) into the process environment.
// Variables already set in the environment win. A missing file is not an
// error. Values are never logged.
//
// It is safe to call again on reload: variables that originally came from
// the file are updated to the file's current values (and removed when they
// disappear from the file), while variables from the real environment — or
// changed by someone else since — are left untouched. That makes "fix the
// key in .env, then reload" work without a restart.
func LoadDotEnv(configPath string) error {
	values, err := parseDotEnvFile(DotEnvPath(configPath))
	if err != nil {
		return err
	}
	dotEnvMu.Lock()
	defer dotEnvMu.Unlock()
	for key, value := range values {
		if old, fromFile := dotEnvFileVars[key]; fromFile {
			if current, exists := os.LookupEnv(key); exists && current != old {
				// Someone else changed it since we loaded it; it is no
				// longer ours to manage.
				delete(dotEnvFileVars, key)
				continue
			}
			_ = os.Setenv(key, value)
			dotEnvFileVars[key] = value
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
			dotEnvFileVars[key] = value
		}
		// Already in the real environment: the environment wins, and the
		// variable is not tracked as file-sourced.
	}
	for key, old := range dotEnvFileVars {
		if _, stillInFile := values[key]; stillInFile {
			continue
		}
		if current, exists := os.LookupEnv(key); exists && current == old {
			_ = os.Unsetenv(key)
		}
		delete(dotEnvFileVars, key)
	}
	return nil
}
