package proxy

import (
	"strings"
	"testing"
	"time"

	"switchai/config"
	"switchai/history"
	"switchai/quota"
)

func TestDeepSeekImageQueue(t *testing.T) {
	for _, tc := range []struct {
		name, blockID, total              string
		primary, secondary, third, status int
	}{
		{"skip primary", "p-primary", "4.99", 0, 1, 0, 200},
		{"reject then skip standby", "p-fallback", "4.999", 1, 0, 1, 200},
		{"direct image route", "p-fallback", "0", 0, 0, 1, 200},
		{"threshold equal", "p-primary", "5.00", 1, 1, 0, 200},
		{"expired sample", "p-primary", "0", 1, 1, 0, 200},
		{"no fallback", "p-primary", "0", 0, 0, 0, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := imageUpstream(t, 400, fixtureError)
			b := imageUpstream(t, 200, `{"model":"vision","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
			c := imageUpstream(t, 200, `{"model":"third","content":[{"type":"text","text":"ok"}]}`)
			cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: a.server}, &fallbackUpstream{server: b.server}, tc.name != "no fallback")
			if err := cfg.AddProvider(config.Provider{ID: "third", Name: "third", BaseURL: c.server.URL, Model: "third", IsActive: true}); err != nil {
				t.Fatal(err)
			}
			if tc.third > 0 {
				kid := findKeyIDByKey(cfg, key)
				m := cfg.LoadMappingsForKey(kid)[0]
				m.FallbackOnImage = tc.name == "direct image route"
				m.Routing = &config.RoutingPolicy{ExtraFallbacks: []config.FallbackTarget{{ProviderID: "third", Model: "third"}}}
				if err := cfg.UpdateMapping(kid, m.ID, m); err != nil {
					t.Fatal(err)
				}
			}
			_, err := cfg.EditProvider(tc.blockID, func(p *config.Provider) {
				p.DeepSeek = config.DeepSeekSettings{Currency: "CNY", ThresholdCents: 500, BlockEnabled: true}
			})
			if err != nil {
				t.Fatal(err)
			}
			updated := time.Now()
			if tc.name == "expired sample" {
				updated = updated.Add(-time.Hour)
			}
			quota.SetSnapshotForTest(tc.blockID, &quota.Snapshot{ProviderID: tc.blockID, Interval: quota.IntervalWindow{Source: "deepseek", LastSuccessAt: updated, Balance: &config.AccountBalance{Available: true, Infos: []config.BalanceInfo{{Currency: "CNY", Total: tc.total}}}}})
			defer quota.PurgeProvider(tc.blockID)
			w := sendGatewayRequest(key, msgPath, aFixture)
			ah, _ := a.capture()
			bh, br := b.capture()
			ch, cr := c.capture()
			if w.Code != tc.status || ah != tc.primary || bh != tc.secondary || ch != tc.third {
				t.Fatalf("wire=%d calls=%d/%d/%d response=%s", w.Code, ah, bh, ch, w.Body)
			}
			if bh > 0 && capturedImages(br.body) != "BU" || ch > 0 && capturedImages(cr.body) != "bu" {
				t.Fatal("lost or reordered images")
			}
			if tc.status == 403 && (!strings.Contains(w.Body.String(), `"window":"balance"`) || strings.Contains(w.Body.String(), "%")) {
				t.Fatal(w.Body.String())
			}
			rows, n := history.GetRecordsSummary(1, 10, history.RecordFilters{})
			if n != 1 || rows[0].AttemptCount != ah+bh+ch {
				t.Fatal("incorrect send count", rows)
			}
		})
	}
}
