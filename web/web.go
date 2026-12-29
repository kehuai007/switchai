package web

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"switchai/config"
	"switchai/history"
	"switchai/proxy"
	"switchai/quota"
	"switchai/stats"
	"switchai/update"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

var (
	loginCookie = "switchai_auth"
)

// validWindows is the whitelist of accepted `window` query values for
// /providers/:id/quota-history. Anything else returns 400.
var validWindows = map[string]bool{"interval": true, "weekly": true}

// validRanges is the whitelist of accepted `range` query values for
// /providers/:id/quota-history and /providers/:id/token-history.
var validRanges = map[string]bool{"5h": true, "1h": true, "7d": true, "24h": true}

// rangeToSeconds converts a whitelisted range string to a duration in
// seconds. Callers MUST validate against validRanges first; unmapped
// values return 0 (handler should reject before calling).
func rangeToSeconds(r string) int64 {
	switch r {
	case "5h":
		return 5 * 3600
	case "1h":
		return 3600
	case "7d":
		return 7 * 24 * 3600
	case "24h":
		return 24 * 3600
	}
	return 0
}

// 生成随机字符串
func generateRandomString(length int) string {
	bytes := make([]byte, length)
	rand.Read(bytes)
	return hex.EncodeToString(bytes)[:length]
}

//go:embed static/*
var staticFiles embed.FS

func RegisterRoutes(r *gin.Engine) {
	// Only use forwarding headers from explicitly configured reverse proxies.
	var trusted []string
	for _, entry := range strings.Split(os.Getenv("SWITCHAI_TRUSTED_PROXIES"), ",") {
		if address := strings.TrimSpace(entry); address != "" {
			trusted = append(trusted, address)
		}
	}
	if err := r.SetTrustedProxies(trusted); err != nil {
		_ = r.SetTrustedProxies(nil)
		log.Print("Invalid SWITCHAI_TRUSTED_PROXIES; using direct peer addresses")
	}

	// Serve embedded static files
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatal(err)
	}

	r.GET("/", func(c *gin.Context) {
		data, _ := staticFiles.ReadFile("static/index.html")
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	})

	r.GET("/index.html", func(c *gin.Context) {
		data, _ := staticFiles.ReadFile("static/index.html")
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	})

	r.GET("/log.html", func(c *gin.Context) {
		data, _ := staticFiles.ReadFile("static/log.html")
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	})

	r.GET("/stats.html", func(c *gin.Context) {
		data, _ := staticFiles.ReadFile("static/stats.html")
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	})

	// Fallback for other static files if needed
	r.StaticFS("/static", http.FS(staticFS))

	// 登录 API (不需要认证)
	r.POST("/api/login", login)
	r.POST("/api/logout", logout)
	// 版本信息（不需要认证；前端版本徽标动态读取，避免发布时手改 HTML）
	r.GET("/api/version", getVersion)

	// 需要认证的 API 路由组
	api := r.Group("/api")
	api.Use(authMiddleware())
	registerTools(api)
	{
		// 服务器密钥管理
		api.GET("/server-keys", getServerKeys)
		api.POST("/server-keys", addServerKey)
		api.PUT("/server-keys/:id", updateServerKey)
		api.DELETE("/server-keys/:id", deleteServerKey)
		api.POST("/server-keys/generate", generateServerKey)
		api.GET("/server-keys/:id/stats", getServerKeyStats)
		api.GET("/server-keys/:id/today-stats", getKeyTodayStats)
		api.POST("/server-keys/:id/test", testServerKey)
		api.GET("/server-keys/:id/mappings", getKeyMappings)
		api.POST("/server-keys/:id/mappings", addKeyMapping)
		api.PUT("/server-keys/:id/mappings/:mapping_id", updateKeyMapping)
		api.DELETE("/server-keys/:id/mappings/:mapping_id", deleteKeyMapping)

		// 提供商管理
		api.GET("/providers", getProviders)
		api.GET("/providers/health", func(c *gin.Context) { c.JSON(http.StatusOK, proxy.HealthSnapshot()) })
		api.POST("/providers/:id/reachability", probeProvider)
		api.POST("/providers", addProvider)
		api.PUT("/providers/:id", updateProvider)
		api.DELETE("/providers/:id", deleteProvider)
		api.POST("/providers/:id/activate", activateProvider)
		api.POST("/providers/:id/test", testProvider)
		api.POST("/providers/fetch-models", fetchModelsByCredentials)
		api.POST("/providers/:id/fetch-models", fetchProviderModels)
		api.PUT("/providers/:id/quota-block-enabled", setQuotaBlockEnabled)
		api.PUT("/providers/:id/quota-block-threshold", setQuotaBlockThreshold)
		api.GET("/providers/:id/quota-history", getQuotaHistory)
		api.GET("/providers/:id/token-history", getTokenHistory)

		// 统计信息
		api.GET("/stats", getStats)
		api.GET("/stats/daily", getDailyStats)
		api.GET("/stats/models", getModelStats)
		api.POST("/stats/reset", resetStats)
		api.POST("/stats/reset/:provider_id", resetProviderStats)

		// 请求历史
		api.GET("/history", getHistory)
		api.GET("/history-filter-options", getHistoryFilterOptions)
		api.GET("/history/:id", getHistoryDetail)

		// WebSocket
		api.GET("/ws", handleWebSocket)
		api.GET("/ws/history", handleHistoryWebSocket)
		api.GET("/ws/config", handleConfigWebSocket)
	}

	// 2FA 相关 API（不需要认证）
	r.POST("/api/totp/setup", totpSetup)
	r.POST("/api/totp/verify", totpVerify)
	r.GET("/api/totp/status", totpStatus)
}

// authMiddleware 认证中间件，检查登录 cookie
func authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// skip 模式下跳过认证
		if config.IsSkipAuth() {
			c.Next()
			return
		}

		cookieToken, err := c.Cookie(loginCookie)
		if err != nil || cookieToken == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "未登录，请先登录"})
			c.Abort()
			return
		}

		cfg := config.GetConfig()

		// 验证 session token（多端登录支持）
		if !cfg.ValidateSessionToken(cookieToken) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "会话无效，请重新登录"})
			c.Abort()
			return
		}

		c.Next()
	}
}

// 生成会话 token
func generateSessionToken() string {
	return generateRandomString(32)
}

// Both login and first-time binding can create a session. Keep the
// status, payload and headers identical for incorrect and locked attempts.
func checkLoginCode(c *gin.Context, code string) bool {
	ip, err := netip.ParseAddr(c.ClientIP())
	if err == nil {
		var valid bool
		valid, err = config.GetConfig().VerifyLoginCode(ip.Unmap().String(), code)
		if err == nil && valid {
			return true
		}
	}
	if err != nil {
		log.Printf("Login verification unavailable: %v", err)
	}
	c.JSON(http.StatusUnauthorized, gin.H{"error": "验证码错误"})
	return false
}

// login 处理登录（首次访问显示2FA设置，之后验证2FA）
func login(c *gin.Context) {
	var req struct {
		Code string `json:"code"` // 2FA 验证码
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供验证码"})
		return
	}

	cfg := config.GetConfig()

	// 检查是否已设置 TOTP
	if !cfg.IsTOTPEnabled() {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请先设置2FA"})
		return
	}

	// 验证 TOTP 验证码
	if !checkLoginCode(c, req.Code) {
		return
	}

	// 验证成功，生成会话 token 并添加到列表（支持多端登录）
	sessionToken := generateSessionToken()
	if err := cfg.AddSessionToken(sessionToken); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存会话失败"})
		return
	}
	c.SetCookie(loginCookie, sessionToken, 0, "/", "", false, true) // 永不过期
	c.JSON(http.StatusOK, gin.H{"message": "登录成功"})
}

// totpSetup 首次设置 TOTP（生成密钥和二维码）
func totpSetup(c *gin.Context) {
	cfg := config.GetConfig()

	// 如果已经启用，不允许重新设置
	if cfg.IsTOTPEnabled() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "2FA已启用，如需重置请删除配置文件"})
		return
	}

	// 生成新的 TOTP 密钥
	secret := cfg.GetTOTPSecret()
	if secret == "" {
		// 生成随机密钥
		key, err := totp.Generate(totp.GenerateOpts{
			Issuer:      "SwitchAI",
			AccountName: "admin",
			Period:      30,
			SecretSize:  20,
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "生成2FA密钥失败"})
			return
		}
		secret = key.Secret()
		if err := cfg.SetTOTPSecret(secret); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "保存2FA密钥失败"})
			return
		}
	}

	// 生成二维码 URL
	otpURL := fmt.Sprintf("otpauth://totp/SwitchAI:admin?secret=%s&issuer=SwitchAI&period=30", secret)

	// Render the enrollment secret locally. Never send it to a QR service.
	key, err := otp.NewKeyFromURL(otpURL)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成二维码失败"})
		return
	}
	img, err := key.Image(360, 360)
	var imageData bytes.Buffer
	if err != nil || png.Encode(&imageData, img) != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成二维码失败"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"secret": secret, "otpauth": otpURL,
		"qr_data_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(imageData.Bytes()),
	})
}

// logout 处理退出登录（只清除当前 token，不影响其他设备）
func logout(c *gin.Context) {
	cookieToken, _ := c.Cookie(loginCookie)
	if cookieToken != "" {
		config.GetConfig().RemoveSessionToken(cookieToken)
	}
	c.SetCookie(loginCookie, "", -1, "/", "", false, true)
	c.JSON(http.StatusOK, gin.H{"message": "已退出登录"})
}

// getVersion 返回当前进程版本与 commit（构建时 -ldflags 注入）。
// 前端版本徽标通过它动态展示，避免每次发布手改静态 HTML。
func getVersion(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"version": update.CurrentVersion.String(),
		"commit":  update.CurrentCommit,
	})
}

// totpVerify 验证 TOTP 验证码（绑定时使用）
func totpVerify(c *gin.Context) {
	var req struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供验证码"})
		return
	}

	cfg := config.GetConfig()
	secret := cfg.GetTOTPSecret()

	if secret == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先设置2FA"})
		return
	}

	// 验证验证码
	if !checkLoginCode(c, req.Code) {
		return
	}

	// 验证成功，启用 TOTP
	if err := cfg.EnableTOTP(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "启用2FA失败"})
		return
	}

	// 生成会话 token 并添加到列表
	sessionToken := generateSessionToken()
	if err := cfg.AddSessionToken(sessionToken); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存会话失败"})
		return
	}
	c.SetCookie(loginCookie, sessionToken, 0, "/", "", false, true)
	c.JSON(http.StatusOK, gin.H{"message": "2FA绑定成功"})
}

// totpStatus 获取 TOTP 状态
func totpStatus(c *gin.Context) {
	cfg := config.GetConfig()
	c.JSON(http.StatusOK, gin.H{
		"enabled":    cfg.IsTOTPEnabled(),
		"has_secret": cfg.GetTOTPSecret() != "",
	})
}

// getServerKeys 获取所有服务器密钥
func getServerKeys(c *gin.Context) {
	cfg := config.GetConfig()
	keys := cfg.GetServerKeys()
	c.JSON(http.StatusOK, gin.H{"server_keys": keys})
}

// addServerKey 添加服务器密钥
func addServerKey(c *gin.Context) {
	var key config.ServerKey
	if err := c.ShouldBindJSON(&key); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 生成随机密钥值
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成密钥失败"})
		return
	}
	keyStr := "sk-"
	for _, b := range bytes {
		keyStr += string(chars[int(b)%len(chars)])
	}
	key.Key = keyStr
	key.IsEnabled = true

	if err := config.GetConfig().AddServerKey(key); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	broadcastConfigChange(c, "key_added", key.ID)
	c.JSON(http.StatusOK, gin.H{"message": "密钥添加成功", "key": key})
}

// updateServerKey 更新服务器密钥
func updateServerKey(c *gin.Context) {
	id := c.Param("id")
	var key config.ServerKey
	if err := c.ShouldBindJSON(&key); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := config.GetConfig().UpdateServerKey(id, key); err != nil {
		if errors.Is(err, config.ErrServerKeyDuplicate) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	broadcastConfigChange(c, "key_updated", id)
	c.JSON(http.StatusOK, gin.H{"message": "密钥更新成功"})
}

// deleteServerKey 删除服务器密钥
func deleteServerKey(c *gin.Context) {
	id := c.Param("id")
	if err := config.GetConfig().DeleteServerKey(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	broadcastConfigChange(c, "key_deleted", id)
	c.JSON(http.StatusOK, gin.H{"message": "密钥删除成功"})
}

// generateServerKey 生成新的服务器密钥
func generateServerKey(c *gin.Context) {
	keyStr, err := config.GetConfig().GenerateServerKeyString()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成密钥失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"server_key": keyStr, "message": "密钥已生成"})
}

// getServerKeyStats 获取指定密钥的统计信息
func getServerKeyStats(c *gin.Context) {
	id := c.Param("id")
	keyStat := stats.GetKeyStats(id)
	if keyStat == nil {
		c.JSON(http.StatusOK, gin.H{
			"key_id":        id,
			"input_tokens":  0,
			"output_tokens": 0,
			"total_tokens":  0,
			"ip_addresses":  []string{},
			"request_count": 0,
		})
		return
	}
	c.JSON(http.StatusOK, keyStat)
}

// getKeyTodayStats 返回指定 key 今日按桶切分的时间序列。
// Query: bucket=5h|hour|7d（默认 5h；7d 含今天在内的近 7 天）。
func getKeyTodayStats(c *gin.Context) {
	id := c.Param("id")
	bucket := c.DefaultQuery("bucket", "5h")
	result, err := stats.GetKeyTodayBuckets(id, bucket)
	if err != nil {
		log.Printf("getKeyTodayStats failed for key %s bucket %s: %v", id, bucket, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, result)
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

func handleWebSocket(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}

	stats.GetStats().AddClient(conn)
	log.Println("New WebSocket client connected")

	// Keepalive: without a read deadline a half-open (silently dropped)
	// connection is never detected, so a page left open overnight stops
	// receiving quota pushes without ever reconnecting. The server pings
	// every pingInterval; each pong extends the deadline.
	const pongWait = 70 * time.Second
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	// 发送当前统计数据（经 writeMu 串行化，避免与定时推送并发写同一连接）
	stats.GetStats().SendInitialSummary(conn)

	// 保持连接，等待客户端断开
	defer stats.GetStats().RemoveClient(conn)

	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			log.Printf("WebSocket client disconnected: %v", err)
			break
		}
	}
}

func handleHistoryWebSocket(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}

	history.AddClient(conn)
	log.Println("New history WebSocket client connected")

	// 保持连接，等待客户端断开
	defer history.RemoveClient(conn)

	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			log.Printf("History WebSocket client disconnected: %v", err)
			break
		}
	}
}

func quotaWindow(w quota.IntervalWindow) config.QuotaWindowJSON {
	q := config.QuotaWindowJSON{
		RefreshSeconds: w.RefreshSeconds,
		Balance:        w.Balance,
		Enabled:        w.Enabled, RemainingPercent: w.RemainingPercent, UsedPercent: w.UsedPercent, ResetInSec: w.ResetInSec,
		ResetInHuman: w.ResetInHuman, TotalCount: w.TotalCount, UsageCount: w.UsageCount, Status: w.Status,
		Limit: w.Limit, Remaining: w.Remaining, Period: w.Period, Unlimited: w.Unlimited,
	}
	if !w.StartTime.IsZero() {
		q.StartTime = w.StartTime.UnixMilli()
	}
	if !w.EndTime.IsZero() {
		q.EndTime = w.EndTime.UnixMilli()
	}
	if !w.LastErrorAt.IsZero() {
		q.LastErrorAt = w.LastErrorAt.UnixMilli()
	}
	if !w.LastSuccessAt.IsZero() {
		q.LastSuccessAt = w.LastSuccessAt.UnixMilli()
	}
	return q
}

func getProviders(c *gin.Context) {
	cfg := config.GetConfig()
	// 不返回实际的 API Key，保护密钥安全
	providers := cfg.ProvidersSnapshot()
	for i := range providers {
		providers[i].APIKey = ""
	}
	snaps := quota.Snapshots()
	flags := quota.BlockEnabledFlags()
	for i := range providers {
		pid := providers[i].ID
		providers[i].QuotaEnabled = providers[i].QuotaPath != "" || providers[i].DeepSeek.Currency != ""
		if snap := snaps[pid]; snap != nil {
			providers[i].QuotaError = snap.Interval.LastError
			providers[i].QuotaInterval = quotaWindow(snap.Interval)
			providers[i].QuotaWeekly = quotaWindow(snap.Weekly)
			providers[i].QuotaEnabled = providers[i].QuotaEnabled || snap.Interval.Enabled || snap.Interval.LastError != ""
		}
		providers[i].QuotaBlockEnabled = flags[pid]
	}
	c.JSON(http.StatusOK, gin.H{
		"providers": providers,
	})
}

func addProvider(c *gin.Context) {
	var body struct {
		config.Provider
		Active *bool `json:"is_active"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	p := body.Provider
	p.QuotaPath = ""
	p.DeepSeek = config.DeepSeekSettings{}
	p.ID = uuid.New().String()
	p.CreatedAt = time.Now().Format(time.RFC3339)
	p.IsActive = body.Active == nil || *body.Active
	if err := config.GetConfig().AddProvider(p); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	broadcastConfigChange(c, "provider_added", p.ID)
	p.APIKey = ""
	c.JSON(200, p)
}

func updateProvider(c *gin.Context) {
	var body struct {
		Name    *string `json:"name"`
		BaseURL *string `json:"base_url"`
		APIKey  string  `json:"api_key"`
		Model   *string `json:"model"`
		OpenAI  *bool   `json:"is_openai_format"`
		Active  *bool   `json:"is_active"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	id := c.Param("id")
	changedConnection := false
	changedActive := false
	p, err := config.GetConfig().EditProvider(id, func(p *config.Provider) {
		changedConnection = body.APIKey != "" || body.BaseURL != nil && *body.BaseURL != p.BaseURL || body.OpenAI != nil && *body.OpenAI != p.IsOpenAIFormat
		if body.Name != nil {
			p.Name = *body.Name
		}
		if body.BaseURL != nil {
			if p.BaseURL != *body.BaseURL {
				p.QuotaPath = ""
				p.DeepSeek = config.DeepSeekSettings{}
			}
			p.BaseURL = *body.BaseURL
		}
		if body.APIKey != "" {
			p.APIKey = body.APIKey
		}
		if body.Model != nil {
			p.Model = *body.Model
		}
		if body.OpenAI != nil {
			p.IsOpenAIFormat = *body.OpenAI
		}
		if body.Active != nil {
			changedActive = p.IsActive != *body.Active
			p.IsActive = *body.Active
		}
	})
	if errors.Is(err, config.ErrProviderNotFound) {
		c.JSON(404, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if changedConnection || changedActive {
		quota.ClearSnapshot(id)
	}
	if changedConnection {
		proxy.ForgetHealth(id)
	}
	broadcastConfigChange(c, "provider_updated", id)
	p.APIKey = ""
	c.JSON(200, p)
}

func deleteProvider(c *gin.Context) {
	id := c.Param("id")
	if err := config.GetConfig().DeleteProvider(id); err != nil {
		if errors.Is(err, config.ErrProviderReferenced) {
			c.JSON(409, gin.H{"error": "请先移除关联的主模型或兜底映射"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	// Prune in-memory quota state so deleted providers don't leak forever.
	quota.PurgeProvider(id)
	proxy.ForgetHealth(id)
	broadcastConfigChange(c, "provider_deleted", id)
	c.JSON(http.StatusOK, gin.H{"message": "Provider deleted"})
}

func setQuotaBlockEnabled(c *gin.Context) {
	id := c.Param("id")
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.BindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	cfg := config.GetConfig()
	if cfg == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "config not loaded"})
		return
	}
	if err := cfg.SetProviderQuotaBlockEnabled(id, body.Enabled); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	quota.SetBlockEnabled(id, body.Enabled)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func setQuotaBlockThreshold(c *gin.Context) {
	id := c.Param("id")
	var body struct {
		Threshold int `json:"threshold"`
	}
	if err := c.BindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Threshold < 1 || body.Threshold > 100 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "threshold must be in 1..100"})
		return
	}
	cfg := config.GetConfig()
	if cfg == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "config not loaded"})
		return
	}
	if err := cfg.SetProviderQuotaBlockThreshold(id, body.Threshold); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	quota.SetBlockThreshold(id, float64(body.Threshold))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// getQuotaHistory returns time-series points for one provider's quota window
// over a whitelisted range. The optional `current` field carries the latest
// in-memory snapshot for the modal footer.
func getQuotaHistory(c *gin.Context) {
	pid := c.Param("id")
	window := c.Query("window")
	rng := c.Query("range")
	if !validWindows[window] || !validRanges[rng] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "window 必须为 interval/weekly，range 必须为 1h/5h/7d/24h"})
		return
	}
	secs := rangeToSeconds(rng)
	now := time.Now().Unix()
	points, err := quota.QueryQuotaHistory(pid, window, now-secs, now, rng == "7d")
	if err != nil {
		log.Printf("getQuotaHistory failed for provider %s window %s range %s: %v", pid, window, rng, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	if points == nil {
		points = []quota.QuotaPoint{}
	}
	// 附加 current 快照（来自内存），便于 modal footer 显示
	current := gin.H{}
	if snap := quota.GetCurrentSnapshot(pid, window); snap != nil {
		current = gin.H{
			"used_percent":   snap.UsedPercent,
			"reset_in_human": snap.ResetInHuman,
			"end_time":       snap.EndTime,
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"window":  window,
		"range":   rng,
		"points":  points,
		"current": current,
	})
}

// getTokenHistory returns time-series points for one provider's token usage
// over a whitelisted range. 7d range aggregates per-day; shorter ranges are
// raw.
func getTokenHistory(c *gin.Context) {
	pid := c.Param("id")
	rng := c.Query("range")
	if !validRanges[rng] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "range 必须为 1h/5h/7d/24h"})
		return
	}
	secs := rangeToSeconds(rng)
	now := time.Now().Unix()
	points, err := quota.QueryTokenHistory(pid, now-secs, now, rng == "7d")
	if err != nil {
		log.Printf("getTokenHistory failed for provider %s range %s: %v", pid, rng, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	if points == nil {
		points = []quota.TokenPoint{}
	}
	c.JSON(http.StatusOK, gin.H{
		"range":  rng,
		"points": points,
	})
}

func activateProvider(c *gin.Context) {
	id := c.Param("id")
	cfg := config.GetConfig()

	provider, err := cfg.EditProvider(id, func(p *config.Provider) { p.IsActive = !p.IsActive })
	if errors.Is(err, config.ErrProviderNotFound) {
		c.JSON(404, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	quota.ClearSnapshot(id)
	broadcastConfigChange(c, "provider_activated", id)
	c.JSON(http.StatusOK, gin.H{
		"message":   "Provider activation toggled",
		"is_active": provider.IsActive,
	})
}

// Probe the saved protocol's chat route with no credentials, model or prompt.
// An HTTP response (including 401 or 400) is distinct from a successful model call.
func probeProvider(c *gin.Context) {
	p := config.GetConfig().GetProviderByID(c.Param("id"))
	if p == nil {
		c.JSON(404, gin.H{"error": "provider not found"})
		return
	}
	base, err := url.Parse(strings.TrimSpace(p.BaseURL))
	if err != nil || base.Hostname() == "" || (base.Scheme != "http" && base.Scheme != "https") {
		c.JSON(400, gin.H{"error": "上游地址无效"})
		return
	}
	// Only retain the origin and bridge path. Drop userinfo, query keys and
	// fragments before appending the endpoint, preserving escaped path segments.
	origin := url.URL{Scheme: base.Scheme, Host: base.Host}
	path := base.EscapedPath()
	// Match gateway routing when the saved address already includes an endpoint.
	if prefix, _, found := strings.Cut(path, "/v1/"); found {
		path = prefix + "/v1"
	}
	target := config.Provider{BaseURL: origin.String() + path, IsOpenAIFormat: p.IsOpenAIFormat}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, target.ChatEndpointURL(), strings.NewReader("{}"))
	if err != nil {
		c.JSON(400, gin.H{"error": "上游地址无效"})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if !p.IsOpenAIFormat {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	cl := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	start := time.Now()
	resp, err := cl.Do(req)
	result := gin.H{"path": req.URL.EscapedPath(), "reachable": err == nil, "latency_ms": time.Since(start).Milliseconds()}
	if err == nil {
		resp.Body.Close()
		result["status"] = resp.StatusCode
	}
	c.JSON(http.StatusOK, result)
}

var connectionTestClient = &http.Client{Timeout: 5 * time.Minute}

// testProvider 测试提供商连接。
func testProvider(c *gin.Context) {
	id := c.Param("id")
	cfg := config.GetConfig()

	provider := cfg.GetProviderByID(id)
	if provider == nil {
		log.Printf("❌ testProvider: provider not found, id=%s", id)
		c.JSON(http.StatusNotFound, gin.H{"error": "Provider not found"})
		return
	}

	// 解析请求体：可选的 model + is_openai_format 字段。
	// model：前端让用户在 supported_models 列表里挑一个来测试。
	// is_openai_format：前端实时读"API 格式"下拉框的值，覆盖 DB 里的 provider.IsOpenAIFormat；
	// 用户切换下拉后立即影响本次测试，不必先保存。
	var body struct {
		Model          string `json:"model"`
		IsOpenAIFormat *bool  `json:"is_openai_format,omitempty"`
	}
	_ = c.ShouldBindJSON(&body) // body 可为空

	// 测试时用的协议格式：请求体显式传了就用请求体的，否则回落到 provider DB 里的值
	isOpenAIFormat := provider.IsOpenAIFormat
	if body.IsOpenAIFormat != nil {
		isOpenAIFormat = *body.IsOpenAIFormat
	}

	// 确定测试用的模型：优先用请求体里的 model，否则从支持的模型里取第一个。
	// provider.Model 字段存储的是分号分隔的多模型名单（如 "X;Y;Z"），不能直接当单模型发给上游。
	testModel := strings.TrimSpace(body.Model)
	if testModel == "" {
		models := provider.GetSupportedModels()
		if len(models) > 0 {
			testModel = models[0]
		} else {
			testModel = strings.TrimSpace(provider.Model)
		}
	}
	if testModel == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no model available to test (provider has no models configured)"})
		return
	}

	log.Printf("🔍 testProvider: id=%s, name=%s, baseURL=%s, isOpenAI=%v, testModel=%s",
		id, provider.Name, provider.BaseURL, isOpenAIFormat, testModel)

	// 根据提供商格式构建测试请求
	var reqBody []byte
	var targetURL string

	if isOpenAIFormat {
		// OpenAI 格式
		openAIReq := map[string]interface{}{
			"model": testModel,
			"messages": []map[string]interface{}{
				{"role": "user", "content": "你是什么模型"},
			},
			// 测试只是要确认连通+看到完整回复；OpenAI 新模型只认 max_completion_tokens。
			"max_completion_tokens": 256,
		}
		reqBody, _ = json.Marshal(openAIReq)
		targetURL = config.BuildProviderURL(provider.BaseURL, "/chat/completions")
		log.Printf("🔗 OpenAI format, targetURL: %s", targetURL)
	} else {
		// Claude 格式
		claudeReq := map[string]interface{}{
			"model": testModel,
			"messages": []map[string]interface{}{
				{"role": "user", "content": "你是什么模型"},
			},
			"max_tokens": 256,
		}
		reqBody, _ = json.Marshal(claudeReq)
		targetURL = config.BuildProviderURL(provider.BaseURL, "/messages")
		log.Printf("🔗 Claude format, targetURL: %s", targetURL)
	}

	sendTestRequest := func(payload []byte) (*http.Response, []byte, error) {
		r, err := http.NewRequest("POST", targetURL, bytes.NewReader(payload))
		if err != nil {
			return nil, nil, err
		}
		r.Header.Set("Authorization", "Bearer "+provider.APIKey)
		r.Header.Set("Content-Type", "application/json")
		if !isOpenAIFormat {
			r.Header.Set("anthropic-version", "2023-06-01")
		}
		resp, err := connectionTestClient.Do(r)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(resp.Body)
		return resp, respBody, nil
	}

	log.Printf("📤 testProvider: sending request to %s", targetURL)
	resp, respBody, err := sendTestRequest(reqBody)
	if err != nil {
		log.Printf("❌ testProvider: request failed: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Connection failed: " + err.Error()})
		return
	}

	// 兼容重试：部分上游模型（OpenAI 系，如 gpt-6）拒收 max_tokens，要求改用
	// max_completion_tokens；Anthropic 协议客户端固定发 max_tokens，这里按上游
	// 报错改写参数后重试一次，避免测试按钮误报模型不可用。
	if proxy.IsMaxTokensParamRejected(resp.StatusCode, respBody) {
		if patched, ok := proxy.RewriteMaxTokensAsCompletion(reqBody); ok {
			log.Printf("⚠️ testProvider: 上游不支持 max_tokens，改用 max_completion_tokens 重试")
			if retryResp, retryBody, retryErr := sendTestRequest(patched); retryErr == nil {
				resp, respBody = retryResp, retryBody
			} else {
				log.Printf("❌ testProvider: retry failed: %v", retryErr)
			}
		}
	}

	maxLen := 200
	if len(respBody) < maxLen {
		maxLen = len(respBody)
	}
	log.Printf("📥 testProvider: response status=%d, body=%s", resp.StatusCode, string(respBody[:maxLen]))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// 解析响应，提取 AI 的回复内容
		var aiReply string
		if provider.IsOpenAIFormat {
			// OpenAI 格式响应
			var openaiResp struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}
			if json.Unmarshal(respBody, &openaiResp) == nil && len(openaiResp.Choices) > 0 {
				aiReply = openaiResp.Choices[0].Message.Content
			}
		} else {
			// Claude 格式响应
			var claudeResp struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			if json.Unmarshal(respBody, &claudeResp) == nil && len(claudeResp.Content) > 0 {
				aiReply = claudeResp.Content[0].Text
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"success":  true,
			"status":   resp.StatusCode,
			"message":  "Connection successful",
			"response": string(respBody),
			"aiReply":  aiReply,
		})
	} else {
		c.JSON(http.StatusOK, gin.H{
			"success":  false,
			"status":   resp.StatusCode,
			"message":  "Connection failed",
			"response": string(respBody),
		})
	}
}

func testServerKey(c *gin.Context) {
	keyID := c.Param("id")

	var req struct {
		ProviderType  string `json:"provider_type"` // "anthropic" 或 "openai"
		ProviderID    string `json:"provider_id"`
		ProviderModel string `json:"provider_model"` // 仅用于日志/校验，真正请求体里用的是 user_model
		UserModel     string `json:"user_model"`     // 用户原始请求的模型名（映射的 user_model 字段）
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}

	if req.ProviderID == "" || req.ProviderModel == "" || req.UserModel == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider_id, provider_model and user_model required"})
		return
	}

	// 根据选择的格式确定使用哪个提供商进行测试
	isOpenAIFormat := req.ProviderType == "openai"

	cfg := config.GetConfig()

	// 获取要测试的服务器密钥
	serverKey := cfg.GetServerKeyByID(keyID)
	if serverKey == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Server key not found"})
		return
	}

	// 使用请求指定的提供商和模型进行测试（按真实用户路径走代理路由，让代理把 user_model 替换成 provider_model）
	provider := cfg.GetProviderByID(req.ProviderID)
	if provider == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Provider not found"})
		return
	}

	// 构建测试请求，发送到本服务的代理端点
	var reqBody []byte
	var targetURL string

	// 获取本服务地址
	baseURL := "http://" + c.Request.Host

	// 按真实客户端的方式发送：用 user_model 作为请求体 model，代理会根据该 key 的映射把它替换成 provider_model 并转发。
	if isOpenAIFormat {
		openAIReq := map[string]interface{}{
			"model": req.UserModel,
			"messages": []map[string]interface{}{
				{"role": "user", "content": "你是什么模型"},
			},
			// OpenAI 新模型只认 max_completion_tokens；走代理时 A→O/O→A 会再做协议转换。
			"max_completion_tokens": 256,
		}
		reqBody, _ = json.Marshal(openAIReq)
		targetURL = baseURL + "/v1/chat/completions"
	} else {
		claudeReq := map[string]interface{}{
			"model": req.UserModel,
			"messages": []map[string]interface{}{
				{"role": "user", "content": "你是什么模型"},
			},
			"max_tokens": 256,
		}
		reqBody, _ = json.Marshal(claudeReq)
		targetURL = baseURL + "/v1/messages"
	}

	log.Printf("🔗 Test request URL: %s", targetURL)
	log.Printf("📤 Test request body: %s", string(reqBody))

	testReq, err := http.NewRequest("POST", targetURL, bytes.NewReader(reqBody))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create request"})
		return
	}

	// 使用服务器密钥进行授权
	testReq.Header.Set("Authorization", "Bearer "+serverKey.Key)
	testReq.Header.Set("Content-Type", "application/json")
	if !isOpenAIFormat {
		testReq.Header.Set("anthropic-version", "2023-06-01")
	}

	resp, err := connectionTestClient.Do(testReq)
	if err != nil {
		log.Printf("❌ Server-key test connection failed: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Connection failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	log.Printf("📥 Test response - Status: %d, Body: %s", resp.StatusCode, string(respBody))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var aiReply string
		// 根据选择的格式解析响应
		if isOpenAIFormat {
			var openaiResp struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}
			if json.Unmarshal(respBody, &openaiResp) == nil && len(openaiResp.Choices) > 0 {
				aiReply = openaiResp.Choices[0].Message.Content
			}
		} else {
			var claudeResp struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			if json.Unmarshal(respBody, &claudeResp) == nil && len(claudeResp.Content) > 0 {
				aiReply = claudeResp.Content[0].Text
			}
		}

		log.Printf("✅ Server-key test successful via provider: %s", provider.Name)
		c.JSON(http.StatusOK, gin.H{
			"success":      true,
			"status":       resp.StatusCode,
			"message":      "Connection successful",
			"response":     string(respBody),
			"aiReply":      aiReply,
			"providerName": provider.Name,
		})
	} else {
		log.Printf("❌ Server-key test failed - Status: %d, Response: %s", resp.StatusCode, string(respBody))
		c.JSON(http.StatusOK, gin.H{
			"success":      false,
			"status":       resp.StatusCode,
			"message":      "Connection failed",
			"response":     string(respBody),
			"providerName": provider.Name,
		})
	}
}

func getStats(c *gin.Context) {
	summary := stats.GetStats().GetSummary()
	c.JSON(http.StatusOK, summary)
}

func getDailyStats(c *gin.Context) {
	s := stats.GetStats()
	today := s.GetTodaySummary()
	dailyHistory := s.GetDailyHistory()
	c.JSON(http.StatusOK, gin.H{
		"today":         today,
		"daily_history": dailyHistory,
	})
}

// getModelStats 返回按上游模型聚合的用量报告（1d/7d/30d）。
func getModelStats(c *gin.Context) {
	rangeKey := c.DefaultQuery("range", "7d")
	report, err := stats.GetModelUsageReport(rangeKey)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, report)
}

func resetStats(c *gin.Context) {
	if err := stats.ResetStats(); err != nil {
		c.JSON(500, gin.H{"error": "reset failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "All stats reset successfully"})
}

func resetProviderStats(c *gin.Context) {
	providerID := c.Param("provider_id")
	if err := stats.ResetProviderStats(providerID); err != nil {
		c.JSON(500, gin.H{"error": "provider reset failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Provider stats reset successfully"})
}

func getHistory(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))

	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	filters := history.RecordFilters{
		Route:         c.Query("route"),
		RequestID:     c.Query("request_id"),
		UserModel:     c.Query("user_model"),
		Model:         c.Query("model"),
		Provider:      c.Query("provider"),
		KeyID:         c.Query("key_id"),
		ClientIP:      c.Query("client_ip"),
		Client:        c.Query("client"),
		ClientVersion: c.Query("client_version"),
	}
	records, total := history.GetRecordsSummary(page, pageSize, filters)
	c.JSON(http.StatusOK, gin.H{
		"records":   records,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

func getHistoryFilterOptions(c *gin.Context) {
	c.JSON(http.StatusOK, history.GetFilterOptions())
}

func getHistoryDetail(c *gin.Context) {
	id := c.Param("id")
	record := history.GetRecord(id)
	if record == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Record not found"})
		return
	}
	c.JSON(http.StatusOK, record)
}

// getKeyMappings 获取指定密钥的所有模型映射
func getKeyMappings(c *gin.Context) {
	keyID := c.Param("id")
	mappings := config.GetConfig().LoadMappingsForKey(keyID)
	if mappings == nil {
		mappings = []config.ModelMapping{}
	}
	c.JSON(http.StatusOK, gin.H{"mappings": mappings})
}

// validateKeyMappingInput 校验映射主字段与兜底字段，返回错误文案（空表示通过）。
// 兜底由 fallback_enabled 控制：勾选时必须同时配置 provider 与 model；
// 未勾选时不生效，允许留空（也允许保留旧值方便下次勾选）。
func validateKeyMappingInput(m *config.ModelMapping) string {
	if m.UserModel == "" || m.ProviderID == "" || m.ProviderModel == "" {
		return "required field missing"
	}
	if config.GetConfig().GetProviderByID(m.ProviderID) == nil {
		return "provider not found"
	}
	if !m.FallbackEnabled {
		m.FallbackOnImage = false
	}
	if m.FallbackEnabled {
		if m.FallbackProviderID == m.ProviderID && m.FallbackProviderModel == m.ProviderModel {
			return "兜底目标不能与主模型完全相同"
		}
		if m.FallbackProviderID == "" || m.FallbackProviderModel == "" {
			return "fallback provider and model are required when fallback enabled"
		}
		if p := config.GetConfig().GetProviderByID(m.FallbackProviderID); p == nil || (!p.IsActive && (m.Routing == nil || !m.Routing.FirstDisabled)) {
			return "兜底服务商不存在或已停用"
		}
	}
	return ""
}

// addKeyMapping 为指定密钥添加模型映射
func addKeyMapping(c *gin.Context) {
	keyID := c.Param("id")
	var m config.ModelMapping
	if err := c.ShouldBindJSON(&m); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if msg := validateKeyMappingInput(&m); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	created, err := config.GetConfig().AddMapping(keyID, m)
	if errors.Is(err, config.ErrInvalidRoute) {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			c.JSON(http.StatusConflict, gin.H{"error": "duplicate user model name"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	broadcastConfigChange(c, "mapping_added", created.ID)
	c.JSON(http.StatusOK, created)
}

// updateKeyMapping 更新指定密钥的某个模型映射
func updateKeyMapping(c *gin.Context) {
	keyID := c.Param("id")
	mappingID := c.Param("mapping_id")
	var m config.ModelMapping
	if err := c.ShouldBindJSON(&m); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if msg := validateKeyMappingInput(&m); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	if err := config.GetConfig().UpdateMapping(keyID, mappingID, m); err != nil {
		if errors.Is(err, config.ErrInvalidRoute) {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	broadcastConfigChange(c, "mapping_updated", mappingID)
	c.JSON(http.StatusOK, gin.H{"message": "mapping updated"})
}

// deleteKeyMapping 删除指定密钥的某个模型映射
func deleteKeyMapping(c *gin.Context) {
	keyID := c.Param("id")
	mappingID := c.Param("mapping_id")
	if err := config.GetConfig().DeleteMapping(keyID, mappingID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	broadcastConfigChange(c, "mapping_deleted", mappingID)
	c.JSON(http.StatusOK, gin.H{"message": "mapping deleted"})
}

// fetchOpenAIModels 调用 OpenAI 兼容的 /v1/models 接口
func fetchOpenAIModels(modelsURL, apiKey string) ([]string, error) {
	req, err := http.NewRequest("GET", modelsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	var models []string
	for _, m := range parsed.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	return models, nil
}

// resolveModels 调用 provider 的 /v1/models 接口；任何错误都向上传播，不内置 fallback。
// 上游是否真的暴露 /v/models 取决于用户配置 —— 协议层的可行性由 isOpenAIFormat 之外的
// 实际部署决定，本函数只负责 URL 拼接（复用 config.BuildProviderURL 避免 /v1/v1 或 //）。
func resolveModels(baseURL, apiKey string) ([]string, error) {
	modelsURL := config.BuildProviderURL(baseURL, "/models")
	return fetchOpenAIModels(modelsURL, apiKey)
}

// fetchProviderModels 处理 POST /api/providers/:id/fetch-models — 编辑弹窗用
func fetchProviderModels(c *gin.Context) {
	id := c.Param("id")
	cfg := config.GetConfig()
	provider := cfg.GetProviderByID(id)
	if provider == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Provider not found"})
		return
	}

	models, err := resolveModels(provider.BaseURL, provider.APIKey)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	joined := strings.Join(models, ";")
	c.JSON(http.StatusOK, gin.H{"models": joined, "count": len(models)})
}

// fetchModelsByCredentials 处理 POST /api/providers/fetch-models — 添加弹窗用
// body: { base_url, api_key, is_openai_format }
func fetchModelsByCredentials(c *gin.Context) {
	var req struct {
		BaseURL        string `json:"base_url"`
		APIKey         string `json:"api_key"`
		IsOpenAIFormat bool   `json:"is_openai_format"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.BaseURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "base_url required"})
		return
	}

	models, err := resolveModels(req.BaseURL, req.APIKey)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	joined := strings.Join(models, ";")
	c.JSON(http.StatusOK, gin.H{"models": joined, "count": len(models)})
}
