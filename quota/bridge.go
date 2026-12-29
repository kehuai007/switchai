package quota

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"time"
)

var bridgePath = regexp.MustCompile(`^/[a-zA-Z0-9._~/-]+$`)

// Allow an absolute path on the saved provider's origin. Never forward its
// credentials to a new host, userinfo in the URL, or a redirect.
func BridgeURL(base, endpoint string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		len(endpoint) > 512 || !bridgePath.MatchString(endpoint) || path.Clean(endpoint) != endpoint {
		return "", errors.New("请填写供应商同源路径，例如 /api/v1/key")
	}
	dest := url.URL{Scheme: u.Scheme, Host: u.Host, Path: endpoint}
	return dest.String(), nil
}

func pollBridge(id, key, base, endpoint string) (*Snapshot, error) {
	data, err := getQuotaData(key, base, endpoint)
	if err != nil {
		return nil, err
	}
	return parseBridge(id, data, time.Now())
}

// Both opt-in APIs use only the saved provider's origin, without redirects.
func getQuotaData(key, base, endpoint string) ([]byte, error) {
	dest, err := BridgeURL(base, endpoint)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, dest, nil)
	if err != nil {
		return nil, errors.New("无效额度接口")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	client := http.Client{Transport: upstreamHTTP.Transport, Timeout: requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("额度接口连接失败")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, errors.New("额度接口返回 " + http.StatusText(res.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, errors.New("额度响应读取失败")
	}
	return data, nil
}

func parseBridge(id string, body []byte, now time.Time) (*Snapshot, error) {
	var resp struct {
		Data struct {
			Limit     json.RawMessage `json:"limit"`
			Remaining *float64        `json:"limit_remaining"`
			Reset     string          `json:"limit_reset"`
			Expires   *time.Time      `json:"expires_at"`
			Usage     *float64        `json:"usage"`
			Daily     *float64        `json:"usage_daily"`
			Weekly    *float64        `json:"usage_weekly"`
			Monthly   *float64        `json:"usage_monthly"`
		} `json:"data"`
	}
	invalid := errors.New("额度数据缺失或无效")
	if json.Unmarshal(body, &resp) != nil {
		return nil, invalid
	}
	d := resp.Data
	if d.Expires != nil && !now.Before(*d.Expires) {
		return nil, errors.New("额度数据已过期")
	}
	s := &Snapshot{ProviderID: id}
	w := &s.Interval
	w.LastSuccessAt = now
	w.Source = "openrouter"
	if d.Expires != nil {
		w.EndTime = *d.Expires
	}
	if string(d.Limit) == "null" {
		w.Unlimited = true
		return s, nil
	}
	if json.Unmarshal(d.Limit, &w.Limit) != nil || w.Limit <= 0 {
		return nil, invalid
	}
	usage := d.Usage
	switch d.Reset {
	case "daily":
		usage = d.Daily
	case "weekly":
		usage = d.Weekly
	case "monthly":
		usage = d.Monthly
	case "":
	default:
		return nil, invalid
	}
	w.Period = d.Reset
	if d.Remaining != nil {
		w.Remaining = *d.Remaining
	} else if usage != nil && *usage >= 0 {
		w.Remaining = w.Limit - *usage
	} else {
		return nil, invalid
	}
	if w.Remaining > w.Limit {
		return nil, invalid
	}
	w.Remaining = max(0, w.Remaining)
	w.RemainingPercent = 100 * (w.Remaining / w.Limit)
	w.UsedPercent = math.Round((100-w.RemainingPercent)*100) / 100
	w.Enabled = true
	return s, nil
}

// A failed or old sample is informative only. Never treat it as exhaustion.
func stale(w IntervalWindow, now time.Time) bool {
	return w.LastError != "" || (!w.EndTime.IsZero() && !now.Before(w.EndTime)) ||
		(!w.LastSuccessAt.IsZero() && now.Sub(w.LastSuccessAt) > 4*pollInterval)
}

func ClearSnapshot(id string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	delete(snapshots, id)
	delete(balancePolling, id)
}
