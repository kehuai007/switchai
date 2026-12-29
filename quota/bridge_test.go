package quota

import (
	"io"
	"net/http"
	"net/http/httptest"
	"switchai/appdata"
	"switchai/config"
	"sync/atomic"
	"testing"
	"time"
)

func TestBridgeQuota(t *testing.T) {
	for _, path := range []string{"//example.org/api", "http://example.org", "/a?token=1", "/a#b", "/../test", "/bad%2fexample", "/x\\y", "/"} {
		if _, err := BridgeURL("https://example.invalid", path); err == nil {
			t.Error(path)
		}
	}
	for _, tc := range []struct {
		name, body   string
		status       int
		valid, block bool
	}{
		{"valid", `{"data":{"limit":100,"limit_remaining":1.5,"limit_reset":"weekly","usage":999}}`, 200, true, true},
		{"usage", `{"data":{"limit":10,"usage":2.5}}`, 200, true, false},
		{"unlimited", `{"data":{"limit":null,"usage":51}}`, 200, true, false},
		{"expired", `{"data":{"limit":100,"limit_remaining":0,"expires_at":"2000-01-01T00:00:00Z"}}`, 200, false, false},
		{"absent", `{"data":{"limit":100}}`, 200, false, false},
		{"missing", `{"data":{}}`, 200, false, false},
		{"error", `{"error":"denied"}`, 401, false, false},
		{"redirect", `{}`, 302, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "bridge"
			defer PurgeProvider(id)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != "/api/v1/key" || r.Header.Get("Authorization") != "Bearer mock" || r.Method != "GET" {
					t.Error("incorrect request")
				}
				w.Header().Set("Location", "/other")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			SetBlockEnabled(id, true)
			setSnapshot(id, &Snapshot{ProviderID: id, Interval: IntervalWindow{Enabled: true, UsedPercent: 100, LastSuccessAt: time.Now()}})
			v, err := pollBridge(id, "mock", srv.URL+"/v1/?secret=bad", "/api/v1/key")
			if tc.valid != (err == nil) {
				t.Fatal(err)
			}
			if err != nil {
				markError(id, err.Error())
			} else {
				setSnapshot(id, v)
			}
			if blocked, _ := IsBlocked(id, 95); blocked != tc.block {
				t.Fatalf("false gate: %v %+v", blocked, v)
			}
			if tc.block {
				if v.Interval.UsedPercent != 98.5 || v.Weekly.Enabled || v.Interval.LastSuccessAt.IsZero() {
					t.Fatal(v)
				}
				stale := *v
				stale.Interval.LastSuccessAt = time.Now().Add(-2 * time.Minute)
				setSnapshot(id, &stale)
				if blocked, _ := IsBlocked(id, 95); blocked {
					t.Fatal("stale balance changed route")
				}
			}
		})
	}
}

func TestBridgePollingRequiresOptInAndFailsOpen(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	defer config.Shutdown()
	_, clean := setupTestDB(t)
	defer clean()
	id := "bridge-quota"
	defer PurgeProvider(id)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bridge/api/v1/key" || r.Header.Get("Authorization") != "Bearer local-test" {
			t.Error("wrong bridge target")
		}
		if calls.Add(1) == 2 {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, `{"data":{"limit":80,"limit_remaining":0.5}}`)
	}))
	defer server.Close()
	cfg := config.GetConfig()
	if err := cfg.AddProvider(config.Provider{ID: id, BaseURL: server.URL + "/v1", APIKey: "local-test", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	pollOnce()
	if calls.Load() != 0 {
		t.Fatal("contacted unconfigured bridge")
	}
	if _, err := cfg.EditProvider(id, func(p *config.Provider) { p.QuotaPath = "/bridge/api/v1/key" }); err != nil {
		t.Fatal(err)
	}
	pollOnce()
	if blocked, _ := IsBlocked(id, 99); blocked {
		t.Fatal("blocker not opted in")
	}
	SetBlockEnabled(id, true)
	if blocked, info := IsBlocked(id, 99); !blocked || info.Window != "bridge" {
		t.Fatal(info)
	}
	pollOnce()
	if blocked, _ := IsBlocked(id, 99); blocked {
		t.Fatal("stale quota after failed lookup")
	}
	pollOnce()
	if blocked, _ := IsBlocked(id, 99); !blocked {
		t.Fatal("failed to recover")
	}
}
