package config

import (
	"errors"
	"net/url"
	"strings"
)

const (
	Messages  = "messages"
	Chat      = "chat"
	Responses = "responses"
	Gemini    = "gemini"
)

var ErrProtocol = errors.New("unsupported upstream protocol")

// Restrictions are opt-in. Zero values keep all pre-existing routes eligible.
type ProviderCapabilities struct {
	Models   ModelProfiles `json:"models,omitzero"`
	TextOnly bool          `json:"text_only,omitempty"`
	NoTools  bool          `json:"no_tools,omitempty"`
	NoStream bool          `json:"no_stream,omitempty"`
}

// Empty is a real mode, not an alias for a fixed endpoint. Old OpenAI
// providers use Responses only on inbound Responses, including old templates.
func (p Provider) Protocol(path string) string {
	if p.UpstreamProtocol != "" {
		return p.UpstreamProtocol
	}
	if !p.IsOpenAIFormat {
		return Messages
	}
	if path == "/v1/responses" {
		return Responses
	}
	return Chat
}

func (p *Provider) NormalizeProtocol() error {
	switch p.UpstreamProtocol {
	case "":
		return nil
	case Chat, Responses:
		p.IsOpenAIFormat = true
	case Messages, Gemini:
		p.IsOpenAIFormat = false
	default:
		return ErrProtocol
	}
	return nil
}

func (p Provider) SupportsEndpoint(path string) bool {
	switch path {
	case "/v1/messages":
		return true
	case "/v1/chat/completions":
		return p.Protocol(path) == Chat || p.Protocol(path) == Messages
	case "/v1/messages/count_tokens":
		return p.Protocol(path) == Messages
	case "/v1/responses":
		// Legacy Anthropic bridges use the Messages converter with Bearer auth.
		proto := p.Protocol(path)
		return proto == Responses || proto == Chat || proto == Messages
	}
	return false
}

func (p Provider) GeminiBase() string {
	base := strings.TrimRight(p.BaseURL, "/")
	if root, _, ok := strings.Cut(base, "/models/"); ok {
		base = root
	}
	if strings.HasSuffix(base, "/v1beta") || strings.HasSuffix(base, "/v1") {
		return base
	}
	return base + "/v1beta"
}

func (p Provider) Endpoint(path, model string, stream bool) string {
	base := strings.TrimRight(p.BaseURL, "/")
	if prefix, _, ok := strings.Cut(base, "/v1/"); ok {
		base = prefix + "/v1"
	}
	if path == "/v1/messages/count_tokens" {
		return BuildProviderURL(base, "/messages/count_tokens")
	}
	switch p.Protocol(path) {
	case Gemini:
		action := ":generateContent"
		if stream {
			action = ":streamGenerateContent?alt=sse"
		}
		return p.GeminiBase() + "/models/" + url.PathEscape(strings.TrimPrefix(model, "models/")) + action
	case Chat:
		return BuildProviderURL(base, "/chat/completions")
	case Responses:
		return BuildProviderURL(base, "/responses")
	default:
		return BuildProviderURL(base, "/messages")
	}
}

func (p Provider) ChatEndpointURL() string {
	model := "gemini-2.5-flash"
	if models := p.GetSupportedModels(); len(models) > 0 {
		model = models[0]
	}
	return p.Endpoint("/v1/messages", model, false)
}
