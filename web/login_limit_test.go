package web

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"switchai/appdata"
	"switchai/config"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
)

const testTOTPSecret = "JBSWY3DPEHPK3PXP"

func loginServer(t *testing.T, enabled bool, trusted string) *gin.Engine {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("SWITCHAI_TRUSTED_PROXIES", trusted)
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.Shutdown)
	cfg := config.GetConfig()
	if err := cfg.SetTOTPSecret(testTOTPSecret); err != nil {
		t.Fatal(err)
	}
	if enabled {
		if err := cfg.EnableTOTP(); err != nil {
			t.Fatal(err)
		}
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterRoutes(r)
	return r
}

func attemptCode(r http.Handler, path, peer, forwarded, code string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(fmt.Sprintf(`{"code":%q}`, code)))
	req.RemoteAddr = peer
	req.Header.Set("Content-Type", "application/json")
	if forwarded != "" {
		req.Header.Set("X-Forwarded-For", forwarded)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func goodCode(t *testing.T) string {
	t.Helper()
	code, err := totp.GenerateCode(testTOTPSecret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func expectWrongCode(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != 401 || w.Body.String() != `{"error":"验证码错误"}` || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Retry-After") != "" {
		t.Fatalf("want original wrong-code response without a session, got %d %s", w.Code, w.Body.String())
	}
}

func TestLoginIPLockout(t *testing.T) {
	r := loginServer(t, true, "")
	for n := 0; n < 5; n++ {
		path := "/api/login"
		if n%2 == 1 {
			path = "/api/totp/verify"
		}
		expectWrongCode(t, attemptCode(r, path, fmt.Sprintf("192.0.2.1:%d", 7000+n), fmt.Sprintf("192.0.2.%d", 20+n), "wrong!"))
	}
	config.Shutdown()
	if err := config.Init(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/login", "/api/totp/verify"} {
		expectWrongCode(t, attemptCode(r, path, "[::ffff:192.0.2.1]:4012", "192.0.2.44", goodCode(t)))
	}
	if len(config.GetConfig().GetSessionTokens()) != 0 {
		t.Fatal("locked IP created a session")
	}
	if w := attemptCode(r, "/api/login", "192.0.2.2:4100", "", goodCode(t)); w.Code != 200 || w.Header().Get("Set-Cookie") == "" {
		t.Fatal("other IP cannot log in")
	}
}

func TestLoginExpiryAndReset(t *testing.T) {
	r := loginServer(t, true, "")
	try := func(code string) *httptest.ResponseRecorder {
		return attemptCode(r, "/api/login", "192.0.2.8:1234", "", code)
	}
	for range 4 {
		expectWrongCode(t, try("wrong!"))
	}
	if try(goodCode(t)).Code != 200 {
		t.Fatal("blocked early")
	}
	for range 4 {
		expectWrongCode(t, try("wrong!"))
	}
	if try(goodCode(t)).Code != 200 {
		t.Fatal("success did not reset failures")
	}
	start := time.Now()
	for range 5 {
		expectWrongCode(t, try("wrong!"))
	}
	expectWrongCode(t, try(goodCode(t)))
	store, err := sql.Open("sqlite", filepath.Join(appdata.GetDataDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	readExpiry := func() int64 {
		var expires int64
		if err := store.QueryRow("SELECT expires_at FROM login_attempts WHERE ip='192.0.2.8'").Scan(&expires); err != nil {
			t.Fatal(err)
		}
		return expires
	}
	until := readExpiry()
	if until < start.Add(30*time.Minute).UnixMilli() || until > time.Now().Add(30*time.Minute).UnixMilli() {
		t.Fatal("wrong lock duration")
	}
	if _, err = store.Exec("UPDATE login_attempts SET expires_at=? WHERE ip='192.0.2.8'", until-60000); err != nil {
		t.Fatal(err)
	}
	expectWrongCode(t, try(goodCode(t)))
	if readExpiry() != until-60000 {
		t.Fatal("a blocked attempt extended the ban")
	}
	if _, err = store.Exec("UPDATE login_attempts SET expires_at=0 WHERE ip='192.0.2.8'"); err != nil {
		t.Fatal(err)
	}
	if try(goodCode(t)).Code != 200 {
		t.Fatal("lock not cleared after expiry")
	}
}

func TestLoginConcurrentBinding(t *testing.T) {
	r := loginServer(t, false, "")
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			w := attemptCode(r, "/api/totp/verify", "[2001:db8::22]:1200", "", "wrong!")
			if w.Code != 401 {
				t.Errorf("unexpected status %d", w.Code)
			}
		})
	}
	wg.Wait()
	expectWrongCode(t, attemptCode(r, "/api/totp/verify", "[2001:db8::22]:2100", "", goodCode(t)))
	if config.GetConfig().IsTOTPEnabled() {
		t.Fatal("locked user enabled TOTP")
	}
	if w := attemptCode(r, "/api/totp/verify", "[2001:db8::23]:1200", "", goodCode(t)); w.Code != 200 {
		t.Fatal(w.Code)
	}
}

func TestLoginTrustedProxy(t *testing.T) {
	r := loginServer(t, true, "192.0.2.200/32")
	for range 5 {
		expectWrongCode(t, attemptCode(r, "/api/login", "192.0.2.200:50", "203.0.113.7", "wrong!"))
	}
	expectWrongCode(t, attemptCode(r, "/api/login", "192.0.2.200:51", "203.0.113.7", goodCode(t)))
	if w := attemptCode(r, "/api/login", "192.0.2.200:51", "203.0.113.8", goodCode(t)); w.Code != 200 {
		t.Fatal("proxy clients should not share a ban")
	}
}

func TestBindingReturnsLocalQRCode(t *testing.T) {
	r := loginServer(t, false, "")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/api/totp/setup", nil))
	var payload map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &payload) != nil || payload["secret"] != testTOTPSecret {
		t.Fatal("invalid setup response")
	}
	encoded, ok := strings.CutPrefix(payload["qr_data_url"], "data:image/png;base64,")
	if !ok {
		t.Fatal("missing embedded QR")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = png.Decode(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("binding secret can be cached")
	}
}
