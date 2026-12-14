package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"switchai/appdata"
	"switchai/config"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestEditKeepsQuotaAndRedactsKey(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	cfg := config.GetConfig()
	if err := cfg.AddProvider(config.Provider{ID: "p", Name: "old", APIKey: "dummy", IsActive: true, QuotaBlockThreshold: 70}); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/providers/:id", updateProvider)
	req := httptest.NewRequest("PUT", "/providers/p", strings.NewReader(`{"name":"new","api_key":"","is_active":false,"model":"m"}`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	v := cfg.GetProviderByID("p")
	t.Logf("edit: HTTP=%d name=%s active=%v threshold=%d key_in_response=%v", w.Code, v.Name, v.IsActive, v.QuotaBlockThreshold, strings.Contains(w.Body.String(), "dummy"))
	if w.Code != 200 || v.Name != "new" || v.IsActive || v.QuotaBlockThreshold != 70 || strings.Contains(w.Body.String(), "dummy") {
		t.Fail()
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if cfg.GetProviderByID("p").QuotaBlockThreshold != 70 {
		t.Fail()
	}
}

func TestImageMappingAPI(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	cfg := config.GetConfig()
	if err := cfg.AddProvider(config.Provider{ID: "p", Name: "mock", IsActive: true, Model: "text;vision"}); err != nil {
		t.Fatal(err)
	}
	raw, err := cfg.GenerateServerKey()
	if err != nil {
		t.Fatal(err)
	}
	id, ok := cfg.ValidateServerKey(raw)
	if !ok {
		t.Fatal("missing key")
	}
	r := gin.New()
	r.POST("/keys/:id/mappings", addKeyMapping)
	r.PUT("/keys/:id/mappings/:mapping_id", updateKeyMapping)
	base := "/keys/" + id + "/mappings"
	save := func(method, path string, m config.ModelMapping, status int) {
		t.Helper()
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(method, path, strings.NewReader(string(data)))
		request.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, request)
		if w.Code != status {
			t.Fatalf("status=%d %s", w.Code, w.Body.String())
		}
	}
	m := config.ModelMapping{UserModel: "alias", ProviderID: "p", ProviderModel: "text", FallbackEnabled: true, FallbackOnImage: true, FallbackProviderID: "p", FallbackProviderModel: "text"}
	save("POST", base, m, 400)
	m.FallbackProviderModel = "vision"
	save("POST", base, m, 200)
	rows := cfg.LoadMappingsForKey(id)
	if len(rows) != 1 || !rows[0].FallbackOnImage {
		t.Fatal(rows)
	}
	m.FallbackEnabled = false
	save("PUT", base+"/"+rows[0].ID, m, 200)
	if cfg.LoadMappingsForKey(id)[0].FallbackOnImage {
		t.Fatal("disabling fallback must clear image routing")
	}
}
