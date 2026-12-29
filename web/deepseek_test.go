package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"switchai/appdata"
	"switchai/config"
	"switchai/quota"
)

func TestDeepSeekSettingsAndRefresh(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	const id = "balance-ui"
	defer quota.PurgeProvider(id)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "/user/balance" || r.Header.Get("Authorization") != "Bearer private" {
			t.Error("wrong request")
		}
		if calls.Add(1) == 2 {
			http.Error(w, "private", 401)
			return
		}
		io.WriteString(w, `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"1.09","granted_balance":"0.09","topped_up_balance":"1.00"}]}`)
	}))
	defer server.Close()
	cfg := config.GetConfig()
	if err := cfg.AddProvider(config.Provider{ID: id, Name: "DS", BaseURL: server.URL + "/v1", APIKey: "private", IsActive: true, QuotaBlockThreshold: 74}); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	api := r.Group("/api")
	registerTools(api)
	api.GET("/providers", getProviders)
	api.PUT("/providers/:id", updateProvider)
	call := func(method, path, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/providers"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != status || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("%s: HTTP %d, expected %d or leaked key", path, w.Code, status)
		}
		return w.Body.String()
	}
	const path = "/" + id + "/quota-source"
	const refresh = "/" + id + "/balance/refresh"
	call("POST", refresh, "", 400)
	for _, v := range []string{`{"deepseek":{"currency":"JPY","threshold_cents":100}}`, `{"deepseek":{"currency":"CNY","threshold_cents":-1}}`,
		`{"deepseek":{"currency":"CNY","threshold_cents":1.5}}`, `{"deepseek":{"currency":"CNY"}}`, `{"path":"/api/v1/key","deepseek":{"currency":"CNY","threshold_cents":100}}`} {
		call("PUT", path, v, 400)
	}
	call("PUT", path, `{"deepseek":{"currency":"USD","threshold_cents":110,"block_enabled":true}}`, 200)
	call("PUT", "/"+id, `{"name":"new","api_key":""}`, 200)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	p := cfg.GetProviderByID(id)
	if p.DeepSeek.Currency != "USD" || p.DeepSeek.ThresholdCents != 110 || !p.DeepSeek.BlockEnabled || p.QuotaBlockThreshold != 74 || p.QuotaPath != "" {
		t.Fatal("lost settings")
	}
	call("POST", refresh, "", 200)
	if got := call("GET", "", "", 200); !strings.Contains(got, `"total_balance":"1.09"`) || !strings.Contains(got, `"quota_enabled":true`) || !strings.Contains(got, `"refresh_seconds":60`) || !strings.Contains(got, `"last_success_at":`) {
		t.Fatal(got)
	}
	if b, _ := quota.BalanceBlocked(p); !b {
		t.Fatal("not blocked")
	}
	call("POST", refresh, "", 502)
	if got := call("GET", "", "", 200); !strings.Contains(got, `"refresh_seconds":60`) || !strings.Contains(got, `"last_error_at":`) || strings.Contains(got, `"total_balance"`) {
		t.Fatal("Failed query must include its timestamp and retry interval, without an old balance")
	}
	if b, _ := quota.BalanceBlocked(p); b {
		t.Fatal("stale block")
	}
	call("PUT", path, `{"path":"/api/v1/key"}`, 200)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if p := cfg.GetProviderByID(id); p.DeepSeek.Currency != "" || p.QuotaPath != "/api/v1/key" || p.QuotaBlockThreshold != 74 {
		t.Fatal("switch to legacy bridge failed")
	}
	call("PUT", path, `{"deepseek":{"currency":"CNY","threshold_cents":0}}`, 200)
	call("PUT", "/"+id, `{"base_url":"https://other.invalid"}`, 200)
	if p := cfg.GetProviderByID(id); p.DeepSeek.Currency != "" || p.QuotaPath != "" {
		t.Fatal("changed base retained opt in")
	}
	call("POST", refresh, "", 400)
	if calls.Load() != 2 {
		t.Fatal("unexpected request count", calls.Load())
	}
}
