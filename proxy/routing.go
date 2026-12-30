package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"strconv"
	"strings"
	"switchai/config"
	"switchai/history"
	"switchai/quota"
	"time"

	"github.com/gin-gonic/gin"
	jsoniter "github.com/json-iterator/go"
)

// Keep the caller's JSON immutable. Each target gets its own top-level fields.
type gatewayInput struct {
	functionNames        functionNames
	codex, skippedSearch bool
	payload              map[string]any
	images               int
	stream               bool
}

func decodeJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing data in JSON")
	}
	return nil
}

func imageBlocks(content any) int {
	n := 0
	for _, item := range asSlice(content) {
		part := asMap(item)
		switch asString(part["type"]) {
		case "image", "image_url", "input_image":
			n++
		case "function_call_output", "custom_tool_call_output":
			n += imageBlocks(part["output"])
		case "tool_result", "message", "":
			n += imageBlocks(part["content"])
		}
	}
	return n
}

// Decode from the original bytes. json.Decoder would grow another full copy
// of the request before parsing it. Keep standard validation and exact numbers.
var inputJSON = jsoniter.Config{UseNumber: true}.Froze()

func parseInput(b []byte) (*gatewayInput, error) {
	in := &gatewayInput{}
	if !json.Valid(b) || inputJSON.Unmarshal(b, &in.payload) != nil || in.payload == nil {
		return nil, errors.New("expected a JSON object")
	}
	in.stream, _ = in.payload["stream"].(bool)
	in.images = imageBlocks(in.payload["messages"]) + imageBlocks(in.payload["input"])
	return in, nil
}

var errImageConversion = errors.New("image cannot be represented by target protocol; use a base64 image with media type or a URL")
var errEndpoint = errors.New("endpoint not supported by this provider")

func endpointSupported(path string, p *config.Provider) bool { return p.SupportsEndpoint(path) }

func (in *gatewayInput) restrictions(p *config.Provider, path, model string) string {
	if in == nil || path == "/v1/messages/count_tokens" {
		return ""
	}
	caps := p.Capabilities.ForModel(model)
	switch {
	case caps.TextOnly && in.images > 0:
		return "text_only"
	case caps.NoStream && in.stream:
		return "no_stream"
	case caps.NoTools && (len(asSlice(in.payload["tools"])) > 0 || containsToolHistory(in.payload["messages"]) || containsToolHistory(in.payload["input"])):
		return "no_tools"
	}
	return in.modalityRestriction(caps)
}

func containsToolHistory(raw any) bool {
	for _, v := range asSlice(raw) {
		item := asMap(v)
		if item["role"] == "tool" || item["tool_calls"] != nil {
			return true
		}
		switch asString(item["type"]) {
		case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "additional_tools":
			return true
		}
		for _, part := range asSlice(item["content"]) {
			switch asMap(part)["type"] {
			case "tool_use", "tool_result":
				return true
			}
		}
	}
	return false
}

func prepareBody(in *gatewayInput, path string, p *config.Provider, model string, openAI bool) ([]byte, error) {
	if !endpointSupported(path, p) {
		return nil, errEndpoint
	}
	in.skippedSearch = false
	in.functionNames = nil
	body := maps.Clone(in.payload)
	body["model"] = model
	proto := p.Protocol(path)
	if path == "/v1/messages" && p.UpstreamProtocol != "" && proto != config.Messages {
		if err := mergeSystemTurns(body); err != nil {
			return nil, err
		}
	}
	var err error
	switch {
	case path == "/v1/messages/count_tokens":
	case path == "/v1/responses" && proto != config.Responses:
		body, err = fromResponses(body, proto, in)
	case path == "/v1/messages" && proto == config.Responses:
		body, err = toResponses(body)
	case proto == config.Gemini:
		body, err = toGemini(body, p.ID)
	case openAI && proto == config.Messages:
		body = convertOpenAIToClaudeRequest(body)
	case !openAI && proto == config.Chat:
		if p.UpstreamProtocol != "" {
			if err := validateClaudeTools(body); err != nil {
				return nil, err
			}
		}
		body = convertClaudeToOpenAI(body)
	}
	if err != nil {
		return nil, err
	}
	if in.images != 0 {
		count := imageBlocks(body["messages"]) + imageBlocks(body["input"])
		if proto == config.Gemini {
			count = geminiImageCount(body)
		}
		if count != in.images {
			return nil, errImageConversion
		}
	}
	if path != "/v1/messages/count_tokens" && (proto == config.Chat || proto == config.Messages) {
		if oc := asMap(body["output_config"]); oc != nil {
			body["output_config"] = maps.Clone(oc)
		}
		applyToolReasoningCompat(body, model, proto == config.Chat)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	thinking := asString(asMap(body["thinking"])["type"])
	if path != "/v1/messages/count_tokens" && proto == config.Messages && strings.HasPrefix(strings.ToLower(model), "deepseek-") &&
		(thinking == "enabled" || thinking == "adaptive") && bytes.Contains(raw, []byte(`"tool_use"`)) {
		if patched, ok := quoteForeignToolHistory(raw); ok {
			raw = patched
		}
	}
	return raw, nil
}

func buildUpstreamRequest(c *gin.Context, original []byte, p *config.Provider, model string, openAI bool, id string) (*http.Request, []byte, string, error) {
	in, _ := c.Value("gateway.input").(*gatewayInput)
	if in == nil {
		var err error
		in, err = parseInput(original)
		if err != nil {
			return nil, nil, "", err
		}
	}
	path := c.Request.URL.Path
	raw, err := prepareBody(in, path, p, model, openAI)
	if err != nil {
		return nil, nil, "", err
	}
	proto := p.Protocol(path)
	target := p.Endpoint(path, model, in.stream)
	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, target, bytes.NewReader(raw))
	if err != nil {
		return nil, nil, "", err
	}
	native := proto == config.Messages && (path == "/v1/messages" || path == "/v1/messages/count_tokens") ||
		proto == config.Chat && path == "/v1/chat/completions" ||
		proto == config.Responses && path == "/v1/responses"
	if p.UpstreamProtocol == "" || native {
		req.URL.RawQuery = c.Request.URL.RawQuery
	}
	req.Header = c.Request.Header.Clone()
	for _, k := range []string{"Authorization", "X-Api-Key", "Cookie", "X-Goog-Api-Key", "Content-Length", "Accept-Encoding", "Proxy-Authorization", "Connection", "Transfer-Encoding"} {
		req.Header.Del(k)
	}
	if proto != config.Messages {
		req.Header.Del("Anthropic-Version")
		req.Header.Del("Anthropic-Beta")
	} else if req.Header.Get("Anthropic-Version") == "" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	switch {
	case proto == config.Gemini:
		req.Header.Set("X-Goog-Api-Key", p.APIKey)
	case p.UpstreamProtocol == config.Messages:
		req.Header.Set("X-Api-Key", p.APIKey)
	default:
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", id)
	return req, raw, historyBody(raw), nil
}

func historyBody(b []byte) string {
	if len(b) > history.MaxStoredBody {
		return history.OmittedBody
	}
	return string(b)
}

var stripQuotes = strings.NewReplacer("'", "", "\"", "", "`", "")

// Only explicit modality errors may cause a 400/422 fallback. Never inspect
// generated text, user prompts or unstructured successful responses.
func classifyError(data []byte) (failed, unsupportedImage bool) {
	var envelope struct {
		Error    json.RawMessage `json:"error"`
		Response struct {
			Error json.RawMessage `json:"error"`
		} `json:"response"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
		Type    string `json:"type"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return false, false
	}
	if envelope.Type == "response.failed" {
		envelope.Error = envelope.Response.Error
	}
	failed = envelope.Type == "response.failed" || len(envelope.Error) > 0 && string(envelope.Error) != "null" || envelope.Type == "error"
	var e struct {
		Code          any
		Type, Message string
	}
	if failed && json.Unmarshal(envelope.Error, &e) != nil {
		_ = json.Unmarshal(envelope.Error, &e.Message)
	}
	for _, code := range []string{asString(e.Code), e.Type, envelope.Code} {
		switch strings.ToLower(code) {
		case "unsupported_image_input", "image_input_not_supported", "vision_not_supported", "model_does_not_support_images":
			return true, true
		}
	}
	if !failed && envelope.Message == "" && envelope.Detail == "" {
		return false, false
	}
	msg := strings.ToLower(strings.Join([]string{e.Message, envelope.Message, envelope.Detail}, " "))
	for _, bad := range []string{"too large", "too many", "invalid image", "invalid base64", "image format", "file format", "media type", "mime type", "image size", "图片格式", "图片大小", "图片过大", "图片数量"} {
		if strings.Contains(msg, bad) {
			return failed, false
		}
	}
	msg = stripQuotes.Replace(msg)
	for _, needle := range []string{
		"unsupported content type: image_url", "unsupported content type: input_image", "unsupported image input",
		"model only supports text input", "model only accepts text", "does not support image", "doesnt support image", "does not support vision", "does not support multimodal",
		"image input is not supported", "image inputs are not supported", "images are not supported",
		"image_url is only supported by", "image_url is not supported", "does not support visual", "does not support input_image",
		"not a vision model", "does not support the image", "image input not supported", "model does not accept image",
		"不支持输入图片", "不支持图片", "不支持图像", "不支持视觉", "不支持多模态", "仅支持纯文本",
	} {
		if strings.Contains(msg, needle) {
			return failed, true
		}
	}
	return failed, false
}

func quotaBlocked(p *config.Provider) (bool, quota.BlockInfo) {
	if p.DeepSeek.Currency != "" {
		return quota.BalanceBlocked(p)
	}
	threshold := p.QuotaBlockThreshold
	if threshold <= 0 {
		threshold = 99
	}
	return quota.IsBlocked(p.ID, float64(threshold))
}

func retryDelay(ctx context.Context, attempt int) error {
	select {
	case <-time.After(time.Second * time.Duration(attempt)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var upstreamClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Minute
	return &http.Client{Transport: tr}
}()

func byteLimit(key string) int64 {
	if n, err := strconv.ParseInt(os.Getenv(key), 10, 64); err == nil && n > 0 && n <= 4096 {
		return n << 20
	}
	return 64 << 20
}

type responseBuffer struct {
	*bytes.Reader
	data []byte
}

func (*responseBuffer) Close() error { return nil }

type streamBody struct {
	io.Reader
	io.Closer
}

// Peek only until the first event. Replay the exact bytes if we keep this stream.
func firstStreamError(a *proxyAttempt) (bool, bool, error) {
	resp := a.resp
	r := bufio.NewReaderSize(resp.Body, 64<<10)
	var prefix bytes.Buffer
	defer func() { resp.Body = &streamBody{io.MultiReader(&prefix, r), resp.Body} }()
	for prefix.Len() < 64<<10 {
		line, err := r.ReadSlice('\n')
		prefix.Write(line)
		if errors.Is(err, bufio.ErrBufferFull) {
			return false, false, nil
		}
		if err != nil && err != io.EOF {
			return false, false, err
		}
		if data, ok := sseDataPayload(string(line)); ok {
			if data == "" {
				continue
			}
			// These headers carry no user-visible output. Keep the prefix
			// buffered until an actual content event or an explicit rejection.
			var meta struct {
				Type    string `json:"type"`
				Message struct {
					Content []json.RawMessage `json:"content"`
				} `json:"message"`
				Response struct {
					Output []json.RawMessage `json:"output"`
				} `json:"response"`
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal([]byte(data), &meta) == nil && len(meta.Error) == 0 {
				switch meta.Type {
				case "ping":
					continue
				case "response.created", "response.in_progress":
					if a.provider.UpstreamProtocol != "" && len(meta.Response.Output) == 0 {
						continue
					}
				case "message_start":
					// Responses conversion can still switch on an early image
					// rejection. Native legacy streams commit message_start immediately.
					converted := a.run != nil && a.run.path == "/v1/responses" && a.provider.Protocol(a.run.path) == config.Messages
					if (a.provider.UpstreamProtocol != "" || converted) && len(meta.Message.Content) == 0 {
						a.noteUsage([]byte(data))
						continue
					}
				}
			}
			failed, unsupported := classifyError([]byte(data))
			if failed {
				a.noteUsage([]byte(data))
			}
			return failed, unsupported, nil
		}
		if err != nil {
			return false, false, err
		}
	}
	return false, false, nil
}

func inspectAttempt(a *proxyAttempt, hasImages bool) {
	if a.err != nil || a.resp == nil {
		return
	}
	resp := a.resp
	var failed, unsupported bool
	if body, ok := resp.Body.(*responseBuffer); ok {
		failed, unsupported = classifyError(body.data)
		if failed && resp.StatusCode == 200 {
			a.noteUsage(body.data)
			resp.StatusCode = http.StatusBadGateway
			a.embeddedError = true
		}
	} else if resp.StatusCode == 200 {
		if hasImages {
			failed, unsupported, a.err = firstStreamError(a)
			a.embeddedError = failed
		} else {
			// Wait for data before committing headers. A stalled first read may still fail over.
			r := bufio.NewReader(resp.Body)
			_, a.err = r.Peek(1)
			resp.Body = &streamBody{r, resp.Body}
		}
		if a.err != nil {
			resp.Body.Close()
			a.resp = nil
			return
		}
	}
	a.imageRejected = hasImages && unsupported && (a.embeddedError || resp.StatusCode == 400 || resp.StatusCode == 422)
}
