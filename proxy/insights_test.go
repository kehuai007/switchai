package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"switchai/history"
	"switchai/stats"
)

func TestInsightsImageFallbackKeepsAccountingSeparate(t *testing.T) {
	a := imageUpstream(t, 400, fixtureError)
	b := imageUpstream(t, 200, `{"model":"vision-real","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":800}}}`)
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: a.server}, &fallbackUpstream{server: b.server}, true)
	stats.Init()
	defer stats.Shutdown()
	if err := stats.AddPrice(stats.Price{ProviderID: "p-fallback", Model: "vision-real", EffectiveMS: time.Now().Add(-time.Hour).UnixMilli(), Currency: "USD", Input: 2, Output: 10, CacheRead: 0.5}); err != nil {
		t.Fatal(err)
	}
	w := sendGatewayRequest(key, msgPath, aFixture)
	hits, capture := b.capture()
	if w.Code != 200 || hits != 1 || !strings.Contains(capture.body, pngFixture) || !strings.Contains(capture.body, urlFixture) {
		t.Fatal("routing changed", w.Code, hits)
	}
	r, err := stats.GetInsights(1)
	if err != nil || r.Summary.Successes != 1 || r.Summary.Requests != 1 || r.Summary.Accepted != 1 || r.Summary.Attempts != 2 || len(r.Bills) != 1 {
		t.Fatal(err, r.Summary, r.Bills)
	}
	bill := r.Bills[0]
	if bill.Amount != 0.0018 || bill.Tokens.Input != 200 || bill.Tokens.CacheRead != 800 || bill.ProviderID != "p-fallback" {
		t.Fatal(bill)
	}
	u, err := stats.GetModelUsageReport("1d")
	if err != nil || u.Summary.RequestCount != 1 || u.Summary.TotalTokens != 1100 {
		t.Fatal(err, u.Summary)
	}
}

func TestEffectiveDelta(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		delta any
		ok    bool
	}{
		{"content_block_delta", map[string]any{"text": ""}, false},
		{"content_block_delta", map[string]any{"signature": "x"}, false},
		{"content_block_delta", map[string]any{"partial_json": "{}"}, true},
		{"content_block_delta", map[string]any{"thinking": "start"}, true},
		{"response.output_text.delta", "", false},
		{"response.output_text.delta", "x", true},
		{"response.function_call_arguments.delta", "{", true},
		{"", map[string]any{"role": "assistant"}, false},
		{"", map[string]any{"content": "hello"}, true},
	} {
		if firstBusinessDelta(tc.kind, tc.delta) != tc.ok {
			t.Error(tc)
		}
	}
}

// A transport may deliver an empty HTTP 200 even though the downstream
// context was canceled just before the response became available.
type cancelAtHeaders struct {
	cancel context.CancelFunc
	calls  int
}

func (rt *cancelAtHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Body.Close()
	rt.calls++
	rt.cancel()
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
}

func TestInsightsCancelAtHeaders(t *testing.T) {
	a, b := imageUpstream(t, 200, ""), imageUpstream(t, 200, "")
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: a.server}, &fallbackUpstream{server: b.server}, true)
	stats.Init()
	defer stats.Shutdown()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &cancelAtHeaders{cancel: cancel}
	prev := upstreamClient
	upstreamClient = &http.Client{Transport: rt}
	defer func() { upstreamClient = prev }()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, msgPath, strings.NewReader(aFixture))
	req.Header.Set("x-api-key", key)
	newTestEngine().ServeHTTP(httptest.NewRecorder(), req)
	rows, n := history.GetRecordsSummary(1, 10, history.RecordFilters{Route: "canceled"})
	report, err := stats.GetInsights(1)
	if err != nil {
		t.Fatal(err)
	}
	v := report.Summary
	if rt.calls != 1 || n != 1 || rows[0].StatusCode != 499 ||
		v.Canceled != 1 || v.Successes != 0 || v.Accepted != 0 || v.Attempts != 1 || HealthSnapshot()["p-primary"].Failures != 0 {
		t.Fatalf("calls=%d history=%+v performance=%+v", rt.calls, rows, v)
	}
}
