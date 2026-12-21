package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"switchai/config"
	"switchai/history"
)

func TestPolicyDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   config.RoutingPolicy
		status   int
		cause    string
		fallback bool
	}{
		{"header", config.RoutingPolicy{HeaderSeconds: 1}, 200, "timeout", true},
		{"stream-first", config.RoutingPolicy{FirstByteSeconds: 1}, 200, "timeout", true},
		{"non-stream", config.RoutingPolicy{NonStreamSeconds: 1}, 200, "timeout", true},
		{"total", config.RoutingPolicy{TotalSeconds: 1}, 504, "timeout", false},
		{"idle-after-output", config.RoutingPolicy{IdleSeconds: 1}, 504, "timeout", false},
		{"client-cancel", config.RoutingPolicy{}, 499, "canceled", false},
		{"image-sse-empty", config.RoutingPolicy{}, 200, "network", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream := tc.name == "stream-first" || tc.name == "idle-after-output" || tc.name == "image-sse-empty"
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if tc.name == "client-cancel" {
					cancel()
					return
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					if tc.name == "idle-after-output" {
						fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"m\"}}\n")
					}
					w.(http.Flusher).Flush()
					if tc.name == "image-sse-empty" {
						return
					}
				} else if tc.name == "non-stream" {
					w.Header().Set("Content-Type", "application/json")
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(4 * time.Second):
					t.Error("deadline did not stop upstream")
				}
			}))
			defer primary.Close()
			fallback := imageUpstream(t, 200, `{"content":[{"type":"text","text":"ok"}]}`)
			cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: primary}, &fallbackUpstream{server: fallback.server}, true)
			p := cfg.GetProviderByID("p-primary")
			p.IsOpenAIFormat = false
			if err := cfg.UpdateProvider(p.ID, *p); err != nil {
				t.Fatal(err)
			}
			id := findKeyIDByKey(cfg, key)
			m := cfg.LoadMappingsForKey(id)[0]
			tc.policy.MaxAttempts = 1
			m.Routing = &tc.policy
			if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
				t.Fatal(err)
			}
			body := aFixture
			if stream {
				body = `{"stream":true,` + body[1:]
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, msgPath, strings.NewReader(body))
			req.Header.Set("x-api-key", key)
			w := httptest.NewRecorder()
			newTestEngine().ServeHTTP(w, req)
			rows, n := history.GetRecordsSummary(1, 10, history.RecordFilters{Route: tc.cause})
			hits, call := fallback.capture()
			if n != 1 || rows[0].StatusCode != tc.status || hits != map[bool]int{true: 1}[tc.fallback] {
				all, _ := history.GetRecordsSummary(1, 10, history.RecordFilters{})
				t.Fatalf("wire status %d, hits %d, history %+v", w.Code, hits, all)
			}
			record := history.GetRecord(rows[0].ID)
			if record.Route[0].OutputStarted != (tc.name == "idle-after-output") || record.Route[0].Reason != tc.cause {
				t.Fatal(record.Route)
			}
			if tc.fallback && (!strings.Contains(call.body, pngFixture) || !strings.Contains(call.body, urlFixture)) {
				t.Fatal("fallback lost images")
			}
			if tc.status == 499 && HealthSnapshot()[p.ID].Failures != 0 {
				t.Fatal("client cancellation affected health")
			}
		})
	}
}

func TestConcurrentProbeAndRecovery(t *testing.T) {
	b := newRateLimitBreaker()
	now := time.Now()
	b.now = func() time.Time { return now }
	stale := b.acquire("node", false)
	for range 3 {
		b.acquire("node", false).finish("timeout")
	}
	now = now.Add(rateLimitBreakerCooldown)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	var probe *healthTicket
	for range 48 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v := b.acquire("node", false); v != nil {
				if admitted.Add(1) == 1 {
					probe = v
				}
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 1 || !b.snapshot()["node"].Probing {
		t.Fatal(admitted.Load())
	}
	stale.finish("success")
	if !b.snapshot()["node"].Probing {
		t.Fatal("late result released probe")
	}
	probe.finish("http_503")
	if b.acquire("node", false) != nil {
		t.Fatal("failed probe did not cool down")
	}
	now = now.Add(rateLimitBreakerCooldown)
	b.acquire("node", false).finish("success")
	if st := b.snapshot()["node"]; st.State != "healthy" || st.Failures != 0 || st.Samples != 5 || st.Successes != 1 {
		t.Fatal(st)
	}
}
