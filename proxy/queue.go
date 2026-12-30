package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"switchai/config"
	"switchai/history"
	"switchai/logger"
	"switchai/quota"
	"switchai/stats"
)

// One run belongs to one admitted downstream request. A retry spends a send
// on the same target, a switch starts a different one, and a skip spends none.
type routeRun struct {
	functionNames                functionNames
	ctx                          context.Context
	path                         string
	previous                     *proxyAttempt
	policy                       config.RoutingPolicy
	start                        time.Time
	images                       int
	steps                        []history.RouteStep
	attempts                     []stats.Attempt
	target, sent, retries, limit int
	current                      int
	sendStart                    time.Time
	probe                        *healthTicket
	blocked                      *quota.BlockInfo
}

func newRun(ctx context.Context, m *config.ModelMapping, start time.Time, images int) (*routeRun, context.CancelFunc) {
	r := &routeRun{ctx: ctx, start: start, images: images, current: -1}
	if m.Routing != nil {
		r.policy = *m.Routing
	}
	if r.policy.MaxAttempts == 0 {
		r.policy.MaxAttempts = 3
	}
	r.limit = r.policy.TotalAttempts
	if r.limit == 0 {
		r.limit = min(24, (1+len(m.Fallbacks()))*r.policy.MaxAttempts)
	}
	cancel := func() {}
	if r.policy.TotalSeconds > 0 {
		r.ctx, cancel = context.WithTimeout(ctx, seconds(r.policy.TotalSeconds))
	}
	return r, cancel
}

func protocol(p *config.Provider, path string) string {
	if p == nil {
		return ""
	}
	if path == "/v1/messages/count_tokens" {
		return "Count Tokens"
	}
	switch p.Protocol(path) {
	case config.Responses:
		return "Responses"
	case config.Chat:
		return "Chat"
	case config.Gemini:
		return "Gemini"
	}
	return "Messages"
}

func (r *routeRun) step(p *config.Provider, model string, n int, reason string) {
	s := history.RouteStep{
		Target: r.target, Attempt: n, Model: model, Protocol: protocol(p, r.path),
		Reason: reason, OffsetMS: time.Since(r.start).Milliseconds(),
	}
	if p != nil {
		s.Provider = p.Name
	}
	if n > 0 {
		// Keep an upstream error available until we actually send to another
		// target. Skipping an incompatible candidate must not lose the error.
		if prev := r.previous; prev != nil {
			if prev.resp != nil {
				prev.resp.Body.Close()
			}
			providerRateLimitBreaker.markSwitch(prev.provider.ID, prev.providerModel, r.steps[r.current].Reason)
			r.previous = nil
		}
		s.Images = r.images
		r.current = len(r.steps)
		r.sendStart = time.Now()
		r.attempts = append(r.attempts, stats.Attempt{ProviderID: p.ID, Provider: p.Name, Model: model, AtMS: r.sendStart.UnixMilli()})
		r.sent++
		if n > 1 {
			r.retries++
		}
	}
	r.steps = append(r.steps, s)
}

func (a *proxyAttempt) note(reason string) {
	if a == nil || a.run == nil || a.run.current < 0 {
		return
	}
	step := &a.run.steps[a.run.current]
	step.Reason = reason
	step.DurationMS = time.Since(a.run.sendStart).Milliseconds()
}

// An upstream can report usage even for an error. Record it for diagnosis
// without adding those tokens to the final response or the customer's quota.
func (a *proxyAttempt) noteUsage(body []byte) {
	if a == nil || a.run == nil || a.run.current < 0 || !bytes.Contains(body, []byte(`"usage`)) {
		return
	}
	var raw object
	if decodeJSON(body, &raw) != nil {
		return
	}
	model, snapshot := protocolUsage(raw, a.provider.Protocol(a.run.path))
	last := &a.run.attempts[len(a.run.attempts)-1]
	if model != "" {
		last.Model = model
	}
	tokens := &last.Tokens
	snapshot.apply(&tokens.Input, &tokens.Output, &tokens.CacheRead, &tokens.CacheWrite)
	a.run.steps[a.run.current].TotalTokens = tokens.Input + tokens.Output + tokens.CacheRead + tokens.CacheWrite
}

// Derive analytics from finalized P0 steps without changing routing or
// charging a reservation for an extra upstream call.
func (r *routeRun) outcome(id string, status int, model string, duration, first int64, tokens stats.Tokens) stats.Outcome {
	n := 0
	for _, step := range r.steps {
		if step.Attempt == 0 {
			continue
		}
		r.attempts[n].Success = step.Reason == "success"
		n++
	}
	if n > 0 {
		last := &r.attempts[n-1]
		if model != "" && (status < 400 || tokens != (stats.Tokens{})) {
			last.Model = model
		}
		if tokens != (stats.Tokens{}) {
			last.Tokens = tokens
		}
	}
	return stats.Outcome{RequestID: id, Status: status, DurationMS: duration, FirstMS: first,
		Counting: r.path == "/v1/messages/count_tokens", Attempts: r.attempts}
}

func errorReason(err error) string {
	switch {
	case errors.Is(err, errImageConversion):
		return "image_conversion"
	case errors.Is(err, errEndpoint):
		return "protocol"
	case isTimeout(err):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "network"
}

func resultReason(a proxyAttempt) string {
	if a.err != nil {
		return errorReason(a.err)
	}
	if a.imageRejected {
		return "image_unsupported"
	}
	if a.embeddedError {
		return "upstream_error"
	}
	if a.resp.StatusCode/100 == 2 {
		return "success"
	}
	return fmt.Sprintf("http_%d", a.resp.StatusCode)
}

// The stream's final outcome is only known after the scanner exits. Never
// re-enter the queue from here, even on a late upstream error or timeout.
func (r *routeRun) complete(status int, started bool, tokens int) []history.RouteStep {
	if r.current < 0 {
		return r.steps
	}
	step := &r.steps[r.current]
	if tokens > 0 {
		step.TotalTokens = tokens
	}
	step.OutputStarted = started
	if r.probe != nil {
		step.DurationMS = time.Since(r.sendStart).Milliseconds()
		switch {
		case status == 499:
			step.Reason = "canceled"
		case status == 504 || errors.Is(r.ctx.Err(), context.DeadlineExceeded):
			step.Reason = "timeout"
		case status >= 400:
			step.Reason = "stream_error"
		}
		r.probe.finish(step.Reason)
		r.probe = nil
	}
	return r.steps
}

// A standby can have a different wire format from its predecessor. Never
// use the predecessor's patched or serialized request to construct a new hop.
func (r *routeRun) execute(c *gin.Context, raw []byte, primary *config.Provider, m *config.ModelMapping, openAI bool, id string) proxyAttempt {
	path := c.Request.URL.Path
	r.path = path
	in, _ := c.Value("gateway.input").(*gatewayInput)
	direct := m.FallbackEnabled && m.FallbackOnImage && r.images > 0 && path != "/v1/messages/count_tokens"
	targets := append([]config.FallbackTarget{{ProviderID: primary.ID, Model: m.ProviderModel}}, m.Fallbacks()...)
	seen := map[[2]string]bool{}
	var last proxyAttempt
	limited := make(map[string]bool)
	for i, target := range targets {
		r.target = i
		if r.ctx.Err() != nil {
			if len(r.steps) == 0 {
				r.step(primary, target.Model, 0, errorReason(r.ctx.Err()))
			}
			break
		}
		p := primary
		if i > 0 {
			p = config.GetConfig().GetProviderByID(target.ProviderID)
		}
		skip := func(why string) { r.step(p, target.Model, 0, why) }
		key := [2]string{target.ProviderID, target.Model}
		switch {
		case r.sent >= r.limit:
			skip("attempt_budget")
			return last
		case i == 0 && direct:
			skip("image_route")
			continue
		case target.Disabled:
			skip("disabled")
			continue
		case seen[key]:
			skip("duplicate")
			continue
		case p == nil || !p.IsActive || target.Model == "":
			skip("unavailable")
			continue
		case target.TextOnly && r.images > 0:
			skip("text_only")
			continue
		case !endpointSupported(path, p):
			skip("protocol")
			if r.sent == 0 {
				last.err = errEndpoint
			}
			continue
		}
		if why := in.restrictions(p, path, target.Model); why != "" {
			skip(why)
			if r.sent == 0 {
				last.err = unsupported(why)
			}
			continue
		}
		seen[key] = true
		if blocked, info := quotaBlocked(p); blocked {
			skip("quota")
			if i == 0 || (r.sent == 0 && r.blocked == nil && info.Window == "balance") {
				r.blocked = &info
			}
			continue
		}
		// When an account was just rate-limited, prefer an independent backup.
		// Keep the legacy same-provider retry when it is the only option.
		if limited[p.ID] && hasAlternative(targets[i+1:], limited, path, r.images, in) {
			skip("rate_limited")
			continue
		}
		bypass := i == 0 && providerRateLimitBreaker.isOpen(primary.ID) && !hasAlternative(targets[1:], nil, path, r.images, in)
		ticket := providerRateLimitBreaker.acquire(p.ID, bypass)
		if ticket == nil {
			skip("cooldown")
			continue
		}
		before := r.sent
		if before > 0 {
			r.previous = &last
		}
		next := doProxyAttempt(c, raw, p, target.Model, openAI, id, r)
		if before == r.sent {
			ticket.finish("skipped")
			skip(errorReason(next.err))
			if r.sent == 0 {
				last = next
			} else if errors.Is(next.err, errImageConversion) {
				// Never hide an unrepresentable file reference behind a previous
				// upstream error. More candidates may still accept the original input.
				if last.resp != nil {
					last.resp.Body.Close()
					last.resp = nil
				}
				last.err = next.err
			}
			continue
		}
		if before > 0 {
			logger.Info("fallback request_id=%s reason=%s images=%d target=%s model=%s", id, resultReason(last), r.images, p.ID, target.Model)
		}
		last = next
		// A completed HTTP response can race a downstream cancellation.
		// Let the cancellation path below close it before recording success.
		if err := r.ctx.Err(); err != nil {
			ticket.finish(errorReason(err))
			break
		}
		reason := resultReason(next)
		next.note(reason)
		if reason == "http_429" {
			limited[p.ID] = true
		}
		if reason == "success" {
			if _, buffered := next.resp.Body.(*responseBuffer); !buffered {
				r.probe = ticket
			} else {
				ticket.finish(reason)
			}
			return last
		}
		ticket.finish(reason)
		if next.err == nil && !next.imageRejected && (next.embeddedError || !isFallbackStatus(next.resp.StatusCode)) {
			break
		}
	}
	if r.ctx.Err() != nil {
		if last.resp != nil {
			last.resp.Body.Close()
			last.resp = nil
		}
		last.err = r.ctx.Err()
		if r.current >= 0 {
			last.note(errorReason(last.err))
		}
	}
	return last
}

func hasAlternative(targets []config.FallbackTarget, limited map[string]bool, path string, images int, in *gatewayInput) bool {
	for _, t := range targets {
		if t.Disabled || limited[t.ProviderID] || t.Model == "" || t.TextOnly && images > 0 {
			continue
		}
		p := config.GetConfig().GetProviderByID(t.ProviderID)
		if p == nil || !p.IsActive || !endpointSupported(path, p) || in.restrictions(p, path, t.Model) != "" || providerRateLimitBreaker.isOpen(p.ID) {
			continue
		}
		if blocked, _ := quotaBlocked(p); !blocked {
			return true
		}
	}
	return false
}

func (r *routeRun) fail(c *gin.Context, a proxyAttempt, id, keyID, alias string) {
	status := http.StatusBadGateway
	payload := gin.H{"error": "Failed to proxy request after retries"}
	switch {
	case c.Request.Context().Err() != nil:
		status = 499
		payload["error"] = "client canceled"
	case isTimeout(a.err):
		status = 504
		payload["error"] = "upstream timeout"
	case r.sent == 0 && r.blocked != nil:
		status = 403
		info := r.blocked
		if info.Window == "balance" {
			payload = gin.H{"error": "上游账户余额不足或低于配置的最低余额，暂无可用备用目标", "window": "balance"}
			break
		}
		if info.Window == "bridge" {
			payload = gin.H{"error": fmt.Sprintf("上游密钥额度已使用 %.2f%%，达到拦截阈值", info.UsedPercent), "window": info.Window, "used_percent": info.UsedPercent}
			break
		}
		window := "区间"
		if info.Window == "weekly" {
			window = "本周"
		}
		payload = gin.H{"error": fmt.Sprintf("上游账户额度不足(%s窗口已用 %.1f%%)，将于 %s 后重置", window, info.UsedPercent, info.ResetInHuman), "window": info.Window, "used_percent": info.UsedPercent, "reset_in_sec": info.ResetInSec}
	case errors.Is(a.err, errImageConversion) || errors.Is(a.err, errEndpoint):
		status = 400
		payload["error"] = a.err.Error()
	case r.sent == 0:
		status = 503
		payload["error"] = "no available routing target"
	}
	if status != 499 {
		c.JSON(status, payload)
	}
	rec := history.RequestRecord{
		ID: id, Timestamp: r.start, Method: c.Request.Method, Path: c.Request.URL.Path,
		ClientIP: c.ClientIP(), KeyID: keyID, UserModel: alias, StatusCode: status,
		RequestHeaders: c.Request.Header, Duration: time.Since(r.start).Milliseconds(),
		RetryCount: r.retries, Route: r.steps, ResponseBody: payload["error"].(string),
	}
	if a.provider != nil && r.sent > 0 {
		rec.Provider = a.provider.Name
		rec.Model = a.providerModel
		rec.RequestBody = a.modifiedRequestBody
		rec.RequestSize = a.requestSize
	}
	stats.RecordFailedOutcome(r.outcome(id, status, "", rec.Duration, 0, stats.Tokens{}))
	history.AddRecord(rec)
}
