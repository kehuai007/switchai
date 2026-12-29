// Package quota polls MiniMax token plans and opt-in bridge or DeepSeek balances for active providers and
// surfaces a per-provider, per-window (interval + weekly) snapshot in
// memory. Snapshots are exposed via Snapshots() and consumed by the web
// layer (provider-item-stats card) and the proxy layer (request gating).
package quota

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"switchai/config"
	"sync"
	"time"
)

// Snapshot holds the latest quota state for one provider's two windows.
type Snapshot struct {
	ProviderID string         `json:"-"`
	Interval   IntervalWindow `json:"interval"`
	Weekly     IntervalWindow `json:"weekly"`
}

// IntervalWindow describes one of the two quota windows (interval = ~5h,
// weekly = ~7d) as returned by the upstream token_plan endpoint.
type IntervalWindow struct {
	RefreshSeconds   int                    `json:"refresh_seconds,omitempty"`
	Balance          *config.AccountBalance `json:"balance,omitempty"`
	Source           string                 `json:"source,omitempty"`
	Limit            float64                `json:"limit,omitempty"`
	Remaining        float64                `json:"remaining"`
	Period           string                 `json:"period,omitempty"`
	Unlimited        bool                   `json:"unlimited,omitempty"`
	Enabled          bool                   `json:"enabled"`
	RemainingPercent float64                `json:"remaining_percent,omitempty"`
	UsedPercent      float64                `json:"used_percent"`
	StartTime        time.Time              `json:"start_time,omitempty"`
	EndTime          time.Time              `json:"end_time,omitempty"`
	ResetInSec       int                    `json:"reset_in_sec,omitempty"`
	ResetInHuman     string                 `json:"reset_in_human,omitempty"`
	TotalCount       int64                  `json:"total_count,omitempty"`
	UsageCount       int64                  `json:"usage_count,omitempty"`
	Status           int                    `json:"status,omitempty"`
	LastError        string                 `json:"last_error,omitempty"`
	LastErrorAt      time.Time              `json:"last_error_at,omitempty"`
	LastSuccessAt    time.Time              `json:"last_success_at,omitempty"`
}

// BlockInfo is returned by IsBlocked when a window is over the threshold.
type BlockInfo struct {
	Window       string  `json:"window"`
	UsedPercent  float64 `json:"used_percent"`
	ResetInSec   int     `json:"reset_in_sec"`
	ResetInHuman string  `json:"reset_in_human"`
}

const (
	pollInterval   = 10 * time.Second
	requestTimeout = 5 * time.Second
	upstreamHost   = "https://api.minimaxi.com"
	upstreamPath   = "/v1/token_plan/remains"
	generalModel   = "general"
)

// isQuotaHost returns true if baseURL's host is minimaxi.com or a subdomain.
func isQuotaHost(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Host)
	const suffix = "minimaxi.com"
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}

// Package-level state. guarded by stateMu.
var (
	stateMu         sync.RWMutex
	snapshots       = map[string]*Snapshot{} // providerID -> latest
	blockEnabled    = map[string]bool{}      // providerID -> toggle
	blockThresholds = map[string]float64{}   // providerID -> threshold mirror (authoritative value lives on config.Provider)
	upstreamHTTP    *http.Client             // initialized in Init()
)

// IsBlocked returns whether the provider's quota should block upstream
// requests. Blocking requires (a) the user toggled enforcement ON for
// this provider, and (b) at least one window's UsedPercent is >= threshold.
// If a window's EndTime has passed, that window is ignored (lazy reset).
//
// Check order is fixed: interval (5h) first, then weekly. Any window that
// trips the threshold blocks; the first one to trip wins (typically 5h).
//
// threshold is supplied by the caller (proxy.go reads it from
// config.Provider.QuotaBlockThreshold). The package-level blockThresholds
// map is only used by legacy callers/tests that don't hold a Provider.
func IsBlocked(providerID string, threshold float64) (bool, BlockInfo) {
	stateMu.RLock()
	snap := snapshots[providerID]
	enabled := blockEnabled[providerID]
	stateMu.RUnlock()

	if snap == nil || !enabled {
		return false, BlockInfo{}
	}

	now := time.Now()
	wins := []struct {
		name string
		w    IntervalWindow
	}{
		{"interval", snap.Interval}, // 5h first — see spec §3 "检查顺序"
		{"weekly", snap.Weekly},
	}
	for _, x := range wins {
		if !x.w.Enabled {
			continue
		}
		if stale(x.w, now) {
			continue
		}
		if x.w.UsedPercent >= threshold {
			if x.w.Source == "openrouter" {
				x.name = "bridge"
			}
			return true, BlockInfo{
				Window:       x.name,
				UsedPercent:  x.w.UsedPercent,
				ResetInSec:   x.w.ResetInSec,
				ResetInHuman: x.w.ResetInHuman,
			}
		}
	}
	return false, BlockInfo{}
}

// Snapshots returns a copy of all current snapshots keyed by providerID.
// Callers MUST treat the returned map and its values as read-only.
func Snapshots() map[string]*Snapshot {
	stateMu.RLock()
	defer stateMu.RUnlock()
	out := make(map[string]*Snapshot, len(snapshots))
	for k, v := range snapshots {
		// Published balances are immutable.
		c := *v
		out[k] = &c
	}
	return out
}

// GetCurrentSnapshot returns the latest IntervalWindow or WeeklyWindow for
// the provider's in-memory snapshot, or nil if unknown. The web layer uses
// this to populate the quota-history modal footer. Callers MUST treat the
// returned value as read-only.
func GetCurrentSnapshot(providerID, window string) *IntervalWindow {
	stateMu.RLock()
	defer stateMu.RUnlock()
	snap := snapshots[providerID]
	if snap == nil {
		return nil
	}
	switch window {
	case "interval":
		w := snap.Interval
		return &w
	case "weekly":
		w := snap.Weekly
		return &w
	}
	return nil
}

// SetBlockEnabled updates the in-memory enforcement flag. The web layer
// also persists this via config.SetProviderQuotaBlockEnabled.
func SetBlockEnabled(providerID string, enabled bool) {
	stateMu.Lock()
	defer stateMu.Unlock()
	blockEnabled[providerID] = enabled
}

// SetBlockThreshold updates the in-memory threshold mirror for callers that
// don't have a Provider struct in hand. The authoritative value lives on
// config.Provider.QuotaBlockThreshold and is what proxy.go passes to
// IsBlocked. This setter exists for symmetry with SetBlockEnabled and to
// let tests construct quota package state without a Provider.
func SetBlockThreshold(providerID string, threshold float64) {
	stateMu.Lock()
	defer stateMu.Unlock()
	blockThresholds[providerID] = threshold
}

// BlockEnabledFlags returns the current enforcement flags for all known
// providers. Used by web.getProviders to populate per-provider fields.
func BlockEnabledFlags() map[string]bool {
	stateMu.RLock()
	defer stateMu.RUnlock()
	out := make(map[string]bool, len(blockEnabled))
	for k, v := range blockEnabled {
		out[k] = v
	}
	return out
}

// Init starts the 10s polling loop. Returns an error if the package
// cannot start; call Shutdown to stop.
func Init(ctx context.Context) error {
	if err := InitHistory(); err != nil {
		return err
	}
	loadBlockFlagsFromConfig()
	stateMu.Lock()
	started = true
	stateMu.Unlock()
	go runLoop(ctx)
	return nil
}

// Shutdown signals the polling loop to exit and waits up to 5s for
// in-flight polls to drain. Safe to call before Init (no-op).
func Shutdown() {
	cancelOnce.Do(func() {
		stateMu.RLock()
		c := cancel
		stateMu.RUnlock()
		if c != nil {
			c()
		}
	})
	stateMu.RLock()
	wasStarted := started
	stateMu.RUnlock()
	if !wasStarted {
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

var (
	cancel     context.CancelFunc
	cancelOnce sync.Once
	done       = make(chan struct{})
	started    bool // set true when Init() launches the polling goroutine
)

// runLoop is the ticker goroutine.
func runLoop(parent context.Context) {
	ctx, c := context.WithCancel(parent)
	stateMu.Lock()
	cancel = c
	stateMu.Unlock()
	defer close(done)

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	// Initial sweep so the UI has data on first render.
	safePollOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			safePollOnce()
		}
	}
}

func safePollOnce() {
	defer func() {
		if r := recover(); r != nil {
			// log via fmt since logger may not be initialized in tests
			fmt.Printf("quota: pollOnce panic: %v\n", r)
		}
	}()
	pollOnce()
}

// pollOnce iterates all known providers and polls those eligible.
func pollOnce() {
	providers := eligibleProviders()
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, p := range providers {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			id, key := p.id, p.key
			defer wg.Done()
			defer func() { <-sem }()
			if p.balance {
				_ = refreshBalance(id, false)
				return
			}
			var snap *Snapshot
			var err error
			if p.path != "" {
				snap, err = pollBridge(id, key, p.base, p.path)
			} else {
				snap, err = pollProviderFull(id, key, upstreamHost)
			}
			// Discard in-flight responses from an earlier configuration.
			current := config.GetConfig().GetProviderByID(id)
			if current == nil || !current.IsActive || current.APIKey != key || current.QuotaPath != p.path || current.BaseURL != p.base || current.DeepSeek.Currency != "" {
				return
			}
			if err != nil {
				markError(id, err.Error())
				return
			}
			setSnapshot(id, snap)
			persistQuotaSnapshot(id, snap)
		}()
	}
	wg.Wait()
}

// persistQuotaSnapshot writes one snapshot's interval + weekly (if enabled)
// into quota_history. Errors are intentionally swallowed: persistence is
// best-effort and a quota poll should never fail the live request path.
func persistQuotaSnapshot(id string, snap *Snapshot) {
	if snap == nil {
		return
	}
	if snap.Interval.Enabled {
		_ = RecordQuotaSnapshot(id, "interval",
			snap.Interval.UsedPercent, snap.Interval.UsageCount, snap.Interval.TotalCount)
	}
	if snap.Weekly.Enabled {
		_ = RecordQuotaSnapshot(id, "weekly",
			snap.Weekly.UsedPercent, snap.Weekly.UsageCount, snap.Weekly.TotalCount)
	}
}

// markError records an error on the existing snapshot without changing
// its window data.
func markError(id, msg string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	snap := &Snapshot{ProviderID: id}
	if old := snapshots[id]; old != nil {
		*snap = *old
	}
	snapshots[id] = snap
	snap.Interval.LastError = msg
	snap.Interval.LastErrorAt = time.Now()
	snap.Weekly.LastError = msg
	snap.Weekly.LastErrorAt = time.Now()
}

// loadBlockFlagsFromConfig hydrates blockEnabled from the config DB.
// Called once at startup by Init; safe to call again after a config
// reload — entries not present in the new snapshot are not removed.
func loadBlockFlagsFromConfig() {
	flags := config.GetQuotaBlockEnabled()
	stateMu.Lock()
	defer stateMu.Unlock()
	for k, v := range flags {
		blockEnabled[k] = v
	}
}

// eligibleProvider is the minimal view of a provider needed by the poller.
type eligibleProvider struct {
	balance    bool
	base, path string
	id         string
	key        string
}

// SetSnapshotForTest injects a snapshot. Test-only — not goroutine-safe
// for concurrent reads; tests should serialize via stateMu if needed.
func SetSnapshotForTest(id string, snap *Snapshot) { setSnapshot(id, snap) }

// PurgeProvider removes a provider's quota state (snapshot + block flag)
// from the in-memory maps. Called when a provider is deleted from config
// so the maps do not grow forever. Safe to call for unknown IDs (no-op).
func PurgeProvider(id string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	delete(snapshots, id)
	delete(balancePolling, id)
	delete(blockEnabled, id)
}

// eligibleProviders returns the providers we should poll: those that are
// active, have a key and either opted in or use MiniMax. Returns nil if
// the config singleton has not been initialized.
func eligibleProviders() []eligibleProvider {
	if config.GetConfig() == nil {
		return nil
	}
	var out []eligibleProvider
	config.IterateProviders(func(p *config.Provider) {
		balance := p.DeepSeek.Currency != ""
		if !p.IsActive || p.APIKey == "" || (!balance && p.QuotaPath == "" && !isQuotaHost(p.BaseURL)) {
			return
		}
		out = append(out, eligibleProvider{id: p.ID, key: p.APIKey, base: p.BaseURL, path: p.QuotaPath, balance: balance})
	})
	return out
}
