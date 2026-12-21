package proxy

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"switchai/history"
	"switchai/stats"
)

func TestGatewayClientUsageAfterFallback(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			usage := `{"model":"m2","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15}}`
			body := oFixture
			if stream {
				usage = "data: " + usage + "\n\ndata: [DONE]\n\n"
				body = `{"stream":true,` + body[1:]
			}
			primary := imageUpstream(t, 400, fixtureError)
			fallback := imageUpstream(t, 200, usage)
			_, key := setupFallbackEnv(t, &fallbackUpstream{server: primary.server}, &fallbackUpstream{server: fallback.server}, true)
			stats.Init()
			t.Cleanup(stats.Shutdown)
			req := httptest.NewRequest("POST", chatPath, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("User-Agent", "Go-http-client/1.1")
			req.Header.Set("Originator", "codex_cli_rs")
			req.Header.Set("Version", "0.92.0")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			newTestEngine().ServeHTTP(w, req)
			r, err := stats.GetModelUsageReport("1d")
			if err != nil {
				t.Fatal(err)
			}
			logs, _ := history.GetRecordsSummary(1, 5, history.RecordFilters{})
			if w.Code != 200 || len(logs) != 1 || logs[0].Provider != "Fallback" || len(r.Clients) != 1 || len(r.Clients[0].Versions) != 1 {
				t.Fatalf("stream=%v status=%d logs=%+v clients=%+v", stream, w.Code, logs, r.Clients)
			}
			c := r.Clients[0]
			v := c.Versions[0]
			if c.Client != "Codex CLI" || c.Client != logs[0].Client || v.ClientVersion != "0.92.0" || v.ClientVersion != logs[0].ClientVersion || v.RequestCount != 1 || v.TotalTokens != 15 || v.TotalTokens != r.Summary.TotalTokens {
				t.Fatalf("stream=%v usage=%+v", stream, c)
			}
		})
	}
}
