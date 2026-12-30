package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"switchai/config"
	"switchai/quota"
	"switchai/stats"

	"github.com/gin-gonic/gin"
)

func registerTools(api *gin.RouterGroup) {
	api.GET("/server-keys/:id/client-preview", clientPreview)
	api.GET("/stats/insights", getInsights)
	api.POST("/stats/prices", newPrice)
	api.POST("/stats/payments", newPayment)
	api.DELETE("/stats/payments/:payment", removePayment)
	api.PUT("/providers/:id/quota-source", setQuotaSource)
	api.POST("/providers/:id/balance/refresh", refreshBalance)
	api.GET("/provider-templates", exportTemplates)
	api.POST("/provider-templates/preview", readTemplates(false))
	api.POST("/provider-templates/import", readTemplates(true))
}

func getInsights(c *gin.Context) {
	days := map[string]int{"1d": 1, "7d": 7, "30d": 30}[c.DefaultQuery("range", "7d")]
	if days == 0 {
		c.JSON(400, gin.H{"error": "不支持的统计周期"})
		return
	}
	report, err := stats.GetInsights(days)
	if err != nil {
		c.JSON(503, gin.H{"error": "读取报表失败"})
		return
	}
	c.JSON(200, report)
}

func newPrice(c *gin.Context) {
	// All four prices must be explicit. An omitted component is not a free one.
	var v struct {
		ProviderID  string   `json:"provider_id"`
		Model       string   `json:"model"`
		Currency    string   `json:"currency"`
		EffectiveMS int64    `json:"effective_ms"`
		Input       *float64 `json:"input"`
		Output      *float64 `json:"output"`
		Read        *float64 `json:"cache_read"`
		Write       *float64 `json:"cache_write"`
	}
	if c.ShouldBindJSON(&v) != nil || config.GetConfig().GetProviderByID(v.ProviderID) == nil ||
		v.Input == nil || v.Output == nil || v.Read == nil || v.Write == nil {
		c.JSON(400, gin.H{"error": "请填写四项单价，免费项需明确填 0"})
		return
	}
	p := stats.Price{ProviderID: v.ProviderID, Model: v.Model, Currency: v.Currency, EffectiveMS: v.EffectiveMS,
		Input: *v.Input, Output: *v.Output, CacheRead: *v.Read, CacheWrite: *v.Write}
	if err := stats.AddPrice(p); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	c.Status(201)
}

func newPayment(c *gin.Context) {
	var p stats.Payment
	if c.ShouldBindJSON(&p) != nil || config.GetConfig().GetProviderByID(p.ProviderID) == nil {
		c.JSON(400, gin.H{"error": "请检查供应商和套餐金额"})
		return
	}
	if err := stats.AddPayment(p); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	c.Status(201)
}

func removePayment(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("payment"), 10, 64)
	if err != nil || id <= 0 || stats.DeletePayment(id) != nil {
		c.JSON(404, gin.H{"error": "未找到付款记录"})
		return
	}
	c.Status(204)
}

func setQuotaSource(c *gin.Context) {
	// The old {path: ...} request still selects the bridge or MiniMax default.
	var body struct {
		Path     *string `json:"path"`
		DeepSeek *struct {
			Currency       string `json:"currency"`
			ThresholdCents *int64 `json:"threshold_cents"`
			BlockEnabled   bool   `json:"block_enabled"`
		} `json:"deepseek"`
	}
	if c.ShouldBindJSON(&body) != nil || (body.Path == nil) == (body.DeepSeek == nil) {
		c.JSON(400, gin.H{"error": "请选择一项余额或限额来源"})
		return
	}
	cfg := config.GetConfig()
	id := c.Param("id")
	p := cfg.GetProviderByID(id)
	if p == nil {
		c.JSON(404, gin.H{"error": "未找到供应商"})
		return
	}
	var path string
	var settings config.DeepSeekSettings
	if d := body.DeepSeek; d != nil {
		if (d.Currency != "CNY" && d.Currency != "USD") || d.ThresholdCents == nil || *d.ThresholdCents < 0 || *d.ThresholdCents > 99999999999 {
			c.JSON(400, gin.H{"error": "请选择人民币或美元，并填写有效的最低余额（最多两位小数）"})
			return
		}
		settings = config.DeepSeekSettings{Currency: d.Currency, ThresholdCents: *d.ThresholdCents, BlockEnabled: d.BlockEnabled}
	} else {
		path = strings.TrimSpace(*body.Path)
	}
	endpoint := path
	if settings.Currency != "" {
		endpoint = quota.DeepSeekPath
	}
	if endpoint != "" {
		if _, err := quota.BridgeURL(p.BaseURL, endpoint); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	changedOrigin := false
	if _, err := cfg.EditProvider(id, func(next *config.Provider) {
		changedOrigin = next.BaseURL != p.BaseURL
		if !changedOrigin {
			next.QuotaPath = path
			next.DeepSeek = settings
		}
	}); err != nil {
		c.JSON(500, gin.H{"error": "保存失败"})
		return
	}
	if changedOrigin {
		c.JSON(409, gin.H{"error": "供应商地址已变化，请刷新后重新设置"})
		return
	}
	// A threshold edit takes effect against the existing sample immediately.
	if p.DeepSeek.Currency == "" || settings.Currency == "" {
		quota.ClearSnapshot(id)
	}
	broadcastConfigChange(c, "provider_updated", id)
	c.JSON(200, gin.H{"path": path, "deepseek": settings})
}

func refreshBalance(c *gin.Context) {
	id := c.Param("id")
	p := config.GetConfig().GetProviderByID(id)
	if p == nil {
		c.JSON(404, gin.H{"error": "未找到供应商"})
		return
	}
	if p.DeepSeek.Currency == "" || !p.IsActive || strings.TrimSpace(p.APIKey) == "" {
		c.JSON(400, gin.H{"error": "请先启用 DeepSeek 余额查询、激活供应商并填写 API Key"})
		return
	}
	if err := quota.RefreshBalance(id); err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// Deliberately narrow export schema. Neither provider credentials, quota
// paths, gateway keys, mapping IDs nor session fields are serializable here.
type providerTemplate struct {
	UpstreamProtocol string                      `json:"upstream_protocol,omitempty"`
	Capabilities     config.ProviderCapabilities `json:"capabilities,omitzero"`
	Name             string                      `json:"name"`
	Protocol         string                      `json:"protocol"`
	BaseURL          string                      `json:"base_url"`
	Model            string                      `json:"model"`
}
type templateFile struct {
	Version   int                `json:"version"`
	Providers []providerTemplate `json:"providers"`
}

func exportTemplates(c *gin.Context) {
	cfg := config.GetConfig()
	ps := cfg.ProvidersSnapshot()
	file := templateFile{Version: 1, Providers: []providerTemplate{}}
	var secrets []string
	for _, key := range cfg.GetServerKeys() {
		if key.Key != "" {
			secrets = append(secrets, key.Key)
		}
	}
	for _, p := range ps {
		if p.APIKey != "" {
			secrets = append(secrets, p.APIKey)
		}
	}
	scrub := func(s string) string {
		for _, key := range secrets {
			if strings.Contains(s, key) {
				return ""
			}
		}
		return s
	}
	for _, p := range ps {
		protocol := "messages"
		if p.IsOpenAIFormat {
			protocol = "chat"
			if p.PreferredAPI == "responses" {
				protocol = "responses"
			}
		}
		if p.UpstreamProtocol != "" {
			protocol = p.UpstreamProtocol
		}
		base := ""
		if u, err := url.Parse(p.BaseURL); err == nil && u.Host != "" && scrub(u.Path) == u.Path {
			clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
			base = scrub(clean.String())
		}
		p.Capabilities.Models = p.Capabilities.Models.Redacted(scrub)
		file.Providers = append(file.Providers, providerTemplate{Name: scrub(p.Name), Protocol: protocol, UpstreamProtocol: p.UpstreamProtocol, Capabilities: p.Capabilities, BaseURL: base, Model: scrub(p.Model)})
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, file)
}

func readTemplates(commit bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var file templateFile
		dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
		dec.DisallowUnknownFields()
		if dec.Decode(&file) != nil || dec.Decode(&struct{}{}) != io.EOF || file.Version != 1 || len(file.Providers) < 1 || len(file.Providers) > 100 {
			c.JSON(400, gin.H{"error": "请使用版本 1 的无密钥模板，最多 100 条、1 MiB"})
			return
		}
		batch := make([]config.Provider, 0, len(file.Providers))
		for i, t := range file.Providers {
			t.Name = strings.TrimSpace(t.Name)
			t.BaseURL = strings.TrimSpace(t.BaseURL)
			t.Model = strings.TrimSpace(t.Model)
			u, err := url.Parse(t.BaseURL)
			if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
				t.Name == "" || len(t.Name) > 200 || t.Model == "" || len(t.Model) > 16384 || len(t.BaseURL) > 2048 ||
				(t.Protocol != "chat" && t.Protocol != "messages" && t.Protocol != "responses" && t.Protocol != "gemini") || t.UpstreamProtocol != "" && t.UpstreamProtocol != t.Protocol {
				c.JSON(400, gin.H{"error": "第 " + strconv.Itoa(i+1) + " 条模板无效，请检查名称、协议、模型及无凭据的地址"})
				return
			}
			if t.Protocol == "gemini" {
				t.UpstreamProtocol = t.Protocol
			}
			file.Providers[i] = t
			batch = append(batch, config.Provider{Name: t.Name, BaseURL: t.BaseURL, Model: t.Model, PreferredAPI: t.Protocol, UpstreamProtocol: t.UpstreamProtocol, Capabilities: t.Capabilities, IsOpenAIFormat: t.Protocol == "chat" || t.Protocol == "responses"})
		}
		conflicts, err := config.GetConfig().ImportProviders(batch, commit)
		if errors.Is(err, config.ErrTemplateConflict) {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
		if err != nil {
			c.JSON(500, gin.H{"error": "未能保存模板"})
			return
		}
		if commit {
			broadcastConfigChange(c, "provider_added", "")
			c.JSON(200, gin.H{"added": len(batch)})
			return
		}
		items := make([]gin.H, 0, len(batch))
		for i, t := range file.Providers {
			items = append(items, gin.H{"template": t, "conflict": conflicts[i]})
		}
		c.JSON(200, gin.H{"items": items})
	}
}
