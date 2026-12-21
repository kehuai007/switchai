package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"switchai/appdata"
	"switchai/config"
	"switchai/proxy"

	"github.com/gin-gonic/gin"
)

func TestProbeProvider(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	router := gin.New()
	router.POST("/providers/:id/reachability", probeProvider)
	probe := func(id string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/providers/"+id+"/reachability", nil)
		req.Header.Set("Cookie", "session=test")
		req.Header.Set("Authorization", "Bearer local-secret")
		req.Header.Set("X-Api-Key", "local-secret")
		router.ServeHTTP(rr, req)
		return rr
	}
	for _, tc := range []struct {
		id, base, path string
		openAI         bool
		status         int
	}{
		{"openai", "/", "/v1/chat/completions", true, 401},
		{"anthropic", "/anthropic", "/anthropic/v1/messages", false, 400},
		{"bridge", "/custom/v1//", "/custom/v1/chat/completions", true, 404},
		{"endpoint", "/bridge/v1/messages", "/bridge/v1/messages", false, 422},
		{"redirect", "/v1/", "/v1/messages", false, 307},
		{"encoded", "/prefix%2Fid", "/prefix%2Fid/v1/chat/completions", true, 200},
	} {
		t.Run(tc.id, func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.Method != "POST" || r.RequestURI != tc.path {
					t.Errorf("got %s %s, want POST %s", r.Method, r.RequestURI, tc.path)
				}
				for _, key := range []string{"Authorization", "X-Api-Key", "Cookie", "Proxy-Authorization"} {
					if len(r.Header.Values(key)) > 0 {
						t.Errorf("unexpected %s", key)
					}
				}
				wantVersion := "2023-06-01"
				if tc.openAI {
					wantVersion = ""
				}
				if r.Header.Get("Anthropic-Version") != wantVersion || r.Header.Get("Content-Type") != "application/json" {
					t.Error("wrong protocol headers")
				}
				if body, err := io.ReadAll(r.Body); err != nil || string(body) != "{}" {
					t.Error("expected empty JSON object")
				}
				w.Header().Set("Location", "/other")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "upstream-private")
			}))
			defer server.Close()
			endpoint := strings.Replace(server.URL, "http://", "http://user:pass@", 1) + tc.base + "?key=secret#section"
			if err := config.GetConfig().AddProvider(config.Provider{ID: tc.id, BaseURL: endpoint, APIKey: "local-secret", Model: "unused", IsOpenAIFormat: tc.openAI, IsActive: true}); err != nil {
				t.Fatal(err)
			}
			before := proxy.HealthSnapshot()
			result := probe(tc.id)
			var v struct {
				Reachable bool
				Status    int
				Path      string
			}
			if err := json.Unmarshal(result.Body.Bytes(), &v); err != nil || result.Code != 200 || !v.Reachable || v.Status != tc.status || v.Path != tc.path || hits.Load() != 1 {
				t.Errorf("unexpected result %v, requests %d, error %v", v, hits.Load(), err)
			}
			if strings.Contains(result.Body.String(), "secret") || strings.Contains(result.Body.String(), "upstream-private") {
				t.Error("probe leaked sensitive data")
			}
			if !reflect.DeepEqual(before, proxy.HealthSnapshot()) {
				t.Error("probe altered health")
			}
			if config.GetConfig().GetProviderByID(tc.id).BaseURL != endpoint {
				t.Error("probe changed saved provider")
			}
		})
	}
	if probe("missing").Code != 404 {
		t.Error("missing provider")
	}
	if err := config.GetConfig().AddProvider(config.Provider{ID: "bad", BaseURL: "file:///invalid"}); err != nil {
		t.Fatal(err)
	}
	if probe("bad").Code != 400 {
		t.Error("invalid scheme")
	}
}
