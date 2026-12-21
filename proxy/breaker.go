package proxy

import (
	"strings"
	"sync"
	"time"
)

// Health is per configured account. Count final outcomes of each target,
// not each internal retry. One real request probes after the cooling period.
var rateLimitBreakerThreshold = 3
var rateLimitBreakerCooldown = time.Minute
var providerRateLimitBreaker = newRateLimitBreaker()

type rateLimitBreaker struct {
	mu     sync.Mutex
	states map[string]*breakerState
	now    func() time.Time
}

type breakerState struct {
	openUntil                 time.Time
	failureKind               string
	failures                  int
	probe                     bool
	generation                uint64
	lastSwitch                int64
	switchReason, switchModel string
	lastReason                string
	lastAt                    int64
	outcomes                  [50]bool
	next, samples, ok         int
}

type healthTicket struct {
	b          *rateLimitBreaker
	state      *breakerState
	generation uint64
	probe      bool
}

type ProviderHealth struct {
	State        string `json:"state"`
	Failures     int    `json:"failures"`
	Remaining    int    `json:"remaining_seconds"`
	LastReason   string `json:"last_reason"`
	LastAt       int64  `json:"last_at"`
	LastSwitch   int64  `json:"last_switch"`
	SwitchReason string `json:"switch_reason,omitempty"`
	SwitchModel  string `json:"switch_model,omitempty"`
	Samples      int    `json:"samples"`
	Successes    int    `json:"successes"`
	Probing      bool   `json:"probing"`
}

func newRateLimitBreaker() *rateLimitBreaker {
	return &rateLimitBreaker{states: map[string]*breakerState{}, now: time.Now}
}

func (b *rateLimitBreaker) isOpen(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.states[id]
	return s != nil && (s.probe || b.now().Before(s.openUntil))
}

// Preserve primary-only mappings: without a viable alternative an open
// breaker stays advisory. A half-open probe is always exclusive.
func (b *rateLimitBreaker) acquire(id string, allowOpen bool) *healthTicket {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.states[id]
	if s == nil {
		s = &breakerState{}
		b.states[id] = s
	}
	open := b.now().Before(s.openUntil)
	if s.probe || (open && !allowOpen) {
		return nil
	}
	s.probe = !open && !s.openUntil.IsZero()
	return &healthTicket{b: b, state: s, generation: s.generation, probe: s.probe}
}

func failureClass(reason string) string {
	switch reason {
	case "http_429":
		return "limit"
	case "network", "timeout", "stream_error", "http_408":
		return "unavailable"
	}
	if strings.HasPrefix(reason, "http_5") {
		return "unavailable"
	}
	return ""
}

func (t *healthTicket) finish(reason string) {
	if t == nil {
		return
	}
	b, s := t.b, t.state
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if t.generation != s.generation {
		return
	}
	if t.probe {
		s.probe = false
	}
	kind := failureClass(reason)
	// Neither count client errors, cancellations or unsupported modalities
	// against an account, nor use them as evidence of a successful recovery.
	if kind == "" && reason != "success" {
		return
	}
	if s.outcomes[s.next] {
		s.ok--
	}
	s.outcomes[s.next] = kind == ""
	if s.outcomes[s.next] {
		s.ok++
	}
	s.samples = min(len(s.outcomes), s.samples+1)
	s.next = (s.next + 1) % len(s.outcomes)
	if !s.openUntil.IsZero() && !t.probe {
		return
	}
	s.lastReason = reason
	s.lastAt = now.UnixMilli()
	if kind == "" {
		s.failureKind = ""
		s.failures = 0
		s.openUntil = time.Time{}
		return
	}
	if s.failureKind != kind {
		s.failureKind = kind
		s.failures = 0
	}
	s.failures++
	if t.probe || s.failures >= rateLimitBreakerThreshold {
		s.openUntil = now.Add(rateLimitBreakerCooldown)
		s.generation++ // late completions cannot release a later probe
	}
}

func (b *rateLimitBreaker) snapshot() map[string]ProviderHealth {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]ProviderHealth, len(b.states))
	now := b.now()
	for id, s := range b.states {
		state := "unknown"
		switch {
		case now.Before(s.openUntil):
			state = "open"
		case !s.openUntil.IsZero():
			state = "half_open"
		case s.failures > 0:
			state = "degraded"
		case s.samples > 0:
			state = "healthy"
		}
		out[id] = ProviderHealth{
			State: state, Failures: s.failures,
			Remaining:  max(0, int((s.openUntil.Sub(now)+time.Second-1)/time.Second)),
			LastReason: s.lastReason, LastAt: s.lastAt, LastSwitch: s.lastSwitch,
			SwitchReason: s.switchReason, SwitchModel: s.switchModel,
			Samples: s.samples, Successes: s.ok, Probing: s.probe,
		}
	}
	return out
}

func HealthSnapshot() map[string]ProviderHealth { return providerRateLimitBreaker.snapshot() }
func ForgetHealth(id string) {
	b := providerRateLimitBreaker
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.states, id)
}

func (b *rateLimitBreaker) markSwitch(id, model, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.states[id]; s != nil {
		s.lastSwitch = b.now().UnixMilli()
		s.switchModel, s.switchReason = model, reason
	}
}

func (b *rateLimitBreaker) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.states = make(map[string]*breakerState)
}
