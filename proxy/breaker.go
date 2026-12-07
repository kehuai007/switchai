package proxy

import (
	"sync"
	"time"
)

// 429 熔断参数。做成变量便于测试缩短冷却时间。
var (
	// rateLimitBreakerThreshold 同一供应商连续 429 达到该次数后进入熔断。
	rateLimitBreakerThreshold = 3
	// rateLimitBreakerCooldown 熔断冷却时长；到期后自动回主并重新累计。
	rateLimitBreakerCooldown = time.Minute
)

// rateLimitBreaker 按供应商记录连续 429 次数，并在达到阈值后开启冷却期。
// 冷却期内，映射配置了兜底的请求会直接使用兜底，不再请求主上游。
type rateLimitBreaker struct {
	mu     sync.Mutex
	states map[string]*breakerState
	now    func() time.Time // 测试可替换
}

type breakerState struct {
	consecutive429 int
	openUntil      time.Time
}

// providerRateLimitBreaker 是进程级单例：429 通常代表账户/套餐级别的限制，
// 同一供应商下所有映射共享熔断状态。进程重启后清零。
var providerRateLimitBreaker = newRateLimitBreaker()

func newRateLimitBreaker() *rateLimitBreaker {
	return &rateLimitBreaker{
		states: make(map[string]*breakerState),
		now:    time.Now,
	}
}

// isOpen 返回供应商是否处于 429 熔断冷却期。
// 冷却到期时清除状态：下一次请求直接打主，重新累计连续 429。
func (b *rateLimitBreaker) isOpen(providerID string) bool {
	if b == nil || providerID == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	st := b.states[providerID]
	if st == nil || st.openUntil.IsZero() {
		return false
	}
	if !b.now().Before(st.openUntil) {
		delete(b.states, providerID)
		return false
	}
	return true
}

// recordPrimary429 记录一次主供应商返回 429。
// 连续达到阈值时开启熔断并返回 true（用于打日志）。
func (b *rateLimitBreaker) recordPrimary429(providerID string) bool {
	if b == nil || providerID == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	st := b.states[providerID]
	if st == nil {
		st = &breakerState{}
		b.states[providerID] = st
	}
	// 已在冷却期内的防御性处理：不重复触发。
	if !st.openUntil.IsZero() {
		return false
	}

	st.consecutive429++
	if st.consecutive429 >= rateLimitBreakerThreshold {
		st.consecutive429 = 0
		st.openUntil = b.now().Add(rateLimitBreakerCooldown)
		return true
	}
	return false
}

// recordNon429 记录一次非 429 的主供应商结果（成功或其它错误），
// 打断“连续 429”计数。已开启的冷却期不受影响。
func (b *rateLimitBreaker) recordNon429(providerID string) {
	if b == nil || providerID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	st := b.states[providerID]
	if st == nil {
		return
	}
	if st.openUntil.IsZero() {
		delete(b.states, providerID)
	}
}

// reset 清空所有状态（测试用）。
func (b *rateLimitBreaker) reset() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.states = make(map[string]*breakerState)
}
