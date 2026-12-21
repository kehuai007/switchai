package config

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The existing fallback_provider_* columns remain the first choice after the
// primary. A NULL policy is an old mapping and uses the original defaults.
type RoutingPolicy struct {
	ExtraFallbacks   []FallbackTarget `json:"extra_fallbacks,omitempty"`
	FirstDisabled    bool             `json:"first_disabled,omitempty"`
	FirstTextOnly    bool             `json:"first_text_only,omitempty"`
	MaxAttempts      int              `json:"max_attempts,omitempty"`
	TotalAttempts    int              `json:"total_attempts,omitempty"`
	HeaderSeconds    int              `json:"header_seconds,omitempty"`
	IdleSeconds      int              `json:"idle_seconds,omitempty"`
	FirstByteSeconds int              `json:"first_byte_seconds,omitempty"`
	NonStreamSeconds int              `json:"non_stream_seconds,omitempty"`
	TotalSeconds     int              `json:"total_seconds,omitempty"`
}

type FallbackTarget struct {
	ProviderID string `json:"provider_id"`
	Model      string `json:"model"`
	Disabled   bool   `json:"disabled,omitempty"`
	TextOnly   bool   `json:"text_only,omitempty"`
}

func (p RoutingPolicy) Value() (driver.Value, error) {
	b, err := json.Marshal(p)
	return string(b), err
}

func (p *RoutingPolicy) Scan(raw any) error {
	v, ok := raw.(string)
	if !ok {
		return errors.New("invalid routing policy")
	}
	return json.Unmarshal([]byte(v), p)
}

func (p *RoutingPolicy) clone() *RoutingPolicy {
	if p == nil {
		return nil
	}
	v := *p
	v.ExtraFallbacks = slices.Clone(p.ExtraFallbacks)
	return &v
}

func cloneMappings(in []ModelMapping) []ModelMapping {
	out := slices.Clone(in)
	for i := range out {
		out[i].Routing = out[i].Routing.clone()
	}
	return out
}

func (m ModelMapping) Fallbacks() []FallbackTarget {
	if !m.FallbackEnabled {
		return nil
	}
	first := FallbackTarget{ProviderID: m.FallbackProviderID, Model: m.FallbackProviderModel}
	if m.Routing == nil {
		return []FallbackTarget{first}
	}
	first.Disabled = m.Routing.FirstDisabled
	first.TextOnly = m.Routing.FirstTextOnly
	return append([]FallbackTarget{first}, m.Routing.ExtraFallbacks...)
}

var ErrInvalidRoute = errors.New("路由配置无效")

// Called under the config lock. Ignore a missing routing field on PUT from
// legacy clients. An explicit {} clears the advanced options.
func (c *Config) preparePolicy(m *ModelMapping, keyID, mappingID string) error {
	if m.Routing == nil && mappingID != "" {
		if err := db.QueryRow("SELECT routing_json FROM model_mappings WHERE id=? AND server_key_id=?", mappingID, keyID).Scan(&m.Routing); err != nil {
			return err
		}
	}
	p := m.Routing
	if p == nil {
		return nil
	}
	if len(p.ExtraFallbacks) > 7 || p.MaxAttempts < 0 || p.MaxAttempts > 6 || p.TotalAttempts < 0 || p.TotalAttempts > 24 {
		return fmt.Errorf("%w：最多 8 个备用目标，单目标最多尝试 6 次，合计最多 24 次", ErrInvalidRoute)
	}
	for _, s := range []int{p.HeaderSeconds, p.IdleSeconds, p.FirstByteSeconds, p.NonStreamSeconds, p.TotalSeconds} {
		if s < 0 || s > 86400 {
			return fmt.Errorf("%w：超时必须为 0 到 86400 的整数秒", ErrInvalidRoute)
		}
	}
	seen := map[[2]string]bool{{m.ProviderID, m.ProviderModel}: true}
	active := 0
	for i, t := range append([]FallbackTarget{{ProviderID: m.FallbackProviderID, Model: m.FallbackProviderModel, Disabled: p.FirstDisabled, TextOnly: p.FirstTextOnly}}, p.ExtraFallbacks...) {
		if i == 0 && !m.FallbackEnabled && len(p.ExtraFallbacks) == 0 {
			continue
		}
		if strings.TrimSpace(t.ProviderID) == "" || strings.TrimSpace(t.Model) == "" || seen[[2]string{t.ProviderID, t.Model}] {
			return fmt.Errorf("%w：第 %d 个备用目标不完整或与其他目标重复", ErrInvalidRoute, i+1)
		}
		seen[[2]string{t.ProviderID, t.Model}] = true
		found := false
		for _, provider := range c.Providers {
			if provider.ID == t.ProviderID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w：第 %d 个备用供应商不存在", ErrInvalidRoute, i+1)
		}
		if !t.Disabled && (!m.FallbackOnImage || !t.TextOnly) {
			active++
		}
	}
	if m.FallbackEnabled && active == 0 {
		return fmt.Errorf("%w：至少保留一个可用于兜底的目标", ErrInvalidRoute)
	}
	return nil
}
