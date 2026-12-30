package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"switchai/config"
	"switchai/history"
	"switchai/stats"
)

func TestMultiHopImages(t *testing.T) {
	for _, sc := range []string{"native", "text-only", "direct", "retry", "budget", "disabled", "first-sse", "tool", "responses", "count", "terminal-400", "unavailable"} {
		t.Run(sc, func(t *testing.T) {
			path, body := msgPath, aFixture
			pstatus, reply := 400, fixtureError
			if sc == "first-sse" {
				pstatus = 200
				reply = "data: " + fixtureError + "\n\n"
			}
			if sc == "terminal-400" {
				reply = `{"error":{"message":"bad max length"}}`
			}
			if sc == "responses" {
				path = "/v1/responses"
				body = `{"model":"alias-fb","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"` + urlFixture + `"}]}]}`
			}
			if sc == "count" {
				path = msgPath + "/count_tokens"
			}
			if sc == "tool" {
				body = `{"model":"alias-fb","messages":[{"role":"assistant","content":[{"type":"tool_use","name":"a","id":"t","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngFixture + `"}}]}]}]}`
			}
			a := imageUpstream(t, pstatus, reply)
			bstatus, br := 503, `{"error":"overload"}`
			if sc == "retry" {
				bstatus = 400
				br = `{"error":{"message":"Unsupported parameter: 'max_completion_tokens'. Use 'max_tokens' instead."}}`
			}
			b := imageUpstream(t, bstatus, br)
			c := imageUpstream(t, 200, `{"model":"v","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":7,"output_tokens":1}}`)
			cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: a.server}, &fallbackUpstream{server: b.server}, true)
			stats.Init()
			defer stats.Shutdown()
			id := findKeyIDByKey(cfg, key)
			m := cfg.LoadMappingsForKey(id)[0]
			if sc == "count" || sc == "responses" || sc == "native" {
				p := cfg.GetProviderByID("p-fallback")
				p.IsOpenAIFormat = false
				if err := cfg.UpdateProvider(p.ID, *p); err != nil {
					t.Fatal(err)
				}
			}
			if sc == "count" {
				p := cfg.GetProviderByID("p-primary")
				p.IsOpenAIFormat = false
				if err := cfg.UpdateProvider(p.ID, *p); err != nil {
					t.Fatal(err)
				}
			}
			if err := cfg.AddProvider(config.Provider{ID: "third", Name: "Vision", BaseURL: c.server.URL, IsActive: true, Model: "v", IsOpenAIFormat: sc == "responses"}); err != nil {
				t.Fatal(err)
			}
			m.Routing = &config.RoutingPolicy{ExtraFallbacks: []config.FallbackTarget{{ProviderID: "third", Model: "v"}}}
			m.FallbackOnImage = sc == "direct" || sc == "count" || sc == "unavailable"
			m.Routing.FirstTextOnly = sc == "text-only" || sc == "unavailable"

			if sc == "budget" {
				m.Routing.TotalAttempts = 2
			}
			if sc == "disabled" {
				m.FallbackEnabled = false
			}
			if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
				t.Fatal(err)
			}
			if sc == "unavailable" {
				p := cfg.GetProviderByID("third")
				p.IsActive = false
				if err := cfg.UpdateProvider(p.ID, *p); err != nil {
					t.Fatal(err)
				}
			}
			w := sendGatewayRequest(key, path, body)
			an, ac := a.capture()
			bn, bc := b.capture()
			cn, cc := c.capture()
			rows, n := history.GetRecordsSummary(1, 10, history.RecordFilters{})
			if n != 1 || len(rows) != 1 {
				t.Fatalf("no history %d code %d", n, w.Code)
			}
			r := history.GetRecord(rows[0].ID)
			if r.AttemptCount != an+bn+cn {
				t.Fatalf("sent %d/%d/%d trace %+v", an, bn, cn, r.Route)
			}
			switch sc {
			case "terminal-400", "disabled":
				if w.Code != 400 || an != 1 || bn+cn != 0 {
					t.Fatal(w.Code, an, bn, cn)
				}
				return
			case "budget":
				if w.Code != 503 || cn != 0 {
					t.Fatal(w.Code, cn)
				}
				return
			case "unavailable":
				if w.Code != 503 || an+bn+cn != 0 {
					t.Fatal(w.Code, an, bn, cn)
				}
				return
			case "retry":
				if bn != 2 || r.RetryCount != 1 || w.Code != 400 || cn != 0 {
					t.Fatal(bn, w.Code, r.Route)
				}
				return
			case "direct":
				if an != 0 || bn != 1 {
					t.Fatal(an, bn)
				}
			case "responses":
				if bn != 1 || bc.path != msgPath || capturedImages(bc.body) != "u" || cc.path != responsesPath || !strings.Contains(cc.body, `"input_image"`) {
					t.Fatalf("expected native → Messages → native with the original image: %+v", r.Route)
				}
			case "text-only":
				if bn != 0 {
					t.Fatal(bn)
				}
			case "count":
				if an != 1 || bn != 1 || bc.path != path || cc.path != path {
					t.Fatal(an, bn, bc.path, cc.path)
				}
			}
			if w.Code != 200 || cn != 1 || r.Provider != "Vision" || r.SwitchCount != an+bn || len(r.Route) != 3 {
				t.Fatal(w.Code, cn, r.Route)
			}
			for _, call := range []fixtureCapture{ac, bc, cc} {
				if call.body == "" {
					continue
				}
				if sc != "responses" && !strings.Contains(call.body, pngFixture) {
					t.Fatal("base64 lost")
				}
				if sc != "tool" && !strings.Contains(call.body, urlFixture) {
					t.Fatal("url lost")
				}
			}
			report, err := stats.GetModelUsageReport("1d")
			if err != nil || report.Summary.RequestCount != 1 {
				t.Fatal(report, err)
			}
		})
	}
}

func TestQueueHealthHalfOpen(t *testing.T) {
	b := newRateLimitBreaker()
	now := time.Unix(1000, 0)
	b.now = func() time.Time { return now }
	for range 3 {
		ticket := b.acquire("a", false)
		if ticket == nil {
			t.Fatal()
		}
		ticket.finish("http_503")
	}
	if !b.isOpen("a") {
		t.Fatal("5xx failed to open")
	}
	now = now.Add(2 * time.Minute)
	probe := b.acquire("a", false)
	if probe == nil || b.acquire("a", false) != nil {
		t.Fatal("probe not exclusive")
	}
	probe.finish("success")
	if b.isOpen("a") || b.snapshot()["a"].State != "healthy" {
		t.Fatal("not closed")
	}
	for range 6 {
		b.acquire("a", false).finish("image_unsupported")
		b.acquire("a", false).finish("canceled")
	}
	if b.isOpen("a") {
		t.Fatal("false breaker")
	}
}

func TestAccountAwareQueue(t *testing.T) {
	for _, status := range []int{400, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Model string }
				json.NewDecoder(r.Body).Decode(&body)
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if body.Model == "m" {
					w.WriteHeader(status)
					fmt.Fprint(w, `{"error":{"message":"This model does not support image input"},"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
					return
				}
				fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
			}))
			defer primary.Close()
			standby := imageUpstream(t, 200, `{"model":"v","choices":[{"message":{"content":"ok"}}]}`)
			cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: primary}, &fallbackUpstream{server: standby.server}, true)
			id := findKeyIDByKey(cfg, key)
			m := cfg.LoadMappingsForKey(id)[0]
			m.FallbackProviderID = "p-primary"
			m.FallbackProviderModel = "same-account-vision"
			m.Routing = &config.RoutingPolicy{ExtraFallbacks: []config.FallbackTarget{{ProviderID: "p-fallback", Model: "v"}}}
			if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
				t.Fatal(err)
			}
			w := sendGatewayRequest(key, msgPath, aFixture)
			count, _ := standby.capture()
			if w.Code != 200 || (status == 400 && (count != 0 || int(calls.Load()) != 2)) || (status == 429 && (count != 1 || int(calls.Load()) != 1)) {
				t.Fatal(w.Code, calls.Load(), count)
			}
			rows, _ := history.GetRecordsSummary(1, 10, history.RecordFilters{})
			r := history.GetRecord(rows[0].ID)
			h := HealthSnapshot()["p-primary"]
			if h.LastSwitch == 0 || h.SwitchReason != r.Route[0].Reason || h.SwitchModel != "m" {
				t.Fatal(h)
			}
			if r.Route[0].TotalTokens != 9 || r.TotalTokens != 0 || !r.Route[len(r.Route)-1].OutputStarted || r.SwitchCount != 1 {
				t.Fatal(r.Route)
			}
		})
	}
}

func TestRateLimitedAccountStaysSkippedAcrossHops(t *testing.T) {
	for _, status := range []int{429, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			a := imageUpstream(t, 429, `{"error":"limit"}`)
			b := imageUpstream(t, status, `{"error":"busy"}`)
			c := imageUpstream(t, 200, `{"model":"v","content":[{"type":"text","text":"ok"}]}`)
			cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: a.server}, &fallbackUpstream{server: b.server}, true)
			if err := cfg.AddProvider(config.Provider{ID: "third", Name: "Vision", BaseURL: c.server.URL, IsActive: true, Model: "v"}); err != nil {
				t.Fatal(err)
			}
			id := findKeyIDByKey(cfg, key)
			m := cfg.LoadMappingsForKey(id)[0]
			m.Routing = &config.RoutingPolicy{TotalAttempts: 3, ExtraFallbacks: []config.FallbackTarget{{ProviderID: "p-primary", Model: "other"}, {ProviderID: "third", Model: "v"}}}
			if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
				t.Fatal(err)
			}
			w := sendGatewayRequest(key, msgPath, aFixture)
			n, _ := a.capture()
			rows, num := history.GetRecordsSummary(1, 10, history.RecordFilters{Route: map[int]string{429: "http_429", 504: "timeout"}[status]})
			if n != 1 || w.Code != 200 || num != 1 || rows[0].AttemptCount != 3 || rows[0].SwitchCount != 2 {
				t.Fatal(n, w.Code, num)
			}
			r := history.GetRecord(rows[0].ID)
			if len(r.Route) != 4 || r.Route[2].Reason != "rate_limited" || r.Route[2].Attempt != 0 {
				t.Fatal(r.Route)
			}
		})
	}
}
