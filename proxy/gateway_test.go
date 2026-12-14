package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"switchai/config"
	"switchai/history"
	"switchai/quota"
)

// 双图同时验证 data URL 与 HTTPS，检查实际出站结构及完整内容。
const pngFixture = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
const urlFixture = "https://image.invalid/fixture.png"
const aFixture = `{"model":"alias-fb","max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngFixture + `"}},{"type":"image","source":{"type":"url","url":"` + urlFixture + `"}}]}]}`
const oFixture = `{"model":"alias-fb","messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + pngFixture + `"}},{"type":"image_url","image_url":{"url":"` + urlFixture + `"}}]}]}`
const fixtureError = `{"error":{"type":"invalid_request_error","message":"This model does not support image input"}}`
const fixtureOK = `{"model":"m2","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
const msgPath = "/v1/messages"
const chatPath = "/v1/chat/completions"

type fixtureCapture struct{ path, body string }
type fixtureServer struct {
	data   []fixtureCapture
	mu     sync.Mutex
	server *httptest.Server
}

func imageUpstream(t *testing.T, status int, body string) *fixtureServer {
	s := &fixtureServer{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.data = append(s.data, fixtureCapture{r.URL.RequestURI(), string(b)})
		s.mu.Unlock()
		if strings.HasPrefix(body, "data:") {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(s.server.Close)
	return s
}
func (s *fixtureServer) capture() (int, fixtureCapture) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) == 0 {
		return 0, fixtureCapture{}
	}
	return len(s.data), s.data[len(s.data)-1]
}
func sendGatewayRequest(key, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	newTestEngine().ServeHTTP(w, r)
	return w
}
func capturedImages(body string) string {
	var data map[string]any
	if json.Unmarshal([]byte(body), &data) != nil {
		return "-"
	}
	var result string
	var walk func(any)
	walk = func(v any) {
		for _, item := range asSlice(v) {
			m := asMap(item)
			switch m["type"] {
			case "image":
				src := asMap(m["source"])
				switch {
				case src["type"] == "base64" && src["data"] == pngFixture && src["media_type"] == "image/png":
					result += "b"
				case src["type"] == "url" && src["url"] == urlFixture:
					result += "u"
				case src["type"] == "file" && src["file_id"] == "file-review":
					result += "f"
				default:
					result += "?"
				}
			case "image_url":
				switch asMap(m["image_url"])["url"] {
				case "data:image/png;base64," + pngFixture:
					result += "B"
				case urlFixture:
					result += "U"
				default:
					result += "?"
				}
			default:
				walk(m["content"])
			}
		}
	}
	walk(data["messages"])
	if result == "" {
		return "0"
	}
	return result
}
func TestGatewayImages(t *testing.T) {
	const file = `{"model":"alias-fb","max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"image","source":{"type":"file","file_id":"file-review"}}]}]}`
	const tool = `{"model":"alias-fb","max_tokens":128,"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"grab","id":"x","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngFixture + `"}}]}]}]}`
	const responses = `{"model":"alias-fb","input":[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_image","image_url":"` + urlFixture + `"}]}]}`
	stream := `{"stream":true,` + aFixture[1:]
	for _, tc := range []struct {
		name, path, req                 string
		primaryO, backupO               bool
		status                          int
		reply                           string
		expectedPrimary, expectedBackup string
	}{
		{"reject400", msgPath, aFixture, false, true, 400, fixtureError, "bu", "BU"},
		{"unsupportedType", msgPath, aFixture, true, false, 400, `{"error":{"message":"Unsupported content type: image_url"}}`, "BU", "bu"},
		{"quoted", msgPath, aFixture, true, false, 400, `{"error":{"message":"This model does not support the 'image_url' content type."}}`, "BU", "bu"},
		{"textOnly", msgPath, aFixture, true, true, 400, `{"error":{"message":"This model only supports text input."}}`, "BU", "BU"},
		{"reject422", chatPath, oFixture, true, false, 422, fixtureError, "BU", "bu"},
		{"text200", msgPath, aFixture, false, true, 200, `{"content":[{"type":"text","text":"I cannot see images"}]}`, "bu", "-"},
		{"jsonError200", msgPath, aFixture, true, true, 200, fixtureError, "BU", "BU"},
		{"sseError200", msgPath, stream, true, true, 200, "data: " + fixtureError + "\n\n", "BU", "BU"},
		{"429AA", msgPath, aFixture, false, false, 429, fixtureError, "bu", "bu"},
		{"429AO", msgPath, aFixture, false, true, 429, fixtureError, "bu", "BU"},
		{"503OA", chatPath, oFixture, true, false, 503, fixtureError, "BU", "bu"},
		{"502OO", chatPath, oFixture, true, true, 502, fixtureError, "BU", "BU"},
		{"503AOA", msgPath, aFixture, true, false, 503, fixtureError, "BU", "bu"},
		{"fileAO", msgPath, file, false, true, 429, fixtureError, "f", "-"},
		{"fileAOA", msgPath, file, true, false, 429, fixtureError, "-", "f"},
		{"toolAO", msgPath, tool, false, true, 429, fixtureError, "b", "B"},
		{"responses", "/v1/responses", responses, true, true, 429, fixtureError, "0", "0"},
		{"countTokens", msgPath + "/count_tokens", aFixture, false, true, 503, fixtureError, "bu", "-"},
		{"529", msgPath, aFixture, false, true, 529, fixtureError, "bu", "BU"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := imageUpstream(t, tc.status, tc.reply)
			reply := fixtureOK
			if !tc.backupO {
				reply = `{"model":"m2","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`
			}
			b := imageUpstream(t, 200, reply)
			cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: p.server}, &fallbackUpstream{server: b.server}, true)
			for id, open := range map[string]bool{"p-primary": tc.primaryO, "p-fallback": tc.backupO} {
				v := *cfg.GetProviderByID(id)
				v.IsOpenAIFormat = open
				if err := cfg.UpdateProvider(id, v); err != nil {
					t.Fatal(err)
				}
			}
			w := sendGatewayRequest(key, tc.path, tc.req)
			pc, pr := p.capture()
			bc, br := b.capture()
			pi, bi := capturedImages(pr.body), capturedImages(br.body)
			t.Logf("%s primary=%d %s %s backup=%d %s %s HTTP=%d", tc.name, pc, pr.path, pi, bc, br.path, bi, w.Code)
			wantBC, wantCode := 0, tc.status
			if tc.expectedBackup != "-" {
				wantBC = 1
				wantCode = 200
			}
			wantPC := 1
			if tc.name == "fileAOA" {
				wantPC = 0
			}
			if tc.name == "fileAO" {
				wantCode = 400
			}
			if pc != wantPC || bc != wantBC || pi != tc.expectedPrimary || bi != tc.expectedBackup || w.Code != wantCode || pc > 0 && !strings.Contains(pr.body, `"model":"m"`) || bc > 0 && !strings.Contains(br.body, `"model":"m2"`) {
				t.Fatal("unexpected outbound request or status")
			}
			if tc.name == "responses" && (!strings.Contains(br.body, urlFixture) || br.path != tc.path) {
				t.Fatal(br)
			}
			if tc.name == "fileAO" {
				return
			}
			if tc.name == "toolAO" && !strings.Contains(br.body, `"role":"tool"`) {
				t.Fatal(br)
			}
			rows, _ := history.GetRecordsSummary(1, 20, history.RecordFilters{})
			if len(rows) != 1 {
				t.Fatal(len(rows))
			}
			rec := history.GetRecord(rows[0].ID)
			if rec == nil || asMap(rec.RequestHeaders)["Authorization"] != nil {
				t.Fatal("missing record or leaked credential")
			}
		})
	}
}
func TestGatewayRouting(t *testing.T) {
	p := newFallbackUpstream(t, 503, fixtureError)
	b := newFallbackUpstream(t, 200, fixtureOK)
	cfg, key := setupFallbackEnv(t, p, b, true)
	referenced, err := cfg.HasMappingsForProvider("p-fallback")
	if err != nil || !referenced {
		t.Fatal("missing reference", err)
	}
	quota.SetBlockEnabled("p-fallback", true)
	quota.SetSnapshotForTest("p-fallback", &quota.Snapshot{ProviderID: "p-fallback", Interval: quota.IntervalWindow{Enabled: true, UsedPercent: 100}})
	defer quota.PurgeProvider("p-fallback")
	blocked, _ := quota.IsBlocked("p-fallback", 99)
	w := sendGatewayRequest(key, msgPath, aFixture)
	t.Logf("backup referenced=%v blocked=%v hits=%d HTTP=%d", referenced, blocked, b.hits, w.Code)
	if !blocked || b.hits != 0 || w.Code != 503 {
		t.Fail()
	}
	if err := cfg.DeleteProvider("p-fallback"); err == nil {
		t.Error("deleted a referenced fallback")
	}
}
func TestGatewayEdge(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest("POST", msgPath+"?beta=true", nil).WithContext(ctx)
	p := &config.Provider{BaseURL: "https://upstream.invalid/v1"}
	req, body, _, err := buildUpstreamRequest(c, []byte(`{"model":"alias","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"grab","input":{"id":9007199254740993}}]}]}`), p, "m", false, "test")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("target=%s canceled=%v number=%s", req.URL.RequestURI(), req.Context().Err(), body)
	if req.Context().Err() == nil || !strings.Contains(string(body), "9007199254740993") || req.URL.Path != "/v1/messages" {
		t.Fail()
	}
	p.IsOpenAIFormat = true
	req, _, _, err = buildUpstreamRequest(c, []byte(aFixture), p, "m", false, "test")
	if err != nil || req.URL.RawQuery != "beta=true" || req.Header.Get("anthropic-version") != "" {
		t.Fail()
	}
}
func TestGatewaySSE(t *testing.T) {
	// Neither EOF nor the last frame is available until the client sees the first.
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		io.WriteString(gz, "data: "+`{"choices":[{"delta":{"content":"hello"}}]}`+"\n\n")
		gz.Flush()
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(gz, "data: [DONE]\n\n")
	}))
	defer s.Close()
	backup := newFallbackUpstream(t, 200, fixtureOK)
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: s}, backup, true)
	gateway := httptest.NewServer(newTestEngine())
	defer gateway.Close()
	defer unblock()
	req, err := http.NewRequest("POST", gateway.URL+msgPath, strings.NewReader(`{"stream":true,`+aFixture[1:]))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r := bufio.NewReader(resp.Body)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("expected content before upstream EOF: %v", err)
		}
		if strings.Contains(line, "hello") {
			break
		}
	}
	unblock()
	tail, err := io.ReadAll(r)
	if err != nil || !strings.Contains(string(tail), "message_stop") || backup.hits != 0 {
		t.Fatalf("tail=%q err=%v", tail, err)
	}
}

func TestGatewayLongFrame(t *testing.T) {
	stream := `{"stream":true,` + aFixture[1:]
	p := imageUpstream(t, 200, "data: "+`{"choices":[{"delta":{"content":"`+strings.Repeat("x", 1048600)+`TAIL"}}]}`+"\n\ndata: [DONE]\n\n")
	b := imageUpstream(t, 200, fixtureOK)
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: p.server}, &fallbackUpstream{server: b.server}, true)
	w := sendGatewayRequest(key, msgPath, stream)
	body := w.Body.String()
	t.Logf("long frame: status=%d tail=%v stop=%v", w.Code, strings.Contains(body, "TAIL"), strings.Contains(body, "message_stop"))
	if w.Code != 200 || !strings.Contains(body, "TAIL") || !strings.Contains(body, "message_stop") {
		t.Fail()
	}
}
func TestGatewayLocalShape(t *testing.T) {
	// Two different aliases are not needed. Keep provider and protocol identical, change only target model.
	for _, scenario := range []string{"disabled", "same-quota", "primary429", "primary400", "closed-backup"} {
		t.Run(scenario, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var v map[string]any
				json.Unmarshal(raw, &v)
				model := asString(v["model"])
				mu.Lock()
				seen = append(seen, model+":"+capturedImages(string(raw)))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if model == "deepseek-flash" {
					if scenario == "primary400" {
						w.WriteHeader(400)
					} else {
						w.WriteHeader(429)
					}
					io.WriteString(w, fixtureError)
					return
				}
				io.WriteString(w, `{"content":[{"type":"text","text":"ok"}]}`)
			}))
			t.Cleanup(srv.Close)
			cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: srv}, &fallbackUpstream{server: srv}, true)
			pid := "p-primary"
			p := *cfg.GetProviderByID(pid)
			p.IsOpenAIFormat = false
			p.Model = "deepseek-flash;vision"
			if err := cfg.UpdateProvider(pid, p); err != nil {
				t.Fatal(err)
			}
			id := findKeyIDByKey(cfg, key)
			m := cfg.LoadMappingsForKey(id)[0]
			m.ProviderModel = "deepseek-flash"
			m.FallbackProviderID = pid
			m.FallbackProviderModel = "vision"
			if scenario == "disabled" {
				m.FallbackEnabled = false
			}
			if scenario == "closed-backup" {
				m.FallbackProviderModel = m.ProviderModel
			}
			if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
				t.Fatal(err)
			}
			if scenario == "same-quota" {
				quota.SetBlockEnabled(pid, true)
				quota.SetSnapshotForTest(pid, &quota.Snapshot{ProviderID: pid, Interval: quota.IntervalWindow{Enabled: true, UsedPercent: 100}})
				defer quota.PurgeProvider(pid)
			}
			w := sendGatewayRequest(key, msgPath, `{"thinking":{"type":"adaptive"},`+aFixture[1:])
			mu.Lock()
			defer mu.Unlock()
			t.Log(scenario, seen, w.Code)
			want := map[string]string{"disabled": "deepseek-flash:bu", "same-quota": "", "primary429": "deepseek-flash:bu,vision:bu", "primary400": "deepseek-flash:bu,vision:bu", "closed-backup": "deepseek-flash:bu"}
			if strings.Join(seen, ",") != want[scenario] {
				t.Fatal("unexpected route")
			}
		})
	}
}

func TestGatewayRetryHistory(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		if strings.Contains(string(raw), `"max_completion_tokens"`) {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"unsupported parameter: 'max_completion_tokens'"}}`)
			return
		}
		io.WriteString(w, fixtureOK)
	}))
	t.Cleanup(srv.Close)
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: srv}, &fallbackUpstream{server: srv}, true)
	w := sendGatewayRequest(key, msgPath, aFixture)
	records, _ := history.GetRecordsSummary(1, 20, history.RecordFilters{})
	rec := history.GetRecord(records[0].ID)
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || rec.RetryCount != 1 || w.Code != 200 || rec.RequestBody == bodies[0] || rec.RequestBody != bodies[1] || capturedImages(bodies[1]) != "BU" {
		t.Fatal("retry unexpected outbound request or status")
	}
	t.Log("history matches final attempt")
}

func TestGatewayOverload(t *testing.T) {
	s := imageUpstream(t, 529, `{"error":{"type":"overloaded_error","message":"overloaded"}}`)
	b := imageUpstream(t, 200, fixtureOK)
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: s.server}, &fallbackUpstream{server: b.server}, true)
	w := sendGatewayRequest(key, msgPath, aFixture)
	pc, _ := s.capture()
	bc, _ := b.capture()
	t.Logf("overload: primary=%d backup=%d http=%d", pc, bc, w.Code)
	if pc != 3 || bc != 1 || w.Code != 200 {
		t.Fail()
	}
}

func TestGatewayUsageAndParallelTools(t *testing.T) {
	o := map[string]any{"prompt_tokens": 100, "prompt_tokens_details": map[string]any{"cached_tokens": 80}, "completion_tokens": 4}
	a := map[string]any{"input_tokens": 20, "cache_read_input_tokens": 80, "cache_creation_input_tokens": 5, "output_tokens": 4}
	t.Logf("nonstream O->A=%v A->O=%v; normalized O input=%d", openAIUsageToClaude(o), claudeUsageToOpenAI(a), parseOpenAIUsage(o).inputTokens)
	if openAIUsageToClaude(o)["input_tokens"] != 20 || claudeUsageToOpenAI(a)["prompt_tokens"] != 105 || parseOpenAIUsage(o).inputTokens != 20 {
		t.Fail()
	}
	s := newOpenAIToClaudeStream()
	closed := map[int]bool{}
	late := false
	var frames []string
	for step, idx := range []int{0, 1, 0, 1} {
		call := map[string]any{"index": idx, "function": map[string]any{"arguments": "}"}}
		if step < 2 {
			call["id"] = fmt.Sprintf("tool_%d", idx)
			call["function"] = map[string]any{"name": "f", "arguments": "{"}
		}
		v, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{call}}}}})
		frames = append(frames, s.Feed(string(v))...)
	}
	frames = append(frames, s.Finish()...)
	for _, frame := range frames {
		for _, line := range strings.Split(frame, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var event struct {
				Type  string
				Index int
			}
			if err := json.Unmarshal([]byte(line[6:]), &event); err != nil {
				t.Fatal(err)
			}
			if event.Type == "content_block_stop" {
				closed[event.Index] = true
			}
			if event.Type == "content_block_delta" && closed[event.Index] {
				late = true
			}
		}
	}
	if len(closed) != 2 || strings.Count(strings.Join(frames, ""), `"partial_json":"{}"`) != 2 {
		t.Fatal(frames)
	}
	t.Logf("delta after stop=%v", late)
	if late {
		t.Fail()
	}
}

func TestImageRouteAfterReload(t *testing.T) {
	primary := imageUpstream(t, 200, fixtureOK)
	backup := imageUpstream(t, 200, fixtureOK)
	cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: primary.server}, &fallbackUpstream{server: backup.server}, true)
	id := findKeyIDByKey(cfg, key)
	m := cfg.LoadMappingsForKey(id)[0]
	if m.FallbackOnImage {
		t.Fatal("must be opt-in")
	}
	m.FallbackOnImage = true
	if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if !cfg.GetServerKeys()[0].Mappings[0].FallbackOnImage {
		t.Fatal("lost image setting")
	}
	if w := sendGatewayRequest(key, msgPath, aFixture); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if hits, _ := primary.capture(); hits != 0 {
		t.Fatal("image sent to text-only primary")
	}
	if n, req := backup.capture(); n != 1 || capturedImages(req.body) != "BU" {
		t.Fatal(req)
	}
	if w := sendFallbackChatRequest(key); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if n, _ := primary.capture(); n != 1 {
		t.Fatal("text should still use primary")
	}
	quota.SetBlockEnabled("p-fallback", true)
	quota.SetSnapshotForTest("p-fallback", &quota.Snapshot{Interval: quota.IntervalWindow{Enabled: true, UsedPercent: 100}})
	defer quota.PurgeProvider("p-fallback")
	if w := sendGatewayRequest(key, msgPath, aFixture); w.Code != 503 {
		t.Fatal(w.Code)
	}
	if n, _ := primary.capture(); n != 1 {
		t.Fatal("blocked target must not silently fall through")
	}
}
func TestNoBlindImageRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reply  string
		body   string
		want   int
	}{
		{"invalid", 400, `{"error":{"message":"model does not support image format WEBP"}}`, aFixture, 400},
		{"unrelated", 400, `{"error":{"message":"parameter logprobs is only supported by certain models"}}`, aFixture, 400},
		{"without-image", 400, fixtureError, `{"model":"alias-fb","messages":[{"role":"user","content":"test"}]}`, 400},
		{"oversize", 413, fixtureError, aFixture, 413},
		{"embedded", 200, `{"error":{"message":"malformed input"}}`, aFixture, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newFallbackUpstream(t, tc.status, tc.reply)
			b := newFallbackUpstream(t, 200, fixtureOK)
			_, key := setupFallbackEnv(t, p, b, true)
			w := sendGatewayRequest(key, msgPath, tc.body)
			if w.Code != tc.want || p.hits != 1 || b.hits != 0 || !strings.Contains(w.Body.String(), "error") {
				t.Fatalf("status=%d hits=%d/%d body=%s", w.Code, p.hits, b.hits, w.Body.String())
			}
		})
	}
}
func TestStreamDoesNotReplayAfterOutput(t *testing.T) {
	first := "data: " + `{"choices":[{"delta":{"content":"first"}}]}` + "\n\n"
	for _, tc := range []struct{ name, tail string }{
		{"early-eof", ""}, {"late-error", "data: " + fixtureError + "\n\n"},
		{"large", "data: " + strings.Repeat("x", 1<<20) + "\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SWITCHAI_MAX_RESPONSE_MIB", "1")
			p := imageUpstream(t, 200, first+tc.tail)
			b := newFallbackUpstream(t, 200, fixtureOK)
			_, key := setupFallbackEnv(t, &fallbackUpstream{server: p.server}, b, true)
			w := sendGatewayRequest(key, msgPath, `{"stream":true,`+aFixture[1:])
			if b.hits != 0 || strings.Contains(w.Body.String(), "message_stop") || !strings.Contains(w.Body.String(), "first") || !strings.Contains(w.Body.String(), "event: error") {
				t.Fatalf("unexpected stream %.500s", w.Body.String())
			}
			rows, _ := history.GetRecordsSummary(1, 20, history.RecordFilters{})
			if len(rows) != 1 || rows[0].StatusCode != 502 {
				t.Fatal(rows)
			}
		})
	}
}

func TestRecheckFallbackQuota(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		quota.SetBlockEnabled("p-fallback", true)
		quota.SetSnapshotForTest("p-fallback", &quota.Snapshot{Interval: quota.IntervalWindow{Enabled: true, UsedPercent: 100}})
		w.WriteHeader(400)
		io.WriteString(w, fixtureError)
	}))
	defer s.Close()
	defer quota.PurgeProvider("p-fallback")
	b := newFallbackUpstream(t, 200, fixtureOK)
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: s}, b, true)
	w := sendGatewayRequest(key, msgPath, aFixture)
	if w.Code != 400 || b.hits != 0 {
		t.Fatalf("http=%d backup=%d", w.Code, b.hits)
	}
}

func TestResponsesUsage(t *testing.T) {
	usage := map[string]any{"input_tokens": 100, "input_tokens_details": map[string]any{"cached_tokens": 70}, "output_tokens": 10}
	response := map[string]any{"model": "m", "usage": usage}
	event := map[string]any{"type": "response.completed", "response": response}
	s := extractStreamUsage(event, true)
	b, _ := json.Marshal(response)
	_, in, out, cache, _ := extractResponseUsage(b, true)
	if in != 30 || out != 10 || cache != 70 || s.inputTokens != in || s.outputTokens != out || s.cacheReadTokens != cache {
		t.Fatal(in, out, cache, s)
	}
}

func TestGatewayLargeImage(t *testing.T) {
	data := strings.Repeat("A", history.MaxStoredBody)
	body := strings.Replace(aFixture, pngFixture, data, 1)
	primary := imageUpstream(t, 400, fixtureError)
	backup := imageUpstream(t, 200, fixtureOK)
	_, key := setupFallbackEnv(t, &fallbackUpstream{server: primary.server}, &fallbackUpstream{server: backup.server}, true)
	t.Setenv("SWITCHAI_MAX_REQUEST_MIB", "1")
	if w := sendGatewayRequest(key, msgPath, body); w.Code != 413 {
		t.Fatal(w.Code)
	}
	if n, _ := primary.capture(); n != 0 {
		t.Fatal("large input sent despite request limit")
	}
	t.Setenv("SWITCHAI_MAX_REQUEST_MIB", "8")
	w := sendGatewayRequest(key, msgPath, body)
	n, req := backup.capture()
	if w.Code != 200 || n != 1 || !strings.Contains(req.body, data) {
		t.Fatal("image was truncated before reaching backup", w.Code, n)
	}
	rec := history.GetRecord(w.Header().Get("X-Request-Id"))
	if rec == nil || rec.RequestBody != history.OmittedBody || rec.RequestSize != int64(len(req.body)) {
		t.Fatal("history must store actual size and omit only the body")
	}
}

func BenchmarkGatewayImage(b *testing.B) {
	gin.SetMode(gin.TestMode)
	p := &config.Provider{BaseURL: "http://upstream.invalid", IsOpenAIFormat: true}
	for _, n := range []int{1 << 20, 4 << 20} {
		data := bytes.ReplaceAll([]byte(aFixture), []byte(pngFixture), bytes.Repeat([]byte("A"), n))
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", msgPath, nil)
		b.Run(fmt.Sprintf("MessagesToChat_%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				in, err := parseInput(data)
				if err != nil {
					b.Fatal(err)
				}
				c.Set("gateway.input", in)
				req, _, _, err := buildUpstreamRequest(c, data, p, "m", false, "test")
				if err != nil {
					b.Fatal(err)
				}
				req.Body.Close()
			}
		})
	}
}
