package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Overlay is the dashboard-managed layer stored next to the YAML config as
// <config>.overlay.json (mode 0600). The YAML file itself is never
// rewritten by the dashboard: it holds ${ENV} references and comments,
// and rewriting it would leak resolved secrets as plaintext. Overlay
// providers/combos add or replace same-named entries, overlay router keys
// are appended, and the deleted lists hide base entries. A provider
// edited in the dashboard with its key field left empty sets
// KeepBaseKeys instead of copying the base keys into this file.
type Overlay struct {
	Providers        []Provider       `json:"providers,omitempty"`
	Combos           map[string]Combo `json:"combos,omitempty"`
	RouterKeys       []OverlayKey     `json:"router_keys,omitempty"`
	DeletedProviders []string         `json:"deleted_providers,omitempty"`
	DeletedCombos    []string         `json:"deleted_combos,omitempty"`
	Alerts           *Alerts          `json:"alerts,omitempty"`
}

// OverlayKey is one dashboard-generated router API key.
type OverlayKey struct {
	ID               string `json:"id"`
	Label            string `json:"label,omitempty"`
	Key              string `json:"key"`
	CreatedAt        string `json:"created_at,omitempty"`
	DailyTokenBudget int64  `json:"daily_token_budget,omitempty"`
}

// OverlayPath returns the overlay file path for a config path.
func OverlayPath(configPath string) string { return configPath + ".overlay.json" }

// LoadOverlay reads the overlay file. A missing file is an empty overlay.
func LoadOverlay(configPath string) (*Overlay, error) {
	data, err := os.ReadFile(OverlayPath(configPath))
	if os.IsNotExist(err) {
		return &Overlay{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read overlay: %w", err)
	}
	var overlay Overlay
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&overlay); err != nil {
		return nil, fmt.Errorf("parse overlay %s: %w", OverlayPath(configPath), err)
	}
	return &overlay, nil
}

// SaveOverlay writes the overlay atomically (tmp file + rename) with mode
// 0600, because it can hold dashboard-added provider and router keys.
func SaveOverlay(configPath string, overlay *Overlay) error {
	data, err := json.MarshalIndent(overlay, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(OverlayPath(configPath))
	tmp, err := os.CreateTemp(dir, ".overlay-*.tmp")
	if err != nil {
		return fmt.Errorf("write overlay: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, OverlayPath(configPath)); err != nil {
		return fmt.Errorf("write overlay: %w", err)
	}
	return nil
}

// Clone deep-copies the overlay so callers can mutate a candidate without
// touching the live one.
func (o *Overlay) Clone() *Overlay {
	if o == nil {
		return &Overlay{}
	}
	data, _ := json.Marshal(o)
	var out Overlay
	_ = json.Unmarshal(data, &out)
	return &out
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

// mergeOverlay applies the overlay onto a base config in place and marks
// each provider/combo/key with its source ("base" or "overlay").
func mergeOverlay(cfg *Config, overlay *Overlay) {
	if overlay == nil {
		overlay = &Overlay{}
	}
	cfg.Overlay = overlay

	baseProviders := map[string]Provider{}
	for _, p := range cfg.Providers {
		baseProviders[p.Name] = p
	}
	providers := []Provider{}
	index := map[string]int{}
	for _, p := range cfg.Providers {
		if contains(overlay.DeletedProviders, p.Name) {
			continue
		}
		p.Source = "base"
		index[p.Name] = len(providers)
		providers = append(providers, p)
	}
	for _, p := range overlay.Providers {
		inheritFrom := p.Name
		if p.KeepKeysFrom != "" {
			inheritFrom = p.KeepKeysFrom
		}
		if base, ok := baseProviders[inheritFrom]; ok {
			if p.KeepBaseKeys {
				p.APIKeys = append([]string(nil), base.APIKeys...)
			}
			if p.Headers == nil && base.Headers != nil {
				p.Headers = map[string]string{}
				for k, v := range base.Headers {
					p.Headers[k] = v
				}
			}
			if p.StreamIdleTimeoutSeconds == 0 {
				p.StreamIdleTimeoutSeconds = base.StreamIdleTimeoutSeconds
			}
		}
		p.Source = "overlay"
		if i, ok := index[p.Name]; ok {
			providers[i] = p
		} else {
			index[p.Name] = len(providers)
			providers = append(providers, p)
		}
	}
	cfg.Providers = providers

	if cfg.Combos == nil {
		cfg.Combos = map[string]Combo{}
	}
	for name, combo := range cfg.Combos {
		combo.Source = "base"
		cfg.Combos[name] = combo
	}
	for _, name := range overlay.DeletedCombos {
		delete(cfg.Combos, name)
	}
	for name, combo := range overlay.Combos {
		combo.Source = "overlay"
		cfg.Combos[name] = combo
	}

	if overlay.Alerts != nil {
		cfg.Alerts = *overlay.Alerts
	}
	cfg.Auth.KeyMeta = nil
	for _, k := range cfg.Auth.RouterKeys {
		cfg.Auth.KeyMeta = append(cfg.Auth.KeyMeta, RouterKeyMeta{Source: "base", Key: k})
	}
	for _, ok := range overlay.RouterKeys {
		cfg.Auth.RouterKeys = append(cfg.Auth.RouterKeys, ok.Key)
		cfg.Auth.KeyMeta = append(cfg.Auth.KeyMeta, RouterKeyMeta{
			ID: ok.ID, Label: ok.Label, Source: "overlay", Key: ok.Key, CreatedAt: ok.CreatedAt, DailyTokenBudget: ok.DailyTokenBudget,
		})
	}
}

// SortedComboNames returns combo names in deterministic order.
func (c *Config) SortedComboNames() []string {
	names := make([]string, 0, len(c.Combos))
	for name := range c.Combos {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ValidateOverlayShape rejects structurally broken overlay entries before
// merge validation, with messages naming the overlay field.
func ValidateOverlayShape(overlay *Overlay) error {
	seen := map[string]bool{}
	for _, p := range overlay.Providers {
		if strings.TrimSpace(p.Name) == "" {
			return fmt.Errorf("overlay provider name is empty")
		}
		if seen[p.Name] {
			return fmt.Errorf("overlay has duplicate provider %q", p.Name)
		}
		seen[p.Name] = true
	}
	seenKeys := map[string]bool{}
	for _, k := range overlay.RouterKeys {
		if k.ID == "" || strings.TrimSpace(k.Key) == "" {
			return fmt.Errorf("overlay router key needs id and key")
		}
		if seenKeys[k.ID] {
			return fmt.Errorf("overlay has duplicate router key id %q", k.ID)
		}
		seenKeys[k.ID] = true
	}
	return nil
}
