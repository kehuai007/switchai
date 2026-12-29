package config

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrTemplateConflict = errors.New("已有同名供应商或相同接入配置，请重新预览")

// Check and publish the whole batch under one lock. Never replace an account
// that a mapping (including a disabled image fallback) may still reference.
func (c *Config) ImportProviders(batch []Provider, commit bool) ([]bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	draft := c.draft()
	conflict := make([]bool, len(batch))
	order := 0
	for _, p := range draft.Providers {
		order = max(order, p.Order)
	}
	for i, p := range batch {
		if err := p.NormalizeProtocol(); err != nil {
			return nil, err
		}
		for _, old := range draft.Providers {
			if strings.EqualFold(strings.TrimSpace(old.Name), p.Name) ||
				(strings.TrimRight(old.BaseURL, "/") == strings.TrimRight(p.BaseURL, "/") && old.Model == p.Model && old.IsOpenAIFormat == p.IsOpenAIFormat && old.UpstreamProtocol == p.UpstreamProtocol) {
				conflict[i] = true
				if commit {
					return conflict, ErrTemplateConflict
				}
				break
			}
		}
		order++
		draft.Providers = append(draft.Providers, Provider{ID: uuid.NewString(), Name: p.Name, BaseURL: p.BaseURL,
			Model: p.Model, IsOpenAIFormat: p.IsOpenAIFormat, PreferredAPI: p.PreferredAPI, UpstreamProtocol: p.UpstreamProtocol, Capabilities: p.Capabilities, Order: order,
			QuotaBlockThreshold: 99, CreatedAt: time.Now().Format(time.RFC3339)})
	}
	if !commit {
		return conflict, nil
	}
	return conflict, c.publish(draft)
}
