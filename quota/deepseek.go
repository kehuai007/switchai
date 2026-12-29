package quota

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"switchai/config"
)

const (
	DeepSeekPath    = "/user/balance"
	balanceInterval = time.Minute
	balanceTTL      = 2 * balanceInterval
)

var (
	moneyText = regexp.MustCompile(`^-?[0-9]{1,14}(\.[0-9]{1,20})?$`)
	// Protected by stateMu. Clearing a provider invalidates an outstanding refresh.
	balancePolling = map[string]*balanceFlight{}
)

type balanceFlight struct {
	done chan struct{}
	err  error
}

func parseDeepSeek(id string, data []byte, now time.Time) (*Snapshot, error) {
	var resp struct {
		Available *bool                `json:"is_available"`
		Infos     []config.BalanceInfo `json:"balance_infos"`
	}
	invalid := errors.New("DeepSeek 余额数据缺失或无效")
	if json.Unmarshal(data, &resp) != nil || resp.Available == nil || len(resp.Infos) == 0 {
		return nil, invalid
	}
	seen := map[string]bool{}
	for _, v := range resp.Infos {
		if (v.Currency != "CNY" && v.Currency != "USD") || seen[v.Currency] || !moneyText.MatchString(v.Total) ||
			(v.Granted != "" && !moneyText.MatchString(v.Granted)) || (v.ToppedUp != "" && !moneyText.MatchString(v.ToppedUp)) {
			return nil, invalid
		}
		seen[v.Currency] = true
	}
	// No percentage or reset window exists for this API. Keep Enabled false so a
	// balance never appears as a zero-percent sample in the quota charts.
	return &Snapshot{ProviderID: id, Interval: IntervalWindow{Source: "deepseek", LastSuccessAt: now,
		Balance: &config.AccountBalance{Available: *resp.Available, Infos: resp.Infos}}}, nil
}

// Compare the reported decimal with a nonnegative, whole-cent threshold.
// Keep the original precision for display. Never round 4.999 up to 5.00.
func belowThreshold(amount string, cents int64) bool {
	if strings.HasPrefix(amount, "-") {
		return cents > 0 || strings.Trim(amount, "-0.") != ""
	}
	whole, fraction, _ := strings.Cut(amount, ".")
	n, err := strconv.ParseInt(whole+(fraction + "00")[:2], 10, 64)
	return err == nil && n < cents
}

// BalanceBlocked only reads the last sample. No upstream IO on the request path.
func BalanceBlocked(p *config.Provider) (bool, BlockInfo) {
	d := p.DeepSeek
	if !d.BlockEnabled || d.Currency == "" {
		return false, BlockInfo{}
	}
	snap := getSnapshot(p.ID)
	if snap == nil {
		return false, BlockInfo{}
	}
	w := snap.Interval
	if w.Balance == nil || w.LastError != "" || w.LastSuccessAt.IsZero() || time.Since(w.LastSuccessAt) >= balanceTTL {
		return false, BlockInfo{}
	}
	for _, v := range w.Balance.Infos {
		if v.Currency == d.Currency && (!w.Balance.Available || belowThreshold(v.Total, d.ThresholdCents)) {
			return true, BlockInfo{Window: "balance"}
		}
	}
	return false, BlockInfo{}
}

// RefreshBalance is the manual refresh action. Overlapping calls share one request.
func RefreshBalance(id string) error { return refreshBalance(id, true) }

func refreshBalance(id string, manual bool) error {
	p := config.GetConfig().GetProviderByID(id)
	if p == nil || !p.IsActive || p.DeepSeek.Currency == "" || strings.TrimSpace(p.APIKey) == "" {
		return errors.New("请先启用 DeepSeek 余额查询、激活供应商并填写 API Key")
	}
	stateMu.Lock()
	if f := balancePolling[id]; f != nil {
		stateMu.Unlock()
		if !manual {
			return nil
		}
		<-f.done
		return f.err
	}
	if prev := snapshots[id]; !manual && prev != nil && prev.Interval.Source == "deepseek" {
		last := prev.Interval.LastSuccessAt
		if prev.Interval.LastErrorAt.After(last) {
			last = prev.Interval.LastErrorAt
		}
		// The scheduler ticks every 10 s. Allow half a tick of jitter.
		if time.Since(last) < balanceInterval-pollInterval/2 {
			stateMu.Unlock()
			return nil
		}
	}
	f := &balanceFlight{done: make(chan struct{})}
	balancePolling[id] = f
	stateMu.Unlock()

	data, err := getQuotaData(p.APIKey, p.BaseURL, DeepSeekPath)
	var snap *Snapshot
	if err == nil {
		snap, err = parseDeepSeek(id, data, time.Now())
	}
	current := config.GetConfig().GetProviderByID(id)
	stateMu.Lock()
	defer stateMu.Unlock()
	defer close(f.done)
	if balancePolling[id] != f {
		f.err = errors.New("供应商配置已变更，请重新查询")
		return f.err
	}
	delete(balancePolling, id)
	if current == nil || !current.IsActive || current.APIKey != p.APIKey || current.BaseURL != p.BaseURL || current.DeepSeek.Currency == "" {
		f.err = errors.New("供应商配置已变更，请重新查询")
		return f.err
	}
	if err != nil {
		snap = &Snapshot{ProviderID: id, Interval: IntervalWindow{Source: "deepseek", LastError: err.Error(), LastErrorAt: time.Now()}}
	}
	// Report the backend schedule to both the initial HTTP view and live subscribers.
	snap.Interval.RefreshSeconds = int(balanceInterval / time.Second)
	snapshots[id] = snap
	f.err = err
	return err
}
