package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"switchai/appdata"
	"switchai/config"
	"switchai/history"
)

func protocolAPI(t *testing.T) func(string, string, string) *httptest.ResponseRecorder {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.Shutdown)
	r := gin.New()
	registerTools(r.Group("/api"))
	r.POST("/api/providers", addProvider)
	r.PUT("/api/providers/:id", updateProvider)
	r.POST("/api/providers/:id/test", testProvider)
	r.POST("/api/providers/:id/reachability", probeProvider)
	r.POST("/api/providers/:id/fetch-models", fetchProviderModels)
	return func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
}

func TestProtocolManagement(t *testing.T) {
	call := protocolAPI(t)
	cfg := config.GetConfig()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		probe := string(body) == "{}"
		if probe && (r.Header.Get("Authorization") != "" || r.Header.Get("X-Goog-Api-Key") != "" || r.Header.Get("X-Api-Key") != "") {
			t.Error("probe sent credentials")
		}
		switch r.URL.Path {
		case "/v1beta/models/g:generateContent":
			if !probe && (!strings.Contains(string(body), "contents") || r.Header.Get("X-Goog-Api-Key") != "local" || r.Header.Get("Authorization") != "") {
				t.Error("bad Gemini test request")
			}
			io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"gem-test"}]}}]}`)
		case "/v1beta/models":
			if r.Header.Get("X-Goog-Api-Key") != "local" {
				t.Error("missing Google header")
			}
			io.WriteString(w, `{"models":[{"name":"models/g","supportedGenerationMethods":["generateContent"]},{"name":"models/e","supportedGenerationMethods":["embedContent"]}]}`)
		case "/v1/responses":
			if !probe && (!strings.Contains(string(body), "input") || r.Header.Get("Authorization") != "Bearer local") {
				t.Error("invalid Responses test request")
			}
			io.WriteString(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"resp-test"}]}]}`)
		default:
			t.Errorf("wrong endpoint: %s", r.URL.Path)
		}
	}))
	defer upstream.Close()
	if err := cfg.AddProvider(config.Provider{ID: "new", Name: "new", Model: "g;f", BaseURL: upstream.URL, APIKey: "local", IsActive: true, QuotaBlockThreshold: 79}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"gemini": "gem-test", "responses": "resp-test"} {
		w := call("PUT", "providers/new", fmt.Sprintf(`{"upstream_protocol":%q,"capabilities":{"text_only":true}}`, name))
		if w.Code != 200 || strings.Contains(w.Body.String(), "local") {
			t.Fatal(w.Code)
		}
		w = call("PUT", "providers/new", `{"name":"changed","api_key":""}`)
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
		p := cfg.GetProviderByID("new")
		if p.UpstreamProtocol != name || !p.Capabilities.TextOnly || p.QuotaBlockThreshold != 79 || p.APIKey != "local" {
			t.Error("protocol, capabilities or settings lost")
		}
		call("POST", "providers/new/reachability", "")
		if w = call("POST", "providers/new/test", "{}"); !strings.Contains(w.Body.String(), want) {
			t.Error(w.Body)
		}
		if name == "gemini" {
			if resp := call("POST", "providers/new/fetch-models", "{}"); !strings.Contains(resp.Body.String(), `"models":"g"`) {
				t.Error(resp.Body)
			}
		}
	}
	if hits.Load() != 5 {
		t.Error("missing probe or test request")
	}
	if w := call("PUT", "providers/new", `{"upstream_protocol":"typo"}`); w.Code != 400 {
		t.Error(w.Code)
	}
	if w := call("POST", "providers", `{"upstream_protocol":"typo"}`); w.Code != 400 {
		t.Error(w.Code)
	}
}

func TestProtocolTemplateCompatibility(t *testing.T) {
	call := protocolAPI(t)
	for _, proto := range []string{"chat", "responses", "messages", "gemini"} {
		payload := fmt.Sprintf(`{"version":1,"providers":[{"name":%q,"model":"m","base_url":"https://example.test","protocol":%q,"upstream_protocol":%q,"capabilities":{"no_tools":true}}]}`, proto, proto, proto)
		if w := call("POST", "provider-templates/import", payload); w.Code != 200 {
			t.Error(proto, w.Body)
		}
	}
	if w := call("POST", "provider-templates/import", `{"version":1,"providers":[{"name":"old","model":"m","base_url":"https://old.test","protocol":"responses"}]}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	var file map[string]any
	json.Unmarshal(call("GET", "provider-templates", "").Body.Bytes(), &file)
	ps := config.GetConfig().ProvidersSnapshot()
	if len(ps) != 5 || len(file["providers"].([]any)) != 5 {
		t.Fatal("import incomplete")
	}
	for i, p := range ps {
		m := file["providers"].([]any)[i].(map[string]any)
		if i == 4 {
			if p.UpstreamProtocol != "" || !p.IsOpenAIFormat || p.PreferredAPI != "responses" {
				t.Fatal("legacy template changed routing")
			}
		} else if p.UpstreamProtocol != p.Name || !p.Capabilities.NoTools || m["upstream_protocol"] != p.Name || p.IsActive {
			t.Error(p.Name)
		}
	}
}

func TestClientPreviewReadOnly(t *testing.T) {
	call := protocolAPI(t)
	if err := history.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(history.Shutdown)
	cfg := config.GetConfig()
	key, err := cfg.GenerateServerKey()
	if err != nil {
		t.Fatal(err)
	}
	id, _ := cfg.ValidateServerKey(key)
	for _, p := range []config.Provider{{ID: "p", Name: "Main", IsActive: true, Model: "m", APIKey: "secret-provider", BaseURL: "https://private.test"}, {ID: "b", Name: "Bridge", IsActive: true, Model: "v", UpstreamProtocol: "chat"}} {
		if err := cfg.AddProvider(p); err != nil {
			t.Fatal(err)
		}
	}
	_, err = cfg.AddMapping(id, config.ModelMapping{UserModel: "alias", ProviderID: "p", ProviderModel: "m", FallbackEnabled: true, FallbackProviderID: "b", FallbackProviderModel: "v"})
	if err != nil {
		t.Fatal(err)
	}
	history.AddRecord(history.RequestRecord{ID: "req", KeyID: id, UserModel: "alias", Path: "/v1/responses", StatusCode: 200, Timestamp: time.Now(), RequestHeaders: http.Header{"User-Agent": {"codex_cli_rs/1.2.3"}}, RequestBody: "secret-body", Route: []history.RouteStep{{Attempt: 1, Target: 0, Reason: "http_429"}, {Attempt: 1, Target: 1, Reason: "success"}}})
	history.AddRecord(history.RequestRecord{ID: "exec", KeyID: id, UserModel: "alias", Path: "/v1/responses", StatusCode: 200, Timestamp: time.Now().Add(time.Minute), RequestHeaders: http.Header{"User-Agent": {"codex_exec/0.177.3"}}})
	path := "server-keys/" + id + "/client-preview?model=alias&client="
	w := call("GET", path+"codex", "")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	s := w.Body.String()
	for _, v := range []string{key, "secret-provider", "secret-body", "private.test"} {
		if strings.Contains(s, v) {
			t.Fatal("secret in preview")
		}
	}
	for _, v := range []string{"1.2.3", "0.177.3", "Codex Exec", "/v1/responses", "Bridge", `"switches":1`} {
		if !strings.Contains(s, v) {
			t.Error(s)
		}
	}
	var preview struct {
		Routes []struct {
			Protocol   string
			Compatible bool
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil || len(preview.Routes) != 2 ||
		preview.Routes[0].Protocol != "messages" || !preview.Routes[0].Compatible ||
		preview.Routes[1].Protocol != "chat" || !preview.Routes[1].Compatible {
		t.Fatalf("Codex should support legacy Messages and fixed Chat: %+v", preview.Routes)
	}
	if w = call("GET", path+"claude", ""); w.Code != 200 || strings.Contains(w.Body.String(), "1.2.3") {
		t.Error("mixes clients")
	}
	if w = call("GET", strings.Replace(path, "alias", "absent", 1)+"claude", ""); w.Code != 404 {
		t.Error("unexpected mapping")
	}
	if _, n := history.GetRecordsSummary(1, 10, history.RecordFilters{}); n != 2 {
		t.Error("preview sent a request")
	}
}
