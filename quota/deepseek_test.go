package quota

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"switchai/appdata"
	"switchai/config"
)

const sampleDeepSeek = `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"4.999999","granted_balance":"1.00","topped_up_balance":"3.999999"},{"currency":"USD","total_balance":"5.00","granted_balance":"0","topped_up_balance":"5.00"}]}`

func TestDeepSeekBalance(t *testing.T) {
	now := time.Now()
	p := &config.Provider{ID: "ds-boundary", DeepSeek: config.DeepSeekSettings{Currency: "CNY", ThresholdCents: 500, BlockEnabled: true}}
	defer PurgeProvider(p.ID)
	snapshot, err := parseDeepSeek(p.ID, []byte(sampleDeepSeek), now)
	if err != nil {
		t.Fatal(err)
	}
	setSnapshot(p.ID, snapshot)
	if snapshot.Interval.Enabled || snapshot.Interval.Balance.Infos[0].Granted != "1.00" {
		t.Fatal("incorrect balance format")
	}
	for _, tc := range []struct {
		currency  string
		cents     int64
		on, block bool
	}{
		{"CNY", 500, true, true}, {"CNY", 499, true, false}, {"CNY", 500, false, false}, {"USD", 500, true, false}, {"USD", 501, true, true}, {"", 500, true, false}} {
		p.DeepSeek = config.DeepSeekSettings{Currency: tc.currency, ThresholdCents: tc.cents, BlockEnabled: tc.on}
		if blocked, info := BalanceBlocked(p); blocked != tc.block || blocked && info.Window != "balance" {
			t.Fatal(tc, blocked, info)
		}
	}
	p.DeepSeek = config.DeepSeekSettings{Currency: "CNY", ThresholdCents: 500, BlockEnabled: true}
	for _, tc := range []struct {
		money           string
		available, want bool
	}{{"5.00", true, false}, {"4.99", true, true}, {"500", false, true}, {"0", true, true}, {"-0.09", false, true}, {"-0.00", true, true}} {
		raw := fmt.Sprintf(`{"is_available":%t,"balance_infos":[{"currency":"CNY","total_balance":"%s"}]}`, tc.available, tc.money)
		v, err := parseDeepSeek(p.ID, []byte(raw), now)
		if err != nil {
			t.Fatal(err)
		}
		setSnapshot(p.ID, v)
		if got, _ := BalanceBlocked(p); got != tc.want {
			t.Fatal(tc)
		}
	}
	v, _ := parseDeepSeek(p.ID, []byte(`{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"0.10"}]}`), now)
	setSnapshot(p.ID, v)
	if blocked, _ := BalanceBlocked(p); blocked {
		t.Fatal("mixed currencies")
	}
	v, _ = parseDeepSeek(p.ID, []byte(sampleDeepSeek), now.Add(-3*time.Minute))
	setSnapshot(p.ID, v)
	if blocked, _ := BalanceBlocked(p); blocked {
		t.Fatal("expired sample blocked")
	}
	for _, raw := range []string{`{}`, `{"is_available":false}`, `{"balance_infos":[{"currency":"CNY","total_balance":"0"}]}`,
		`{"is_available":true,"balance_infos":[{"currency":"CNY"}]}`, `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"NaN"}]}`,
		`{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"0"},{"currency":"CNY","total_balance":"5"}]}`} {
		if _, err := parseDeepSeek(p.ID, []byte(raw), now); err == nil {
			t.Fatal("invalid data accepted", raw)
		}
	}
}

func TestDeepSeekPoll(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	cfg := config.GetConfig()
	const id = "ds-poll"
	defer PurgeProvider(id)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != "/user/balance" || r.Header.Get("Authorization") != "Bearer mock" || r.Header.Get("X-Api-Key") != "" {
			t.Error("unexpected balance request")
		}
		switch calls.Add(1) {
		case 2:
			w.Header().Set("Location", "/should-not-follow")
			w.WriteHeader(302)
		case 3:
			w.WriteHeader(401)
			io.WriteString(w, "mock")
		default:
			io.WriteString(w, sampleDeepSeek)
		}
	}))
	defer server.Close()
	if err := cfg.AddProvider(config.Provider{ID: id, BaseURL: server.URL + "/anthropic/v1?test=1", APIKey: "mock", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	pollOnce()
	if calls.Load() != 0 {
		t.Fatal("implicit opt-in")
	}
	p, err := cfg.EditProvider(id, func(p *config.Provider) {
		p.DeepSeek = config.DeepSeekSettings{Currency: "CNY", ThresholdCents: 500, BlockEnabled: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	pollOnce()
	pollOnce()
	if got, _ := BalanceBlocked(&p); !got || calls.Load() != 1 {
		t.Fatal("poll schedule or gate", calls.Load())
	}
	for _, want := range []int32{2, 3} {
		if err := RefreshBalance(id); err == nil {
			t.Fatal("expected error")
		}
		if blocked, _ := BalanceBlocked(&p); blocked || calls.Load() != want {
			t.Fatal("failure must open gate", calls.Load())
		}
	}
	if err := RefreshBalance(id); err != nil {
		t.Fatal(err)
	}
	if got, _ := BalanceBlocked(&p); !got {
		t.Fatal("recovery")
	}
	if _, err := cfg.EditProvider(id, func(p *config.Provider) { p.IsActive = false }); err != nil {
		t.Fatal(err)
	}
	if err := RefreshBalance(id); err == nil {
		t.Fatal("polled inactive provider")
	}
	pollOnce()
	if calls.Load() != 4 {
		t.Fatal("unexpected polling")
	}
}

func TestDeepSeekIgnoresPreviousCredentials(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	cfg := config.GetConfig()
	const id = "ds-replaced"
	defer PurgeProvider(id)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			io.WriteString(w, sampleDeepSeek)
			return
		}
		io.WriteString(w, `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"20.00"}]}`)
	}))
	defer srv.Close()
	if err := cfg.AddProvider(config.Provider{ID: id, BaseURL: srv.URL, APIKey: "old", IsActive: true, DeepSeek: config.DeepSeekSettings{Currency: "CNY", ThresholdCents: 500, BlockEnabled: true}}); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- RefreshBalance(id) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("refresh not started")
	}
	pollOnce()
	p, err := cfg.EditProvider(id, func(p *config.Provider) { p.APIKey = "new" })
	ClearSnapshot(id)
	err2 := RefreshBalance(id)
	close(release)
	if <-result == nil || err != nil || err2 != nil || calls.Load() != 2 {
		t.Fatal("wrong refresh lifecycle", err, err2, calls.Load())
	}
	if blocked, _ := BalanceBlocked(&p); blocked || getSnapshot(id).Interval.Balance.Infos[0].Total != "20.00" {
		t.Fatal("old query overrode new credentials")
	}
}
