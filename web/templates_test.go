package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"switchai/appdata"
	"switchai/config"
)

func TestTemplateRoundTripPreview(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	cfg := config.GetConfig()
	if err := cfg.AddProvider(config.Provider{ID: "a", Name: "existing", Model: "model", IsActive: true, APIKey: "sensitive", BaseURL: "https://user:password@example.test/bridge?token=hidden"}); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	registerTools(router.Group("/api"))
	call := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		return w
	}
	out := call("GET", "provider-templates", "").Body.String()
	for _, s := range []string{"sensitive", "password", "hidden", "api_key", "is_active"} {
		if strings.Contains(out, s) {
			t.Fatal("unsafe export", s)
		}
	}
	if !strings.Contains(out, "example.test/bridge") {
		t.Fatal(out)
	}
	preview := call("POST", "provider-templates/preview", out)
	if preview.Code != 200 || !strings.Contains(preview.Body.String(), `"conflict":true`) {
		t.Fatal(preview.Body)
	}
	var data templateFile
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatal(err)
	}
	data.Providers[0].Name = "second"
	data.Providers[0].Protocol = "responses"
	data.Providers[0].BaseURL = "https://another.test/v1"
	raw, _ := json.Marshal(data)
	body := string(raw)
	if call("POST", "provider-templates/preview", body).Code != 200 || len(cfg.ProvidersSnapshot()) != 1 {
		t.Fatal("preview saved data")
	}
	if call("POST", "provider-templates/import", body).Code != 200 {
		t.Fatal("import failed")
	}
	if call("POST", "provider-templates/import", body).Code != 409 {
		t.Fatal("overwrote existing provider")
	}
	if call("POST", "provider-templates/import", strings.Replace(body, "{", `{"api_key":"secret",`, 1)).Code != 400 {
		t.Fatal("credential-bearing file accepted")
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	p := cfg.ProvidersSnapshot()
	if len(p) != 2 || !p[1].IsOpenAIFormat || p[1].IsActive || p[1].APIKey != "" || p[0].APIKey != "sensitive" {
		t.Fatal("invalid import state")
	}
	if !strings.Contains(call("GET", "provider-templates", "").Body.String(), "responses") {
		t.Fatal("protocol lost")
	}
	if call("PUT", "providers/a/quota-source", `{"path":"//other.invalid/key"}`).Code != 400 {
		t.Fatal("unsafe origin")
	}
	if call("PUT", "providers/a/quota-source", `{"path":"/api/v1/key"}`).Code != 200 {
		t.Fatal("quota save failed")
	}
	if err := cfg.Load(); err != nil || cfg.GetProviderByID("a").QuotaPath != "/api/v1/key" {
		t.Fatal("quota path not persisted", err)
	}
}
