package proxy

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"switchai/config"
	"switchai/history"
	"switchai/logger"
	"switchai/quota"
	"switchai/stats"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func RegisterRoutes(r *gin.Engine) {
	// 代理所有 /v1/* 路径
	// 注意：/v1/models 也走这里，由 proxyHandler 顶部特判分发 —— gin v1.10 的
	// radix tree 不允许 "/v1/models" 静态路由与 "/v1/*path" 通配符共存。
	r.Any("/v1/*path", proxyHandler)
}

// openAIModelEntry 是 OpenAI /v1/models 单条记录的 JSON 形状。
// 字段名（id / object / created / owned_by）固定：客户端按这些名字解析。
type openAIModelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// openAIModelsList 是 OpenAI /v1/models 顶层响应的 JSON 形状。
type openAIModelsList struct {
	Object string             `json:"object"`
	Data   []openAIModelEntry `json:"data"`
}

// buildModelsListResponse 把该 key 可见的 active 映射转成 OpenAI /v1/models 响应。
//   - 取 UserModel（客户端能直接调用的名字）作为 id —— 不是 ProviderModel（上游实际名）；
//     客户端拿到列表后用它去调网关，网关再去路由到对应的 provider_model；
//   - 同一 user_model 不会重复（DB 唯一约束保证，但仍去重保险）；
//   - 按 id 排序，让客户端能依赖稳定顺序；
//   - data 始终返回非 nil 空 slice，handler 序列化时输出 [] 而非 null。
func buildModelsListResponse(mappings []config.ModelMapping) openAIModelsList {
	seen := make(map[string]struct{}, len(mappings))
	for _, m := range mappings {
		if m.UserModel == "" {
			continue
		}
		seen[m.UserModel] = struct{}{}
	}

	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	now := time.Now().Unix()
	data := make([]openAIModelEntry, 0, len(ids))
	for _, id := range ids {
		data = append(data, openAIModelEntry{
			ID:      id,
			Object:  "model",
			Created: now,
			OwnedBy: "switchai",
		})
	}
	return openAIModelsList{Object: "list", Data: data}
}

// anthropicModelEntry 是 Anthropic /v1/models 的 data[] 元素形状。
type anthropicModelEntry struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	CreatedAt   string `json:"created_at"`
}

// anthropicModelsList 是 Anthropic /v1/models 顶层响应的 JSON 形状。
type anthropicModelsList struct {
	Data    []anthropicModelEntry `json:"data"`
	HasMore bool                  `json:"has_more"`
	FirstID string                `json:"first_id"`
	LastID  string                `json:"last_id"`
}

// buildAnthropicModelsList 把映射转成 Anthropic /v1/models 响应形状。
// Anthropic SDK 的 client.models.list() 解析的是这个结构，与 OpenAI 的
// {"object":"list","data":[...]} 不兼容，所以必须按请求头分别返回。
//   - id 用 UserModel（客户端拿它调网关）；
//   - display_name 也先直接用 UserModel（网关没有单独的展示名配置）；
//   - created_at 取映射创建时间，非法/缺失时回退当前时间；
//   - data 始终非 nil，空列表序列化为 [] 而非 null。
func buildAnthropicModelsList(mappings []config.ModelMapping) anthropicModelsList {
	createdAt := make(map[string]string, len(mappings))
	ids := make([]string, 0, len(mappings))
	for _, m := range mappings {
		if m.UserModel == "" {
			continue
		}
		if _, ok := createdAt[m.UserModel]; ok {
			continue
		}
		createdAt[m.UserModel] = m.CreatedAt
		ids = append(ids, m.UserModel)
	}
	sort.Strings(ids)

	now := time.Now().UTC().Format(time.RFC3339)
	data := make([]anthropicModelEntry, 0, len(ids))
	for _, id := range ids {
		created := createdAt[id]
		if _, err := time.Parse(time.RFC3339, created); err != nil {
			created = now
		}
		data = append(data, anthropicModelEntry{
			Type:        "model",
			ID:          id,
			DisplayName: id,
			CreatedAt:   created,
		})
	}

	resp := anthropicModelsList{Data: data, HasMore: false}
	if len(ids) > 0 {
		resp.FirstID = ids[0]
		resp.LastID = ids[len(ids)-1]
	}
	return resp
}

// extractServerKey 提取客户端提交的网关密钥，兼容两种客户端习惯：
//   - Authorization: Bearer sk-xxxx（OpenAI SDK）
//   - Authorization: sk-xxxx
//   - x-api-key: sk-xxxx（Anthropic SDK / Claude Code 的默认方式）
//
// Authorization 优先；返回空字符串表示客户端没有提供任何密钥。
func extractServerKey(c *gin.Context) string {
	if authHeader := strings.TrimSpace(c.GetHeader("Authorization")); authHeader != "" {
		if strings.HasPrefix(authHeader, "Bearer ") {
			authHeader = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		}
		if authHeader != "" {
			return authHeader
		}
	}
	return strings.TrimSpace(c.GetHeader("x-api-key"))
}

// listModelsForKey 处理 GET /v1/models — 按网关密钥返回该 key 可见的、目标 provider
// 处于 active 状态的映射目标模型。响应形状按客户端协议区分：
//   - 带 anthropic-version 头（Anthropic SDK / Claude Code）→ Anthropic 形状；
//   - 其余（OpenAI SDK）→ OpenAI 形状。
func listModelsForKey(c *gin.Context) {
	providedKey := extractServerKey(c)
	if providedKey == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Missing authorization header or x-api-key"})
		return
	}
	keyID, isValid := config.GetConfig().ValidateServerKey(providedKey)
	if !isValid {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or disabled server key"})
		return
	}

	mappings := config.GetConfig().GetActiveMappingsForKey(keyID)
	// Anthropic SDK 必带 anthropic-version（`client.models.list()` 也带），
	// OpenAI SDK 不会带，用它作为协议判别信号最稳定。
	if c.GetHeader("anthropic-version") != "" {
		c.JSON(http.StatusOK, buildAnthropicModelsList(mappings))
		return
	}
	c.JSON(http.StatusOK, buildModelsListResponse(mappings))
}

// doRequestWithRetry 执行请求并在遇到 "try again" 错误时自动重试
// finalAttempt 是最后一次执行的 attempt 编号（从 1 开始）。调用方用 finalAttempt-1 得到额外重试次数。
func doRequestWithRetry(req *http.Request, bodyBytes []byte, provider *config.Provider, maxRetries int) (resp *http.Response, finalAttempt int, err error) {
	var lastResp *http.Response
	var lastErr error
	// 参数兼容重试各只做一次：标准 OpenAI 用 max_completion_tokens，
	// 但 Anthropic 兼容层/旧 OpenAI 兼容服务可能只认其中一个，按上游明确报错降级。
	compatMaxTokensTried := false
	compatCompletionTokensTried := false
	compatReasoningToolsTried := false
	compatThinkingHistoryTried := false

	for attempt := 1; attempt <= maxRetries; attempt++ {
		finalAttempt = attempt
		// 为每次重试创建新的请求体 reader
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
			if attempt < maxRetries {
				logger.Info("⚠️ 请求失败 (尝试 %d/%d): %v，准备重试...", attempt, maxRetries, err)
				time.Sleep(time.Duration(attempt) * time.Second) // 递增延迟
				continue
			}
			return nil, attempt, err
		}

		// 读取响应体以检查是否包含 "try again" 错误
		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			if attempt < maxRetries {
				logger.Info("⚠️ 读取响应失败 (尝试 %d/%d): %v，准备重试...", attempt, maxRetries, err)
				time.Sleep(time.Duration(attempt) * time.Second)
				continue
			}
			return nil, attempt, err
		}

		// 参数兼容重试：部分 OpenAI 系模型（如 gpt-6）在 Anthropic 兼容层下仍拒收
		// max_tokens，要求改用 max_completion_tokens；而 Anthropic 协议客户端固定发送
		// max_tokens，原样透传会被上游 400。检测到该错误后把参数改名重试一次。
		if !compatMaxTokensTried && attempt < maxRetries && IsMaxTokensParamRejected(resp.StatusCode, respBody) {
			if patched, ok := RewriteMaxTokensAsCompletion(bodyBytes); ok {
				bodyBytes = patched
				req.ContentLength = int64(len(patched))
				compatMaxTokensTried = true
				logger.Info("⚠️ 上游不支持 max_tokens，已改用 max_completion_tokens 重试 (尝试 %d/%d)", attempt, maxRetries)
				continue
			}
		}

		// 反向兼容：旧 OpenAI 兼容服务只认 max_tokens，明确拒收 max_completion_tokens 时降级。
		if !compatCompletionTokensTried && attempt < maxRetries && IsMaxCompletionTokensRejected(resp.StatusCode, respBody) {
			if patched, ok := RewriteMaxCompletionTokensAsMaxTokens(bodyBytes); ok {
				bodyBytes = patched
				req.ContentLength = int64(len(patched))
				compatCompletionTokensTried = true
				logger.Info("⚠️ 上游不支持 max_completion_tokens，已降级为 max_tokens 重试 (尝试 %d/%d)", attempt, maxRetries)
				continue
			}
		}

		// 兼容重试：部分 GPT 推理模型在 chat/completions 下拒绝
		// function tools + reasoning_effort，明确报错后强制关闭 reasoning 重试一次。
		if !compatReasoningToolsTried && attempt < maxRetries && IsReasoningToolsConflict(resp.StatusCode, respBody) {
			if patched, ok := RewriteReasoningEffortNone(bodyBytes); ok {
				bodyBytes = patched
				req.ContentLength = int64(len(patched))
				compatReasoningToolsTried = true
				logger.Info("⚠️ 上游不支持 function tools + reasoning_effort，已关闭 reasoning 重试 (尝试 %d/%d)", attempt, maxRetries)
				continue
			}
		}

		// A fallback provider can require thinking absent from another model's
		// completed tool turns. Quote only complete text tool history; never
		// fabricate thinking or disable the requested reasoning mode.
		if !compatThinkingHistoryTried && attempt < maxRetries && isThinkingHistoryRejected(resp.StatusCode, respBody) {
			if patched, ok := quoteForeignToolHistory(bodyBytes); ok {
				bodyBytes = patched
				req.ContentLength = int64(len(patched))
				compatThinkingHistoryTried = true
				logger.Info("上游要求缺失的历史 thinking，保留推理模式并引用完整工具历史重试 (尝试 %d/%d)", attempt, maxRetries)
				continue
			}
		}

		// 检查响应是否包含需要重试的错误
		shouldRetry := false
		if resp.StatusCode >= 500 || resp.StatusCode == 429 || resp.StatusCode == 529 {
			var errorResp map[string]interface{}
			if json.Valid(respBody) && json.Unmarshal(respBody, &errorResp) == nil {
				if errorObj, ok := errorResp["error"].(map[string]interface{}); ok {
					// 检查 error type
					if errorType, ok := errorObj["type"].(string); ok {
						if errorType == "overloaded_error" || errorType == "rate_limit_error" {
							shouldRetry = true
						}
					}
					// 检查错误消息
					if message, ok := errorObj["message"].(string); ok {
						lowerMsg := strings.ToLower(message)
						if strings.Contains(lowerMsg, "try again") ||
							strings.Contains(lowerMsg, "high traffic") ||
							strings.Contains(lowerMsg, "overloaded") ||
							strings.Contains(lowerMsg, "负载较高") {
							shouldRetry = true
						}
					}
				}
			}
		}

		// 如果需要重试且还有重试次数
		if shouldRetry && attempt < maxRetries {
			logger.Info("⚠️ 检测到需重试错误 (尝试 %d/%d)：status=%d, type=overloaded_error，准备重试...", attempt, maxRetries, resp.StatusCode)
			time.Sleep(time.Duration(attempt) * time.Second) // 递增延迟
			continue
		}

		// 成功或不需要重试，重新包装响应体并返回
		resp.Body = io.NopCloser(bytes.NewReader(respBody))
		if shouldRetry && attempt == maxRetries {
			logger.Info("❌ 重试 %d 次后仍然失败，终止重试", maxRetries)
		} else if attempt > 1 {
			logger.Info("✅ 重试成功 (尝试 %d/%d)", attempt, maxRetries)
		}
		return resp, attempt, nil
	}

	return lastResp, maxRetries, lastErr
}

// isParamUnsupported 判断 400 错误是否明确点名某个参数不被支持。
// 必须精确匹配“点名”的措辞，避免把 “Use 'max_completion_tokens' instead”
// 里的引用误判成 max_tokens 被拒。
func isParamUnsupported(respBody []byte, param string) bool {
	msg := strings.ToLower(string(respBody))
	if msg == "" {
		return false
	}
	p := strings.ToLower(param)
	patterns := []string{
		"unsupported parameter: '" + p + "'",
		`unsupported parameter: "` + p + `"`,
		"unsupported parameter: " + p,
		"unknown parameter: '" + p + "'",
		`unknown parameter: "` + p + `"`,
		"unknown parameter: " + p,
		"'" + p + "' is not supported",
		p + " is not supported",
	}
	for _, pattern := range patterns {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

// IsMaxTokensParamRejected 判断上游是否明确拒绝 max_tokens
// （新 OpenAI 推理模型要求改用 max_completion_tokens）。
func IsMaxTokensParamRejected(statusCode int, respBody []byte) bool {
	if statusCode != http.StatusBadRequest || len(respBody) == 0 {
		return false
	}
	return isParamUnsupported(respBody, "max_tokens")
}

// IsMaxCompletionTokensRejected 判断上游是否明确拒绝 max_completion_tokens。
// 一些旧的 OpenAI 兼容服务只认 max_tokens，需要反向降级。
func IsMaxCompletionTokensRejected(statusCode int, respBody []byte) bool {
	if statusCode != http.StatusBadRequest || len(respBody) == 0 {
		return false
	}
	return isParamUnsupported(respBody, "max_completion_tokens")
}

// IsReasoningToolsConflict 判断上游是否明确拒绝
// “function tools + reasoning_effort” 组合。
func IsReasoningToolsConflict(statusCode int, respBody []byte) bool {
	if statusCode != http.StatusBadRequest || len(respBody) == 0 {
		return false
	}
	msg := strings.ToLower(string(respBody))
	return strings.Contains(msg, "function tools with reasoning_effort are not supported") ||
		(strings.Contains(msg, "reasoning_effort") &&
			strings.Contains(msg, "function tools") &&
			strings.Contains(msg, "not supported"))
}

// RewriteReasoningEffortNone 在收到上述错误后，把请求体改成“关闭 reasoning”：
//   - OpenAI 形状：reasoning_effort = "none"
//   - Anthropic 形状：output_config.effort = "none"；已经是 none 时再尝试
//     thinking = {"type":"disabled"}
func RewriteReasoningEffortNone(body []byte) ([]byte, bool) {
	if len(body) == 0 || !json.Valid(body) {
		return body, false
	}
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return body, false
	}
	tools := asSlice(req["tools"])
	if len(tools) == 0 {
		return body, false
	}
	// gpt-6.1-* 不支持 reasoning_effort=none，重试只会换来另一条错误；
	// 保留原始错误，提示用户改用 gpt-6-sol 或其他支持 tools 的模型。
	if strings.HasPrefix(strings.ToLower(asString(req["model"])), "gpt-6.1") {
		return body, false
	}

	isOpenAIShape := false
	for _, raw := range tools {
		if asString(asMap(raw)["type"]) == "function" {
			isOpenAIShape = true
			break
		}
	}
	if isOpenAIShape {
		if asString(req["reasoning_effort"]) == "none" {
			return body, false
		}
		req["reasoning_effort"] = "none"
		patched, err := json.Marshal(req)
		if err != nil {
			return body, false
		}
		return patched, true
	}

	outputConfig := asMap(req["output_config"])
	if outputConfig == nil {
		outputConfig = map[string]interface{}{}
	}
	changed := false
	if asString(outputConfig["effort"]) != "none" {
		outputConfig["effort"] = "none"
		changed = true
	}
	req["output_config"] = outputConfig
	if !changed {
		thinking := asMap(req["thinking"])
		if thinking == nil || asString(thinking["type"]) != "disabled" {
			req["thinking"] = map[string]interface{}{"type": "disabled"}
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	patched, err := json.Marshal(req)
	if err != nil {
		return body, false
	}
	return patched, true
}

func rewriteTokenLimitParam(body []byte, from, to string) ([]byte, bool) {
	if len(body) == 0 || !json.Valid(body) {
		return body, false
	}
	var reqBody map[string]interface{}
	if err := json.Unmarshal(body, &reqBody); err != nil {
		return body, false
	}
	value, ok := reqBody[from]
	if !ok {
		return body, false
	}
	if _, exists := reqBody[to]; exists {
		return body, false
	}
	delete(reqBody, from)
	reqBody[to] = value
	patched, err := json.Marshal(reqBody)
	if err != nil {
		return body, false
	}
	return patched, true
}

// RewriteMaxTokensAsCompletion 把 JSON 请求体里的 max_tokens 改名为 max_completion_tokens。
func RewriteMaxTokensAsCompletion(body []byte) ([]byte, bool) {
	return rewriteTokenLimitParam(body, "max_tokens", "max_completion_tokens")
}

// RewriteMaxCompletionTokensAsMaxTokens 把 max_completion_tokens 降级改名为 max_tokens，
// 用于只支持旧字段的 OpenAI 兼容服务。
func RewriteMaxCompletionTokensAsMaxTokens(body []byte) ([]byte, bool) {
	return rewriteTokenLimitParam(body, "max_completion_tokens", "max_tokens")
}

// resolveRouteTarget 根据 keyID + userModel 解析出真正的目标 provider 与其下模型名，
// 同时返回映射本身（用于读取兜底配置）。
func resolveRouteTarget(keyID, userModel string) (*config.ModelMapping, *config.Provider, string, error) {
	mapping, provider, err := config.GetConfig().GetMappingForRouting(keyID, userModel)
	if err != nil {
		return nil, nil, "", err
	}
	return mapping, provider, mapping.ProviderModel, nil
}

// isFallbackStatus 判断上游状态码是否属于“模型不可用、值得切换兜底”的情况：
// 鉴权失败、额度/限流、模型不存在、超时、服务端错误。
// 400/409/413/422 等请求本身错误不在此列，避免兜底掩盖真正的问题。
func isFallbackStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized,
		http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return false
}

// resolveFallbackTarget 解析映射里配置的兜底目标。
// 未勾选启用、未配置、provider 不存在/已停用、或与主目标完全相同时返回 ok=false。
func resolveFallbackTarget(mapping *config.ModelMapping) (*config.Provider, string, bool) {
	if mapping == nil || !mapping.FallbackEnabled {
		return nil, "", false
	}
	if mapping.FallbackProviderID == "" || mapping.FallbackProviderModel == "" {
		return nil, "", false
	}
	if mapping.FallbackProviderID == mapping.ProviderID &&
		mapping.FallbackProviderModel == mapping.ProviderModel {
		return nil, "", false
	}
	provider := config.GetConfig().GetProviderByID(mapping.FallbackProviderID)
	if provider == nil || !provider.IsActive {
		return nil, "", false
	}
	return provider, mapping.FallbackProviderModel, true
}

// buildUpstreamRequest 用「原始请求体」为指定 provider/model 构建一次上游请求。
// 每次调用都从原始 body 重新解析、替换模型名并做协议转换，保证兜底重试
// 不会受上一次转换后的请求体影响（例如 Anthropic→OpenAI 转换后再转换回去会失真）。
// 返回值：请求对象、用于重试的请求体、用于历史记录的请求体。
func buildUpstreamRequest(c *gin.Context, originalBody []byte, provider *config.Provider, providerModel string, isIncomingOpenAIFormat bool, requestID string) (*http.Request, []byte, string, error) {
	bodyBytes := originalBody
	modifiedRequestBody := string(originalBody)

	// 构建目标 URL
	// 如果 BaseURL 已经是完整路径（包含 /v1/），只替换路径部分；否则拼接路径
	targetURL := provider.BaseURL
	if strings.Contains(targetURL, "/v1/") {
		idx := strings.Index(targetURL, "/v1/")
		targetURL = targetURL[:idx] + c.Request.URL.Path
		if c.Request.URL.RawQuery != "" {
			targetURL += "?" + c.Request.URL.RawQuery
		}
	} else {
		targetURL = strings.TrimSuffix(targetURL, "/") + c.Request.URL.Path
		if c.Request.URL.RawQuery != "" {
			targetURL += "?" + c.Request.URL.RawQuery
		}
	}

	// 解析请求体、替换模型参数并做格式转换
	if len(bodyBytes) > 0 && json.Valid(bodyBytes) {
		var requestBody map[string]interface{}
		if err := json.Unmarshal(bodyBytes, &requestBody); err == nil {
			requestBody["model"] = providerModel
			logger.Info("Replaced with provider model: %s", providerModel)

			if provider.IsOpenAIFormat && !isIncomingOpenAIFormat {
				logger.Info("Converting Anthropic request to OpenAI format")
				requestBody = convertClaudeToOpenAI(requestBody)
				targetURL = provider.ChatEndpointURL()
			} else if !provider.IsOpenAIFormat && isIncomingOpenAIFormat {
				logger.Info("Converting OpenAI request to Anthropic format")
				requestBody = convertOpenAIToClaudeRequest(requestBody)
				targetURL = provider.ChatEndpointURL()
			} else if provider.IsOpenAIFormat && isIncomingOpenAIFormat {
				targetURL = provider.ChatEndpointURL()
			}

			if applyToolReasoningCompat(requestBody, providerModel, provider.IsOpenAIFormat) {
				logger.Info("⚠️ 模型 %s 带 tools，已自动关闭 reasoning_effort 以兼容上游", providerModel)
			}

			bodyBytes, _ = json.Marshal(requestBody)
			// Claude Code replays its original history on every turn. DeepSeek's
			// thinking mode rejects completed tool turns from models that emitted
			// no thinking. Normalize those turns before sending, so every new turn
			// does not incur a 400 and a compatibility retry at the upstream proxy.
			thinkingType := asString(asMap(requestBody["thinking"])["type"])
			if !provider.IsOpenAIFormat && strings.HasPrefix(strings.ToLower(providerModel), "deepseek-") &&
				(thinkingType == "enabled" || thinkingType == "adaptive") {
				if patched, ok := quoteForeignToolHistory(bodyBytes); ok {
					bodyBytes = patched
					logger.Info("DeepSeek thinking 历史已在转发前兼容，保留推理模式与工具事实 request_id=%s", requestID)
				}
			}
			modifiedRequestBody = string(bodyBytes)
		}
	}

	logger.Info("📡 代理转发 - Provider: %s, BaseURL: %s, Path: %s → Target: %s", provider.Name, provider.BaseURL, c.Request.URL.Path, targetURL)

	req, err := http.NewRequest(c.Request.Method, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, nil, "", err
	}

	// 复制请求头，但替换 API Key
	for key, values := range c.Request.Header {
		// 跳过客户端的网关凭证：Authorization 与 x-api-key 都可能是我们的 key，
		// 绝不能原样透传给上游，否则会把网关密钥泄露给服务商。
		if strings.EqualFold(key, "Authorization") || strings.EqualFold(key, "X-Api-Key") {
			continue
		}
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	// 设置正确的 API Key
	req.Header.Set("Authorization", "Bearer "+provider.APIKey)
	req.Header.Set("Content-Type", "application/json")
	// 把网关的 request id 透传给上游（AI-MANA 代理会写入审计并原样返回），
	// 便于在 switchai 日志与上游 /admin 之间用同一个 ID 排查路由。
	req.Header.Set("x-request-id", requestID)

	return req, bodyBytes, modifiedRequestBody, nil
}

// proxyAttempt 表示一次向某个 provider/model 的转发结果。
type proxyAttempt struct {
	resp                *http.Response
	provider            *config.Provider
	providerModel       string
	modifiedRequestBody string
	retryCount          int
	err                 error
}

// doProxyAttempt 构建并发送一次上游请求（内部仍保留原有 3 次重试机制）。
func doProxyAttempt(c *gin.Context, originalBody []byte, provider *config.Provider, providerModel string, isIncomingOpenAIFormat bool, requestID string) proxyAttempt {
	attempt := proxyAttempt{provider: provider, providerModel: providerModel}

	req, bodyForRetry, modifiedRequestBody, err := buildUpstreamRequest(c, originalBody, provider, providerModel, isIncomingOpenAIFormat, requestID)
	if err != nil {
		attempt.err = err
		return attempt
	}
	attempt.modifiedRequestBody = modifiedRequestBody

	resp, finalAttempt, err := doRequestWithRetry(req, bodyForRetry, provider, 3)
	attempt.resp = resp
	attempt.err = err
	if finalAttempt > 0 {
		attempt.retryCount = finalAttempt - 1
	}
	return attempt
}

func proxyHandler(c *gin.Context) {
	startTime := time.Now()
	requestID := uuid.New().String()

	// GET /v1/models 在此特判分发；不能挂 r.GET("/v1/models", ...) 因为 gin v1.10
	// radix tree 不允许与 r.Any("/v1/*path", ...) 通配共存（启动会 panic）。
	if c.Request.Method == http.MethodGet && c.Request.URL.Path == "/v1/models" {
		listModelsForKey(c)
		return
	}

	// 验证服务器密钥：Authorization（Bearer/裸 key）与 x-api-key 均可
	providedKey := extractServerKey(c)
	if providedKey == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Missing authorization header or x-api-key"})
		return
	}

	// 验证密钥并获取密钥ID
	keyID, isValid := config.GetConfig().ValidateServerKey(providedKey)
	if !isValid {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or disabled server key"})
		return
	}

	// 检查密钥限额
	serverKey := config.GetConfig().GetServerKeyByID(keyID)
	if serverKey != nil {
		allowed, reason := stats.CheckKeyLimit(keyID,
			serverKey.DailyReqLimit, serverKey.TotalReqLimit)
		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": reason})
			return
		}
	}

	// 检测请求格式：Anthropic 使用 /v1/messages，OpenAI 使用 /v1/chat/completions
	isIncomingOpenAIFormat := strings.HasPrefix(c.Request.URL.Path, "/v1/chat")

	// 解析请求体以取出 user model（先 read body）
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	var requestedModel string
	if len(bodyBytes) > 0 {
		var probe map[string]interface{}
		if json.Unmarshal(bodyBytes, &probe) == nil {
			if m, ok := probe["model"].(string); ok {
				requestedModel = m
			}
		}
	}

	// userModel 保留用户原始请求的模型名（mapping 之前的值），用于历史记录
	userModel := requestedModel

	// 严格模式：通过 key + user_model 路由（mapping 同时带回兜底配置）
	mapping, provider, providerModel, err := resolveRouteTarget(keyID, userModel)
	if err != nil {
		status := http.StatusForbidden
		if errors.Is(err, config.ErrConfiguredProviderMissing) {
			status = http.StatusInternalServerError
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}

	// 解析原始请求体判断是否流式（两种转发路径共用；不修改 bodyBytes）
	isStream := false
	if len(bodyBytes) > 0 && json.Valid(bodyBytes) {
		var probe map[string]interface{}
		if json.Unmarshal(bodyBytes, &probe) == nil {
			if stream, ok := probe["stream"].(bool); ok {
				isStream = stream
			}
		}
	}

	clientIP := c.ClientIP()
	fallbackProvider, fallbackModel, hasFallback := resolveFallbackTarget(mapping)

	// Quota gate: 当 provider 的额度被 toggle ON 且任一窗口 >= 阈值时，
	// 配置了兜底就直接切兜底；否则在 URL 构建之前返回 403，避免继续计费。
	// 阈值由用户在 UI 配置（默认 99）；防御 <=0 走 DB DEFAULT 99 兜底。
	threshold := provider.QuotaBlockThreshold
	if threshold <= 0 {
		threshold = 99
	}

	var attempt proxyAttempt
	if blocked, info := quota.IsBlocked(provider.ID, float64(threshold)); blocked {
		if !hasFallback {
			windowName := "区间"
			if info.Window == "weekly" {
				windowName = "本周"
			}
			c.JSON(http.StatusForbidden, gin.H{
				"error": fmt.Sprintf("上游账户额度不足(%s窗口已用 %.1f%%)，将于 %s 后重置",
					windowName, info.UsedPercent, info.ResetInHuman),
				"window":       info.Window,
				"used_percent": info.UsedPercent,
				"reset_in_sec": info.ResetInSec,
			})
			return
		}
		// 主 provider 已被本地额度门禁拦截 → 不再打主上游，直接使用兜底（仅一次）。
		logger.Info("⚠️ 主 provider %s 触发额度门禁，直接切换兜底 → %s: %s",
			provider.Name, fallbackProvider.Name, fallbackModel)
		attempt = doProxyAttempt(c, bodyBytes, fallbackProvider, fallbackModel, isIncomingOpenAIFormat, requestID)
	} else if hasFallback && providerRateLimitBreaker.isOpen(provider.ID) {
		// 主 provider 连续 429 触发熔断 → 冷却期内直接走兜底，不再请求主上游。
		logger.Info("⚡ 供应商 %s 处于 429 熔断冷却期，直接使用兜底 → %s: %s",
			provider.Name, fallbackProvider.Name, fallbackModel)
		attempt = doProxyAttempt(c, bodyBytes, fallbackProvider, fallbackModel, isIncomingOpenAIFormat, requestID)
	} else {
		attempt = doProxyAttempt(c, bodyBytes, provider, providerModel, isIncomingOpenAIFormat, requestID)

		// 记录主供应商的 429 连续次数：连续 3 次进入 1 分钟熔断；
		// 其它结果（成功/非 429 错误/网络错误）会打断连续计数。
		if attempt.err != nil {
			providerRateLimitBreaker.recordNon429(provider.ID)
		} else if attempt.resp != nil {
			if attempt.resp.StatusCode == http.StatusTooManyRequests {
				if opened := providerRateLimitBreaker.recordPrimary429(provider.ID); opened {
					logger.Info("🔌 供应商 %s 连续 %d 次 429，进入 %s 熔断（期间直接走兜底）",
						provider.Name, rateLimitBreakerThreshold, rateLimitBreakerCooldown)
				}
			} else {
				providerRateLimitBreaker.recordNon429(provider.ID)
			}
		}

		// 主目标不可用（网络错误/指定错误码）且配置了兜底 → 只切换一次。
		needFallback := attempt.err != nil ||
			(attempt.resp != nil && isFallbackStatus(attempt.resp.StatusCode))
		if needFallback && hasFallback {
			status := 0
			if attempt.resp != nil {
				status = attempt.resp.StatusCode
				attempt.resp.Body.Close()
			}
			logger.Info("⚠️ 主模型不可用(provider=%s status=%d err=%v)，兜底切换一次 → %s: %s",
				provider.Name, status, attempt.err, fallbackProvider.Name, fallbackModel)
			attempt = doProxyAttempt(c, bodyBytes, fallbackProvider, fallbackModel, isIncomingOpenAIFormat, requestID)
		}
	}

	if attempt.err != nil {
		logger.Error("❌ Proxy error after retries: %v", attempt.err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to proxy request after retries"})
		return
	}
	resp := attempt.resp
	defer resp.Body.Close()

	// 兜底生效时，后续响应处理与历史统计使用实际生效的 provider/model。
	provider = attempt.provider
	providerModel = attempt.providerModel
	actualModel := providerModel
	modifiedRequestBody := attempt.modifiedRequestBody
	retryCount := attempt.retryCount

	logger.Info("📥 收到目标服务器响应 - Status: %d, Content-Type: %s, Content-Encoding: %s",
		resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"))

	// 复制响应头，但跳过编码相关的头
	// Go 的 http.Client 会自动解压 gzip，所以不应该转发 Content-Encoding
	for key, values := range resp.Header {
		// 跳过这些头，因为内容已经被自动解压或长度会改变
		if key == "Content-Encoding" || key == "Content-Length" {
			continue
		}
		for _, value := range values {
			c.Header(key, value)
		}
	}

	// 处理流式响应。上游返回错误或 JSON 时按非流式透传/转换，
	// 避免转换器把错误体当成事件流吞掉。
	contentType := resp.Header.Get("Content-Type")
	if isStream && resp.StatusCode < http.StatusBadRequest && !strings.Contains(contentType, "application/json") {
		handleStreamResponse(c, resp, provider, requestID, startTime, c.Request.Method, c.Request.URL.Path, modifiedRequestBody, c.Request.Header, requestedModel, actualModel, userModel, keyID, clientIP, isIncomingOpenAIFormat, retryCount)
		return
	}

	// 处理非流式响应
	handleNonStreamResponse(c, resp, provider, requestID, startTime, c.Request.Method, c.Request.URL.Path, modifiedRequestBody, c.Request.Header, requestedModel, actualModel, userModel, keyID, clientIP, isIncomingOpenAIFormat, retryCount)
}

// handleStreamResponse 处理流式响应（SSE）
func handleStreamResponse(c *gin.Context, resp *http.Response, provider *config.Provider, requestID string, startTime time.Time, method, path, requestBody string, requestHeaders http.Header, requestedModel, actualModel, userModel string, keyID, clientIP string, isIncomingOpenAIFormat bool, retryCount int) {
	var firstTokenTime time.Time

	c.Status(resp.StatusCode)
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		logger.Info("Streaming not supported")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Streaming not supported"})
		return
	}

	// 根据 Content-Encoding 处理解压
	var reader io.Reader = resp.Body
	contentEncoding := resp.Header.Get("Content-Encoding")
	if contentEncoding != "" && contentEncoding != "identity" {
		if decompressed, err := decompressResponse(resp.Body, contentEncoding); err == nil {
			reader = bytes.NewReader(decompressed)
			logger.Info("Decompressed stream response with %s, decompressed size: %d",
				contentEncoding, len(decompressed))
		} else {
			logger.Error("❌ 解压流式响应失败: %v, Content-Encoding: %s", err, contentEncoding)
		}
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int
	var model string
	firstToken := true
	var responseBody strings.Builder

	// 请求格式与提供商格式不一致时，需要状态化转换流式事件：
	//   provider 是 OpenAI 格式：上游 OpenAI SSE -> 客户端 Anthropic SSE
	//   provider 是 Anthropic 格式：上游 Anthropic SSE -> 客户端 OpenAI SSE
	needsConversion := provider.IsOpenAIFormat != isIncomingOpenAIFormat
	var o2c *openAIToClaudeStream
	var c2o *claudeToOpenAIStream
	if needsConversion {
		if provider.IsOpenAIFormat {
			o2c = newOpenAIToClaudeStream()
		} else {
			c2o = newClaudeToOpenAIStream()
		}
	}

	writeFrame := func(frame string) bool {
		if frame == "" {
			return true
		}
		if _, err := c.Writer.Write([]byte(frame)); err != nil {
			return false
		}
		flusher.Flush()
		responseBody.WriteString(frame)
		if firstToken {
			firstTokenTime = time.Now()
			firstToken = false
		}
		return true
	}

	writeFrames := func(frames []string) bool {
		for _, frame := range frames {
			if !writeFrame(frame) {
				return false
			}
		}
		return true
	}

	for scanner.Scan() {
		line := strings.TrimRight(string(scanner.Bytes()), "\r")

		if needsConversion {
			// 转换模式只消费 data: 负载；event: 行和空行由转换器重新生成。
			data, ok := sseDataPayload(line)
			if !ok {
				continue
			}
			if data == "[DONE]" {
				if o2c != nil && !writeFrames(o2c.Finish()) {
					return
				}
				if c2o != nil && !writeFrames(c2o.Finish()) {
					return
				}
				continue
			}
			if o2c != nil {
				if !writeFrames(o2c.Feed(data)) {
					return
				}
			} else {
				if !writeFrames(c2o.Feed(data)) {
					return
				}
			}
			continue
		}

		// 格式一致，原样转发。
		if _, err := c.Writer.Write([]byte(line + "\n")); err != nil {
			return
		}
		flusher.Flush()
		responseBody.WriteString(line)
		responseBody.WriteString("\n")

		if firstToken {
			firstTokenTime = time.Now()
			firstToken = false
		}

		if data, ok := sseDataPayload(line); ok && data != "[DONE]" {
			var streamData map[string]interface{}
			if err := json.Unmarshal([]byte(data), &streamData); err == nil {
				if m, ok := streamData["model"].(string); ok && m != "" {
					model = m
				}
				snap := extractStreamUsage(streamData, provider.IsOpenAIFormat)
				snap.apply(&inputTokens, &outputTokens, &cacheReadTokens, &cacheWriteTokens)
			}
		}
	}

	if o2c != nil {
		if !writeFrames(o2c.Finish()) {
			return
		}
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens = o2c.Usage()
		model = o2c.ModelName()
	} else if c2o != nil {
		if !writeFrames(c2o.Finish()) {
			return
		}
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens = c2o.Usage()
		model = c2o.ModelName()
	}

	duration := time.Since(startTime).Milliseconds()
	timeToFirst := int64(0)
	if !firstTokenTime.IsZero() {
		timeToFirst = firstTokenTime.Sub(startTime).Milliseconds()
	}

	// 如果响应中没有模型信息，使用实际调用的模型（provider_model）用于统计
	if model == "" {
		model = actualModel
	}

	// 如果没有获取到模型信息，使用默认值
	if model == "" {
		model = "unknown"
	}

	// 始终记录统计信息
	stats.RecordUsage(provider.ID, provider.Name, model, userModel, "stream", "claude",
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, duration, timeToFirst, keyID, clientIP)

	// Save to history
	history.AddRecord(history.RequestRecord{
		ID:               requestID,
		Timestamp:        startTime,
		Method:           method,
		Path:             path,
		ClientIP:         clientIP,
		KeyID:            keyID,
		Provider:         provider.Name,
		Model:            model,
		UserModel:        userModel,
		StatusCode:       resp.StatusCode,
		Duration:         duration,
		RequestBody:      requestBody,
		ResponseBody:     responseBody.String(),
		RequestHeaders:   requestHeaders,
		ResponseHeaders:  resp.Header,
		RequestSize:      int64(len(requestBody)),
		ResponseSize:     int64(responseBody.Len()),
		InputTokens:      inputTokens,
		OutputTokens:     outputTokens,
		CacheReadTokens:  cacheReadTokens,
		CacheWriteTokens: cacheWriteTokens,
		TotalTokens:      inputTokens + outputTokens + cacheReadTokens + cacheWriteTokens,
		RetryCount:       retryCount,
	})
}

// decompressResponse 根据 Content-Encoding 解压响应内容
func decompressResponse(body io.Reader, contentEncoding string) ([]byte, error) {
	switch strings.ToLower(contentEncoding) {
	case "gzip":
		gzReader, err := gzip.NewReader(body)
		if err != nil {
			return nil, err
		}
		defer gzReader.Close()
		return io.ReadAll(gzReader)
	case "deflate":
		flateReader := flate.NewReader(body)
		defer flateReader.Close()
		return io.ReadAll(flateReader)
	case "zlib":
		zlibReader, err := zlib.NewReader(body)
		if err != nil {
			return nil, err
		}
		defer zlibReader.Close()
		return io.ReadAll(zlibReader)
	case "br":
		return io.ReadAll(brotli.NewReader(body))
	default:
		// 未知的编码格式或无编码，直接返回原始内容
		return io.ReadAll(body)
	}
}

// handleNonStreamResponse 处理非流式响应
func handleNonStreamResponse(c *gin.Context, resp *http.Response, provider *config.Provider, requestID string, startTime time.Time, method, path, requestBody string, requestHeaders http.Header, requestedModel, actualModel, userModel string, keyID, clientIP string, isIncomingOpenAIFormat bool, retryCount int) {
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		logger.Error("❌ 读取响应体失败: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read response"})
		return
	}

	// 打印响应基本信息
	logger.Info("📥 响应信息 - Status: %d, Content-Type: %s, Content-Encoding: %s, Body大小: %d",
		resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"), len(respBody))

	// 根据 Content-Encoding 尝试解压
	contentEncoding := resp.Header.Get("Content-Encoding")
	if contentEncoding != "" && contentEncoding != "identity" {
		if decompressed, err := decompressResponse(bytes.NewReader(respBody), contentEncoding); err == nil {
			respBody = decompressed
			logger.Info("✅ 解压成功: %s, 原始大小: %d, 解压后大小: %d",
				contentEncoding, len(respBody), len(decompressed))
		} else {
			logger.Error("❌ 解压失败: %v, Content-Encoding: %s", err, contentEncoding)
		}
	}

	// 打印响应体前200字节用于调试
	respPreview := respBody
	if len(respPreview) > 200 {
		respPreview = respPreview[:200]
	}
	logger.Info("📄 响应体预览: %s", string(respPreview))

	model := actualModel
	var inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int

	// 解析响应以获取 token 使用情况和模型信息
	var responseBodyForHistory string
	if resp.StatusCode == 200 && len(respBody) > 0 {
		if m, in, out, cacheRead, cacheWrite := extractResponseUsage(respBody, provider.IsOpenAIFormat); m != "" || in+out+cacheRead+cacheWrite > 0 {
			if m != "" {
				model = m
			}
			inputTokens, outputTokens = in, out
			cacheReadTokens, cacheWriteTokens = cacheRead, cacheWrite
			logger.Info("✅ JSON解析成功 - Model: %s, InputTokens: %d, OutputTokens: %d, CacheRead: %d, CacheWrite: %d",
				model, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens)
		}
		responseBodyForHistory = string(respBody)
	}

	// 如果模型仍然为空，使用默认值
	if model == "" {
		model = "unknown"
	}

	// 记录统计信息
	duration := time.Since(startTime).Milliseconds()
	stats.RecordUsage(provider.ID, provider.Name, model, userModel, "non-stream", "claude",
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, duration, 0, keyID, clientIP)

	// Save to history
	history.AddRecord(history.RequestRecord{
		ID:               requestID,
		Timestamp:        startTime,
		Method:           method,
		Path:             path,
		ClientIP:         clientIP,
		KeyID:            keyID,
		Provider:         provider.Name,
		Model:            model,
		UserModel:        userModel,
		StatusCode:       resp.StatusCode,
		Duration:         duration,
		RequestBody:      requestBody,
		ResponseBody:     responseBodyForHistory,
		RequestHeaders:   requestHeaders,
		ResponseHeaders:  resp.Header,
		RequestSize:      int64(len(requestBody)),
		ResponseSize:     int64(len(respBody)),
		InputTokens:      inputTokens,
		OutputTokens:     outputTokens,
		CacheReadTokens:  cacheReadTokens,
		CacheWriteTokens: cacheWriteTokens,
		TotalTokens:      inputTokens + outputTokens + cacheReadTokens + cacheWriteTokens,
		RetryCount:       retryCount,
	})

	// 如果请求格式与提供商格式不匹配，需要转换响应格式
	needsConversion := provider.IsOpenAIFormat != isIncomingOpenAIFormat
	if needsConversion && resp.StatusCode == 200 && len(respBody) > 0 {
		if !provider.IsOpenAIFormat && isIncomingOpenAIFormat {
			// 提供商是 Anthropic 格式，请求是 OpenAI 格式，响应是 Anthropic，需要转为 OpenAI
			var claudeResp map[string]interface{}
			if json.Unmarshal(respBody, &claudeResp) == nil {
				openaiResp := convertClaudeToOpenAIResponse(claudeResp)
				if converted, err := json.Marshal(openaiResp); err == nil {
					respBody = converted
					logger.Info("✅ 非流式响应已从 Claude 转换为 OpenAI 格式")
				}
			}
		} else if provider.IsOpenAIFormat && !isIncomingOpenAIFormat {
			// 提供商是 OpenAI 格式，请求是 Anthropic 格式，响应是 OpenAI，需要转为 Anthropic
			var openaiResp map[string]interface{}
			if json.Unmarshal(respBody, &openaiResp) == nil {
				claudeResp := convertOpenAIToClaude(openaiResp)
				if converted, err := json.Marshal(claudeResp); err == nil {
					respBody = converted
					logger.Info("✅ 非流式响应已从 OpenAI 转换为 Claude 格式")
				}
			}
		}
	}

	// 原封不动透传响应体，不做任何格式化处理
	c.Data(resp.StatusCode, resp.Header.Get("Content-Type"), respBody)
}
