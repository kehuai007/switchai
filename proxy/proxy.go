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
	config.ModelProfile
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
	config.ModelProfile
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
	anthropic := c.GetHeader("anthropic-version") != ""
	path := "/v1/responses"
	if anthropic {
		path = "/v1/messages"
	}
	providers := map[string]config.Provider{}
	for _, p := range config.GetConfig().ProvidersSnapshot() {
		providers[p.ID] = p
	}
	profiles := make(map[string]config.ModelProfile, len(mappings))
	for _, m := range mappings {
		profiles[m.UserModel] = aliasProfile(providers, m, path)
	}
	if anthropic {
		resp := buildAnthropicModelsList(mappings)
		for i, r := range resp.Data {
			resp.Data[i].ModelProfile = profiles[r.ID]
		}
		c.JSON(http.StatusOK, resp)
		return
	}
	resp := buildModelsListResponse(mappings)
	for i, r := range resp.Data {
		resp.Data[i].ModelProfile = profiles[r.ID]
	}
	c.JSON(http.StatusOK, resp)
}

// doRequestWithRetry 执行请求并在遇到 "try again" 错误时自动重试
// finalAttempt 是最后一次执行的 attempt 编号（从 1 开始）。调用方用 finalAttempt-1 得到额外重试次数。
func doRequestWithRetry(req *http.Request, bodyBytes []byte, provider *config.Provider, maxRetries int) (resp *http.Response, finalAttempt int, err error) {
	return sendWithRetry(req, bodyBytes, maxRetries, nil)
}

func sendWithRetry(req *http.Request, bodyBytes []byte, maxRetries int, state *proxyAttempt) (resp *http.Response, finalAttempt int, err error) {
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
		if err := req.Context().Err(); err != nil {
			return nil, attempt - 1, err
		}
		payload := bodyBytes
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(payload)), nil }
		req.Body, _ = req.GetBody()
		if state != nil && attempt > 1 {
			state.modifiedRequestBody = historyBody(payload)
			state.requestSize = int64(len(payload))
		}

		if state != nil && state.run != nil {
			state.run.step(state.provider, state.providerModel, attempt, "network")
		}
		resp, err := sendUpstream(req, state)
		if state != nil {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			if state.run != nil {
				state.run.steps[state.run.current].Status = status
				if err != nil {
					state.note(errorReason(err))
				} else {
					state.note(fmt.Sprintf("http_%d", status))
				}
			}
			logger.Info("upstream request_id=%s target=%s model=%s attempt=%d bytes=%d status=%d", req.Header.Get("X-Request-Id"), state.provider.ID, state.providerModel, attempt, len(payload), status)
		}
		if err != nil {
			lastErr = err
			if attempt < maxRetries {
				logger.Info("⚠️ 请求失败 (尝试 %d/%d): %v，准备重试...", attempt, maxRetries, err)
				if e := retryDelay(req.Context(), attempt); e != nil {
					return nil, attempt, e
				} // 递增延迟
				continue
			}
			return nil, attempt, err
		}

		// Successful streams go directly to the downstream scanner. Only bounded
		// non-streaming payloads and HTTP errors need buffering for retries.
		if err := openResponseBody(resp); err != nil {
			resp.Body.Close()
			return nil, attempt, err
		}
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if resp.StatusCode < 400 && (strings.Contains(ct, "text/event-stream") || state != nil && state.stream && !strings.Contains(ct, "json")) {
			return resp, attempt, nil
		}
		limit := byteLimit("SWITCHAI_MAX_RESPONSE_MIB")
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		resp.Body.Close()
		if err != nil {
			return nil, attempt, err
		}
		if int64(len(respBody)) > limit {
			return nil, attempt, errors.New("upstream response exceeds configured size")
		}
		if resp.StatusCode >= 400 {
			state.noteUsage(respBody)
		}
		// 参数兼容重试：部分 OpenAI 系模型（如 gpt-6）在 Anthropic 兼容层下仍拒收
		// max_tokens，要求改用 max_completion_tokens；而 Anthropic 协议客户端固定发送
		// max_tokens，原样透传会被上游 400。检测到该错误后把参数改名重试一次。
		if !compatMaxTokensTried && attempt < maxRetries && IsMaxTokensParamRejected(resp.StatusCode, respBody) {
			if patched, ok := RewriteMaxTokensAsCompletion(bodyBytes); ok {
				bodyBytes = patched
				req.ContentLength = int64(len(patched))
				compatMaxTokensTried = true
				state.note("fix_max_tokens")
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
				state.note("fix_completion_tokens")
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
				state.note("fix_reasoning")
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
				state.note("fix_history")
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
			state.note(fmt.Sprintf("http_%d", resp.StatusCode))
			logger.Info("⚠️ 检测到需重试错误 (尝试 %d/%d)：status=%d, type=overloaded_error，准备重试...", attempt, maxRetries, resp.StatusCode)
			if e := retryDelay(req.Context(), attempt); e != nil {
				return nil, attempt, e
			} // 递增延迟
			continue
		}

		// 成功或不需要重试，重新包装响应体并返回
		resp.Body = &responseBuffer{bytes.NewReader(respBody), respBody}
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
	if err := decodeJSON(body, &req); err != nil {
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
	if err := decodeJSON(body, &reqBody); err != nil {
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
	case 529, http.StatusUnauthorized,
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

// proxyAttempt 表示一次向某个 provider/model 的转发结果。
type proxyAttempt struct {
	run                                  *routeRun
	stream, imageRejected, embeddedError bool
	resp                                 *http.Response
	provider                             *config.Provider
	providerModel                        string
	modifiedRequestBody                  string
	requestSize                          int64
	retryCount                           int
	err                                  error
}

// doProxyAttempt 构建并发送一次上游请求（各目标共享总次数和时长预算）。
func doProxyAttempt(c *gin.Context, originalBody []byte, provider *config.Provider, providerModel string, isIncomingOpenAIFormat bool, requestID string, runs ...*routeRun) proxyAttempt {
	attempt := proxyAttempt{provider: provider, providerModel: providerModel}

	req, bodyForRetry, modifiedRequestBody, err := buildUpstreamRequest(c, originalBody, provider, providerModel, isIncomingOpenAIFormat, requestID)
	if err != nil {
		attempt.err = err
		return attempt
	}
	attempt.modifiedRequestBody = modifiedRequestBody
	attempt.requestSize = int64(len(bodyForRetry))

	in, _ := c.Value("gateway.input").(*gatewayInput)
	attempt.stream = in != nil && in.stream
	maxAttempts := 3
	if len(runs) > 0 {
		run := runs[0]
		attempt.run = run
		req = req.WithContext(run.ctx)
		maxAttempts = min(run.policy.MaxAttempts, run.limit-run.sent)
	}
	resp, finalAttempt, err := sendWithRetry(req, bodyForRetry, maxAttempts, &attempt)
	attempt.resp = resp
	attempt.err = err
	inspectAttempt(&attempt, in != nil && in.images > 0)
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
	if serverKey == nil || !serverKey.IsEnabled {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or disabled server key"})
		return
	}
	reservation, err := stats.ReserveKeyRequest(keyID, serverKey.DailyReqLimit, serverKey.TotalReqLimit)
	if err != nil {
		status := http.StatusForbidden
		if errors.Is(err, stats.ErrUsageUnavailable) {
			status = http.StatusServiceUnavailable
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	defer reservation.Release()
	clientName, clientVersion := history.IdentifyClient(c.Request.Header)
	reservation.SetClient(clientName, clientVersion)

	path := c.Request.URL.Path
	switch path {
	case "/v1/messages", "/v1/messages/count_tokens", "/v1/chat/completions", "/v1/responses":
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "unsupported endpoint"})
		return
	}
	isIncomingOpenAIFormat := path == "/v1/chat/completions" || path == "/v1/responses"
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, byteLimit("SWITCHAI_MAX_REQUEST_MIB")))
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			c.JSON(413, gin.H{"error": "request exceeds configured size"})
		} else {
			c.JSON(400, gin.H{"error": "failed to read request"})
		}
		return
	}
	in, err := parseInput(bodyBytes)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	in.codex = strings.HasPrefix(clientName, "Codex")
	c.Set("gateway.input", in)
	c.Header("X-Request-Id", requestID)
	userModel := asString(in.payload["model"])
	isStream := in.stream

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

	clientIP := c.ClientIP()
	run, cancel := newRun(c.Request.Context(), mapping, startTime, in.images)
	defer cancel()
	attempt := run.execute(c, bodyBytes, provider, mapping, isIncomingOpenAIFormat, requestID)
	if attempt.err != nil || attempt.resp == nil {
		run.fail(c, attempt, requestID, keyID, userModel)
		return
	}
	defer func() {
		if run.probe != nil {
			run.probe.finish("canceled")
		}
	}()
	// Release the parsed conversation before a long response.
	run.functionNames = in.functionNames
	c.Set("gateway.input", nil)
	resp := attempt.resp
	if in.skippedSearch && attempt.provider.Protocol(path) != config.Responses {
		resp.Header.Set("X-SwitchAI-Skipped-Tools", "web_search")
	}
	defer resp.Body.Close()
	logger.Info("route request_id=%s images=%d attempts=%d retries=%d status=%d", requestID, in.images, run.sent, run.retries, resp.StatusCode)
	// 兜底生效时，后续响应处理与历史统计使用实际生效的 provider/model。
	provider = attempt.provider
	providerModel = attempt.providerModel
	actualModel := providerModel
	modifiedRequestBody := attempt.modifiedRequestBody
	retryCount := run.retries

	logger.Info("📥 收到目标服务器响应 - Status: %d, Content-Type: %s, Content-Encoding: %s",
		resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"))

	// 复制响应头，但跳过编码相关的头
	// Go 的 http.Client 会自动解压 gzip，所以不应该转发 Content-Encoding
	for key, values := range resp.Header {
		// 跳过这些头，因为内容已经被自动解压或长度会改变
		if key == "Content-Encoding" || key == "Content-Length" || key == "X-Request-Id" || key == "Connection" {
			continue
		}
		for _, value := range values {
			c.Header(key, value)
		}
	}

	// 处理流式响应。上游返回错误或 JSON 时按非流式透传/转换，
	// 避免转换器把错误体当成事件流吞掉。
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode < 400 && (strings.Contains(contentType, "text/event-stream") || isStream && !strings.Contains(contentType, "json")) {
		handleStreamResponse(c, resp, provider, requestID, startTime, c.Request.Method, c.Request.URL.Path, modifiedRequestBody, c.Request.Header, attempt.requestSize, actualModel, userModel, keyID, clientIP, isIncomingOpenAIFormat, retryCount, reservation, run)
		return
	}

	// 处理非流式响应
	handleNonStreamResponse(c, resp, provider, requestID, startTime, c.Request.Method, c.Request.URL.Path, modifiedRequestBody, c.Request.Header, attempt.requestSize, actualModel, userModel, keyID, clientIP, isIncomingOpenAIFormat, retryCount, reservation, run)
}

// Ignore role-only chunks, pings, signatures and empty deltas.
func firstBusinessDelta(kind string, raw any) bool {
	switch kind {
	case "response.output_text.delta", "response.function_call_arguments.delta", "response.reasoning_summary_text.delta":
		return asString(raw) != ""
	}
	d := asMap(raw)
	for _, key := range []string{"text", "thinking", "partial_json", "content", "reasoning_content", "reasoning"} {
		if asString(d[key]) != "" {
			return true
		}
	}
	for _, call := range asSlice(d["tool_calls"]) {
		fn := asMap(asMap(call)["function"])
		if asString(fn["name"]) != "" || asString(fn["arguments"]) != "" {
			return true
		}
	}
	return false
}

// handleStreamResponse 处理流式响应（SSE）
func handleStreamResponse(c *gin.Context, resp *http.Response, provider *config.Provider, requestID string, startTime time.Time, method, path, requestBody string, requestHeaders http.Header, requestSize int64, actualModel, userModel string, keyID, clientIP string, isIncomingOpenAIFormat bool, retryCount int, reservation *stats.KeyReservation, run *routeRun) {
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

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), int(byteLimit("SWITCHAI_MAX_RESPONSE_MIB")))
	var inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int
	var model string
	var responseBody strings.Builder
	var responseSize int64
	status := resp.StatusCode
	completed, upstreamFailed, writeFailed := false, false, false

	// 请求格式与提供商格式不一致时，需要状态化转换流式事件：
	//   provider 是 OpenAI 格式：上游 OpenAI SSE -> 客户端 Anthropic SSE
	//   provider 是 Anthropic 格式：上游 Anthropic SSE -> 客户端 OpenAI SSE
	needsConversion := provider.IsOpenAIFormat != isIncomingOpenAIFormat
	var o2c *openAIToClaudeStream
	var c2o *claudeToOpenAIStream
	bridge := newProtocolOutput(provider, path, actualModel, true, run.functionNames)
	if bridge != nil {
		needsConversion = true
	} else if needsConversion {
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
		if _, err := io.WriteString(c.Writer, frame); err != nil {
			writeFailed = true
			return false
		}
		flusher.Flush()
		responseSize += int64(len(frame))
		if responseSize <= history.MaxStoredBody {
			responseBody.WriteString(frame)
		} else if responseBody.Len() != len(history.OmittedBody) || responseBody.String() != history.OmittedBody {
			responseBody.Reset()
			responseBody.WriteString(history.OmittedBody)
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
		line := scanner.Text()
		data, hasData := sseDataPayload(line)
		if !needsConversion && !writeFrame(line+"\n") {
			break
		}
		if !hasData || data == "" {
			continue
		}
		if data == "[DONE]" {
			if bridge != nil && bridge.wire != config.Chat {
				break
			}
			completed = true
			if needsConversion {
				break
			}
			continue
		}
		var event map[string]any
		var decodeErr error
		if bridge != nil {
			decodeErr = decodeJSON([]byte(data), &event)
		} else {
			decodeErr = json.Unmarshal([]byte(data), &event)
		}
		if decodeErr != nil {
			if needsConversion {
				completed = false
				break
			}
			continue
		}
		if bridge != nil {
			bridge.feed(event)
			if firstTokenTime.IsZero() && bridge.bytes > 0 {
				firstTokenTime = time.Now()
			}
			if bridge.failed {
				upstreamFailed = true
				writeFrame(bridge.errorFrame())
				break
			}
			if !writeFrames(bridge.takeFrames()) {
				break
			}
			completed = bridge.completed
			if completed && (bridge.wire == config.Responses || bridge.wire == config.Messages) {
				break
			}
			continue
		}
		kind := asString(event["type"])
		if event["error"] != nil || kind == "error" || kind == "response.failed" {
			upstreamFailed = true
		}
		if kind == "message_stop" || kind == "response.completed" || kind == "response.incomplete" {
			completed = true
		}
		choices := asSlice(event["choices"])
		delta := event["delta"]
		if len(choices) > 0 {
			choice := asMap(choices[0])
			delta = choice["delta"]
			if choice["finish_reason"] != nil {
				completed = true
			}
		}
		if firstTokenTime.IsZero() && firstBusinessDelta(kind, delta) {
			firstTokenTime = time.Now()
		}
		if !needsConversion {
			if m := asString(event["model"]); m != "" {
				model = m
			}
			snap := extractStreamUsage(event, provider.IsOpenAIFormat)
			snap.apply(&inputTokens, &outputTokens, &cacheReadTokens, &cacheWriteTokens)
			continue
		}
		if o2c != nil {
			if !writeFrames(o2c.feedChunk(event)) {
				break
			}
			if o2c.finished {
				upstreamFailed = true
				break
			}
		} else {
			if !writeFrames(c2o.feedEvent(event)) {
				break
			}
			if c2o.finished {
				break
			}
		}
	}
	switch {
	case writeFailed || c.Request.Context().Err() != nil:
		status = 499
	case upstreamFailed:
		status = http.StatusBadGateway
	case scanner.Err() != nil || !completed:
		status = http.StatusBadGateway
		if isTimeout(scanner.Err()) || isTimeout(run.ctx.Err()) {
			status = http.StatusGatewayTimeout
		}
		logger.Error("incomplete upstream stream request_id=%s err=%v", requestID, scanner.Err())
		if !c.Writer.Written() {
			c.Status(status)
		}
		failure := map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "upstream stream incomplete or event too large"}}
		if bridge != nil {
			writeFrame(bridge.errorFrame())
		} else if isIncomingOpenAIFormat {
			writeFrame(openAIStreamFrame(failure))
		} else {
			writeFrame(anthropicSSEFrame("error", failure))
		}
	case bridge != nil:
		if _, err := bridge.finish(); err != nil {
			status = 502
			writeFrame(bridge.errorFrame())
		} else if !writeFrames(bridge.takeFrames()) {
			status = 499
		}
	case o2c != nil:
		if !writeFrames(o2c.Finish()) {
			status = 499
		}
	case c2o != nil:
		if !writeFrames(c2o.Finish()) {
			status = 499
		}
	}
	if bridge != nil {
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, model = bridge.in, bridge.out, bridge.read, bridge.write, bridge.model
	} else if o2c != nil {
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens = o2c.Usage()
		model = o2c.ModelName()
	} else if c2o != nil {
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

	route := run.complete(status, responseSize > 0, inputTokens+outputTokens+cacheReadTokens+cacheWriteTokens)
	reservation.SetOutcome(run.outcome(requestID, status, model, duration, timeToFirst, stats.Tokens{Input: inputTokens, Output: outputTokens, CacheRead: cacheReadTokens, CacheWrite: cacheWriteTokens}))
	// 始终记录统计信息
	reservation.RecordUsage(provider.ID, provider.Name, model, userModel, "stream", "claude",
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, duration, timeToFirst, clientIP)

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
		StatusCode:       status,
		Duration:         duration,
		RequestBody:      requestBody,
		ResponseBody:     responseBody.String(),
		RequestHeaders:   requestHeaders,
		ResponseHeaders:  resp.Header,
		RequestSize:      requestSize,
		ResponseSize:     responseSize,
		InputTokens:      inputTokens,
		OutputTokens:     outputTokens,
		CacheReadTokens:  cacheReadTokens,
		CacheWriteTokens: cacheWriteTokens,
		TotalTokens:      inputTokens + outputTokens + cacheReadTokens + cacheWriteTokens,
		RetryCount:       retryCount,
		Route:            route,
	})
}

// openResponseBody wraps decoders without reading the stream to EOF.
func openResponseBody(resp *http.Response) error {
	original := resp.Body
	reader := original
	encoding := strings.ToLower(resp.Header.Get("Content-Encoding"))
	var decoded io.ReadCloser
	var err error
	switch encoding {
	case "", "identity":
		resp.Body = reader
		return nil
	case "gzip":
		decoded, err = gzip.NewReader(reader)
	case "deflate":
		decoded = flate.NewReader(reader)
	case "zlib":
		decoded, err = zlib.NewReader(reader)
	case "br":
		decoded = io.NopCloser(brotli.NewReader(reader))
	default:
		return fmt.Errorf("unsupported upstream content encoding %q", encoding)
	}
	if err != nil {
		return err
	}
	resp.Body = &streamBody{decoded, closeBoth{decoded, original}}
	resp.Header.Del("Content-Encoding")
	return nil
}

type closeBoth struct{ decoder, body io.Closer }

func (c closeBoth) Close() error { return errors.Join(c.decoder.Close(), c.body.Close()) }

func handleNonStreamResponse(c *gin.Context, resp *http.Response, provider *config.Provider, requestID string, startTime time.Time, method, path, requestBody string, requestHeaders http.Header, requestSize int64, actualModel, userModel string, keyID, clientIP string, isIncomingOpenAIFormat bool, retryCount int, reservation *stats.KeyReservation, run *routeRun) {
	buffer, ok := resp.Body.(*responseBuffer)
	if !ok {
		c.JSON(502, gin.H{"error": "unexpected response type"})
		return
	}
	respBody := buffer.data
	model := actualModel
	var inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int

	// 解析响应以获取 token 使用情况和模型信息
	responseBodyForHistory := historyBody(respBody)
	bridge := newProtocolOutput(provider, path, actualModel, false, run.functionNames)
	if bridge != nil {
		respBody, resp.StatusCode = bridge.translate(respBody, resp.StatusCode)
		resp.Header.Set("Content-Type", "application/json")
		c.Header("Content-Type", "application/json")
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, model = bridge.in, bridge.out, bridge.read, bridge.write, bridge.model
		if bridge.failed && run.current >= 0 && run.steps[run.current].Reason == "success" {
			run.steps[run.current].Reason = "upstream_error"
		}
	} else if resp.StatusCode == 200 && len(respBody) > 0 {
		if m, in, out, cacheRead, cacheWrite := extractResponseUsage(respBody, provider.IsOpenAIFormat); m != "" || in+out+cacheRead+cacheWrite > 0 {
			if m != "" {
				model = m
			}
			inputTokens, outputTokens = in, out
			cacheReadTokens, cacheWriteTokens = cacheRead, cacheWrite
			logger.Info("✅ JSON解析成功 - Model: %s, InputTokens: %d, OutputTokens: %d, CacheRead: %d, CacheWrite: %d",
				model, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens)
		}
	}

	// 如果模型仍然为空，使用默认值
	if model == "" {
		model = "unknown"
	}

	// 记录统计信息
	duration := time.Since(startTime).Milliseconds()
	reservation.SetOutcome(run.outcome(requestID, resp.StatusCode, model, duration, 0, stats.Tokens{Input: inputTokens, Output: outputTokens, CacheRead: cacheReadTokens, CacheWrite: cacheWriteTokens}))
	reservation.RecordUsage(provider.ID, provider.Name, model, userModel, "non-stream", "claude",
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, duration, 0, clientIP)

	// Save to history
	record := history.RequestRecord{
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
		RequestSize:      requestSize,
		ResponseSize:     int64(len(respBody)),
		InputTokens:      inputTokens,
		OutputTokens:     outputTokens,
		CacheReadTokens:  cacheReadTokens,
		CacheWriteTokens: cacheWriteTokens,
		TotalTokens:      inputTokens + outputTokens + cacheReadTokens + cacheWriteTokens,
		RetryCount:       retryCount,
	}

	// 如果请求格式与提供商格式不匹配，需要转换响应格式
	needsConversion := provider.IsOpenAIFormat != isIncomingOpenAIFormat
	if bridge == nil && needsConversion && resp.StatusCode == 200 && len(respBody) > 0 {
		if !provider.IsOpenAIFormat && isIncomingOpenAIFormat {
			// 提供商是 Anthropic 格式，请求是 OpenAI 格式，响应是 Anthropic，需要转为 OpenAI
			var claudeResp map[string]interface{}
			if decodeJSON(respBody, &claudeResp) == nil {
				openaiResp := convertClaudeToOpenAIResponse(claudeResp)
				if converted, err := json.Marshal(openaiResp); err == nil {
					respBody = converted
					logger.Info("✅ 非流式响应已从 Claude 转换为 OpenAI 格式")
				}
			}
		} else if provider.IsOpenAIFormat && !isIncomingOpenAIFormat {
			// 提供商是 OpenAI 格式，请求是 Anthropic 格式，响应是 OpenAI，需要转为 Anthropic
			var openaiResp map[string]interface{}
			if decodeJSON(respBody, &openaiResp) == nil {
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
	record.Route = run.complete(resp.StatusCode, c.Writer.Size() > 0, record.TotalTokens)
	history.AddRecord(record)
}
