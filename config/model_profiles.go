package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// ModelProfile describes a single upstream model. Empty lists leave routing
// unrestricted. Token counts are advertised to clients, never enforced.
type ModelProfile struct {
	TextOnly         bool     `json:"text_only,omitempty"`
	NoTools          bool     `json:"no_tools,omitempty"`
	NoStream         bool     `json:"no_stream,omitempty"`
	InputModalities  []string `json:"input_modalities,omitempty"`
	OutputModalities []string `json:"output_modalities,omitempty"`
	ContextWindow    int      `json:"context_window,omitempty"`
	MaxInputTokens   int      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens  int      `json:"max_output_tokens,omitempty"`
}

// Resolve legacy switches only for configurations saved before per-model
// editing. The editor expands those switches into independent rows on save.
func (caps ProviderCapabilities) ForModel(name string) ModelProfile {
	profile, _ := caps.Models.Lookup(name)
	profile.TextOnly = profile.TextOnly || caps.TextOnly
	profile.NoTools = profile.NoTools || caps.NoTools
	profile.NoStream = profile.NoStream || caps.NoStream
	return profile
}

func (p ModelProfile) Accepts(kind string) bool {
	if p.TextOnly && kind == "image" {
		return false
	}
	return len(p.InputModalities) == 0 || slices.Contains(p.InputModalities, kind)
}
func (p ModelProfile) Produces(kind string) bool {
	return len(p.OutputModalities) == 0 || slices.Contains(p.OutputModalities, kind)
}

func (p ModelProfile) validate() error {
	for _, n := range []int{p.ContextWindow, p.MaxInputTokens, p.MaxOutputTokens} {
		if n < 0 || n > 2147483647 {
			return errors.New("Token 数量须为 0 到 2147483647 的整数")
		}
	}
	if p.ContextWindow > 0 && max(p.MaxInputTokens, p.MaxOutputTokens) > p.ContextWindow {
		return errors.New("最大输入和最大输出分别不能超过上下文窗口")
	}
	for i, group := range [][]string{p.InputModalities, p.OutputModalities} {
		seen := map[string]bool{}
		for _, v := range group {
			switch v {
			case "text", "image", "audio", "video":
			case "file":
				if i != 0 {
					return errors.New("文件仅可作为输入类型")
				}
			default:
				return errors.New("未知的模型输入或输出类型")
			}
			if seen[v] {
				return errors.New("重复的模型输入或输出类型")
			}
			seen[v] = true
		}
	}
	return nil
}

// The index is replaced as a unit. Provider snapshots can share it without
// copying every model on the request path or leaking mutable slices.
type ModelProfiles struct{ entries map[string]ModelProfile }

func (m ModelProfiles) IsZero() bool                 { return len(m.entries) == 0 }
func (m ModelProfiles) Provided() bool               { return m.entries != nil }
func (m ModelProfiles) MarshalJSON() ([]byte, error) { return json.Marshal(m.entries) }
func (m *ModelProfiles) UnmarshalJSON(b []byte) error {
	var entries map[string]ModelProfile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return err
	}
	for model, p := range entries {
		if model == "" || strings.TrimSpace(model) != model || strings.ContainsAny(model, ";\r\n\x00") {
			return errors.New("请使用单个有效模型名配置能力")
		}
		if err := p.validate(); err != nil {
			return err
		}
	}
	m.entries = entries
	return nil
}

func (m ModelProfiles) Lookup(name string) (ModelProfile, bool) {
	profile, ok := m.entries[name]
	profile.InputModalities = slices.Clone(profile.InputModalities)
	profile.OutputModalities = slices.Clone(profile.OutputModalities)
	return profile, ok
}

// Only the names may contain user-supplied free text. Preserve the same
// redaction guarantees as the semicolon-separated model list on export.
func (m ModelProfiles) Redacted(scrub func(string) string) ModelProfiles {
	if m.IsZero() {
		return m
	}
	out := ModelProfiles{entries: make(map[string]ModelProfile, len(m.entries))}
	for name, p := range m.entries {
		if scrub(name) == name {
			out.entries[name] = p
		}
	}
	return out
}
