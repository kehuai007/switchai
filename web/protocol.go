package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"switchai/config"
	"switchai/history"
)

// Read-only, static check. Do not reserve a request, acquire a health probe,
// fetch an upstream or send any key material to the configuration preview.
func clientPreview(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	cfg := config.GetConfig()
	id, alias := c.Param("id"), c.Query("model")
	key := cfg.GetServerKeyByID(id)
	if key == nil {
		c.JSON(404, gin.H{"error": "密钥不存在"})
		return
	}
	client, path := "Claude Code", "/v1/messages"
	switch c.Query("client") {
	case "codex":
		client, path = "Codex", "/v1/responses"
	case "claude":
	default:
		c.JSON(400, gin.H{"error": "请选择 Claude Code 或 Codex"})
		return
	}
	var mapping *config.ModelMapping
	for _, m := range cfg.LoadMappingsForKey(id) {
		if m.UserModel == alias {
			mapping = &m
			break
		}
	}
	if mapping == nil {
		c.JSON(404, gin.H{"error": "找不到此模型映射"})
		return
	}
	candidates := append([]config.FallbackTarget{{ProviderID: mapping.ProviderID, Model: mapping.ProviderModel}}, mapping.Fallbacks()...)
	routes := make([]gin.H, 0, len(candidates))
	for i, t := range candidates {
		p := cfg.GetProviderByID(t.ProviderID)
		row := gin.H{"model": t.Model, "compatible": false, "active": false, "text_only": t.TextOnly}
		if p != nil {
			row["provider"] = p.Name
			row["active"] = p.IsActive && !t.Disabled
			row["compatible"] = p.SupportsEndpoint(path)
			row["protocol"] = p.Protocol(path)
			profile := p.Capabilities.ForModel(t.Model)
			row["text_only"] = t.TextOnly || profile.TextOnly
			row["no_tools"] = profile.NoTools
			row["no_stream"] = profile.NoStream
			if declared, ok := p.Capabilities.Models.Lookup(t.Model); ok {
				row["capabilities"] = declared
				row["no_image"] = !profile.Accepts("image")
			}
		}
		row["skip_images"] = i == 0 && mapping.FallbackEnabled && mapping.FallbackOnImage
		routes = append(routes, row)
	}
	result := gin.H{"enabled": key.IsEnabled, "path": path, "routes": routes}
	records, _ := history.GetRecordsSummary(1, 100, history.RecordFilters{KeyID: id, UserModel: alias})
	for _, r := range records {
		if r.Path != path || r.Client != client && !strings.HasPrefix(r.Client, client+" ") {
			continue
		}
		summary := gin.H{"client": r.Client, "version": r.ClientVersion, "time": r.Timestamp, "status": r.StatusCode, "provider": r.Provider, "model": r.Model, "switches": r.SwitchCount, "attempts": r.AttemptCount}
		if result["last"] == nil {
			result["last"] = summary
		}
		if r.SwitchCount > 0 && r.StatusCode/100 == 2 {
			result["fallback"] = summary
			break
		}
	}
	c.JSON(200, result)
}

func testPayload(protocol, model string) []byte {
	const prompt = "你是什么模型"
	body := gin.H{"model": model}
	switch protocol {
	case config.Responses:
		body["input"] = prompt
		body["max_output_tokens"] = 256
		body["store"] = false
	case config.Gemini:
		body = gin.H{"contents": []gin.H{{"role": "user", "parts": []gin.H{{"text": prompt}}}}, "generationConfig": gin.H{"maxOutputTokens": 256}}
	default:
		body["messages"] = []gin.H{{"role": "user", "content": prompt}}
		if protocol == config.Chat {
			body["max_completion_tokens"] = 256
		} else {
			body["max_tokens"] = 256
		}
	}
	raw, _ := json.Marshal(body)
	return raw
}

func testReply(data []byte) string {
	type part struct {
		Text    string
		Thought bool
	}
	var response struct {
		Choices    []struct{ Message struct{ Content string } }
		Content    []part
		Output     []struct{ Content []part }
		Candidates []struct{ Content struct{ Parts []part } }
	}
	if json.Unmarshal(data, &response) != nil {
		return ""
	}
	if len(response.Choices) > 0 {
		return response.Choices[0].Message.Content
	}
	parts := response.Content
	for _, out := range response.Output {
		parts = append(parts, out.Content...)
	}
	if len(response.Candidates) > 0 {
		parts = append(parts, response.Candidates[0].Content.Parts...)
	}
	var text strings.Builder
	for _, p := range parts {
		if !p.Thought {
			text.WriteString(p.Text)
		}
	}
	return text.String()
}

func providerCredentials(req *http.Request, p *config.Provider) {
	switch p.UpstreamProtocol {
	case config.Gemini:
		req.Header.Set("X-Goog-Api-Key", p.APIKey)
	case config.Messages:
		req.Header.Set("X-Api-Key", p.APIKey)
	default:
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	if p.Protocol("") == config.Messages {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Gemini uses a separate model catalog. Some bridges omit the supported
// methods field. When present, exclude embedding-only models.
func providerModels(p *config.Provider) ([]string, error) {
	if p.UpstreamProtocol != config.Gemini && p.UpstreamProtocol != config.Messages {
		return resolveModels(p.BaseURL, p.APIKey)
	}
	endpoint := config.BuildProviderURL(p.BaseURL, "/models")
	if p.UpstreamProtocol == config.Gemini {
		endpoint = p.GeminiBase() + "/models"
	}
	client := http.Client{Timeout: 30 * time.Second, CheckRedirect: noRedirect}
	req, err := http.NewRequest("GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	providerCredentials(req, p)
	var models []string
	for page := 0; page < 20; page++ {
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		var data struct {
			Models []struct {
				Name                       string
				SupportedGenerationMethods []string
			}
			NextPageToken string
			Data          []struct{ ID string }
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data)
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if err != nil {
			return nil, err
		}
		for _, m := range data.Data {
			if m.ID != "" {
				models = append(models, m.ID)
			}
		}
		for _, m := range data.Models {
			if m.Name != "" && (len(m.SupportedGenerationMethods) == 0 || slices.Contains(m.SupportedGenerationMethods, "generateContent")) {
				models = append(models, strings.TrimPrefix(m.Name, "models/"))
			}
		}
		if data.NextPageToken == "" {
			return models, nil
		}
		q := req.URL.Query()
		if q.Get("pageToken") == data.NextPageToken {
			break
		}
		q.Set("pageToken", data.NextPageToken)
		req.URL.RawQuery = q.Encode()
	}
	return nil, fmt.Errorf("模型分页异常，请手动填写模型")
}
