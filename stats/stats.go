package stats

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"switchai/appdata"
	"switchai/history"
	"switchai/logger"
	"switchai/quota"

	"github.com/gorilla/websocket"
	_ "modernc.org/sqlite"
)

type UsageRecord struct {
	ProviderID       string    `json:"provider_id"`
	ProviderName     string    `json:"provider_name"`
	Model            string    `json:"model"`
	UserModel        string    `json:"user_model"`
	InputTokens      int       `json:"input_tokens"`
	OutputTokens     int       `json:"output_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	CacheWriteTokens int       `json:"cache_write_tokens"`
	TotalTokens      int       `json:"total_tokens"`
	Duration         int64     `json:"duration_ms"`
	TimeToFirst      int64     `json:"time_to_first_ms"`
	Timestamp        time.Time `json:"timestamp"`
	Group            string    `json:"group"`
	Type             string    `json:"type"`
	KeyID            string    `json:"key_id"`
	ClientIP         string    `json:"client_ip"`
}

type ProviderStats struct {
	ProviderID       string  `json:"provider_id"`
	ProviderName     string  `json:"provider_name"`
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens"`
	CacheWriteTokens int     `json:"cache_write_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	CacheHitRate     float64 `json:"cache_hit_rate"`
	RequestCount     int     `json:"request_count"`
}

type KeyStats struct {
	KeyID                 string   `json:"key_id"`
	InputTokens           int      `json:"input_tokens"`
	OutputTokens          int      `json:"output_tokens"`
	CacheReadTokens       int      `json:"cache_read_tokens"`
	CacheWriteTokens      int      `json:"cache_write_tokens"`
	TotalTokens           int      `json:"total_tokens"`
	CacheHitRate          float64  `json:"cache_hit_rate"`
	IPAddresses           []string `json:"ip_addresses"`
	RequestCount          int      `json:"request_count"`
	TodayReqCount         int      `json:"today_req_count"`
	TodayInputTokens      int      `json:"today_input_tokens"`
	TodayOutputTokens     int      `json:"today_output_tokens"`
	TodayCacheReadTokens  int      `json:"today_cache_read_tokens"`
	TodayCacheWriteTokens int      `json:"today_cache_write_tokens"`
	TodayCacheHitRate     float64  `json:"today_cache_hit_rate"`
}

type TimeBucket struct {
	T                time.Time `json:"t"`
	InputTokens      int       `json:"input_tokens"`
	OutputTokens     int       `json:"output_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	CacheWriteTokens int       `json:"cache_write_tokens"`
	RequestCount     int       `json:"request_count"`
	CacheHitRate     float64   `json:"cache_hit_rate"`
}

// cacheHitRate 统一按“缓存读 / 总输入”计算。OpenAI 的 cached_tokens 在代理层
// 已归一化为独立的 cache_read，input 不再包含缓存部分。
func cacheHitRate(inputTokens, cacheRead, cacheWrite int) float64 {
	total := inputTokens + cacheRead + cacheWrite
	if total <= 0 {
		return 0
	}
	return float64(cacheRead) / float64(total)
}

func totalTokenCount(inputTokens, outputTokens, cacheRead, cacheWrite int) int {
	return inputTokens + outputTokens + cacheRead + cacheWrite
}

type TodayStats struct {
	KeyID   string       `json:"key_id"`
	Date    string       `json:"date"`
	Bucket  string       `json:"bucket"`
	Buckets []TimeBucket `json:"buckets"`
}

var (
	db    *sql.DB
	stats *Stats
)

type Stats struct {
	mu        sync.RWMutex
	clients   map[*websocket.Conn]bool
	broadcast chan UsageRecord
	// writeMu serializes ALL writes to client connections. gorilla/websocket
	// forbids concurrent writers on a single conn; the initial summary send,
	// the periodic quota push, and ping frames all funnel through here.
	writeMu sync.Mutex
}

// pushInterval drives the periodic full-summary broadcast (includes the
// latest provider_quotas). This is what refreshes quota cards on IDLE pages
// — previously provider_quotas only rode along with RecordUsage broadcasts,
// so an idle page never saw a quota reset. pingInterval drives WS keepalive
// ping frames so long-idle (half-open) connections are detected and torn
// down. Both are vars so tests can shrink them.
var (
	pushInterval = 10 * time.Second
	pingInterval = 30 * time.Second
)

func Init() {
	dataDir := appdata.GetDataDir()
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		logger.Error("Failed to create data dir: %v", err)
		return
	}

	dbPath := filepath.Join(dataDir, "stats.db")
	var err error
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		logger.Error("Failed to open stats db: %v", err)
		return
	}

	if err := initDB(); err != nil {
		logger.Error("Failed to init stats db: %v", err)
		db.Close()
		return
	}

	// 清理 7 天前的 token 历史
	sevenDaysAgo := time.Now().AddDate(0, 0, -7).UnixNano() / 1e10 * 10
	if _, err := db.Exec(`DELETE FROM provider_token_history WHERE t_bucket < ?`, sevenDaysAgo); err != nil {
		logger.Error("Failed to cleanup old provider_token_history: %v", err)
	}

	// 模型统计保留 120 天（足够覆盖近 30 天页面，同时控制表体积）
	modelCutoff := time.Now().AddDate(0, 0, -120).Format("2006-01-02")
	if _, err := db.Exec(`DELETE FROM model_hourly_stats WHERE date < ?`, modelCutoff); err != nil {
		logger.Error("Failed to cleanup old model_hourly_stats: %v", err)
	}

	// 首次升级：从最近的 usage_records 回填模型统计（最多 1000 条/7 天）。
	backfillModelStats()

	stats = &Stats{
		clients:   make(map[*websocket.Conn]bool),
		broadcast: make(chan UsageRecord, 100),
	}

	go stats.handleBroadcast()

	logger.Info("✅ 统计数据已从数据库加载")
}

func initDB() error {
	schema := `
	CREATE TABLE IF NOT EXISTS usage_records (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		provider_id TEXT NOT NULL,
		provider_name TEXT,
		model TEXT,
		input_tokens INTEGER,
		output_tokens INTEGER,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER,
		cost REAL,
		duration_ms INTEGER,
		time_to_first_ms INTEGER,
		timestamp INTEGER NOT NULL,
		group_name TEXT,
		type_name TEXT,
		key_id TEXT,
		client_ip TEXT,
		user_model TEXT DEFAULT ''
	);

	CREATE TABLE IF NOT EXISTS provider_stats (
		provider_id TEXT PRIMARY KEY,
		provider_name TEXT,
		input_tokens INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER DEFAULT 0,
		total_cost REAL DEFAULT 0,
		request_count INTEGER DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS key_stats (
		key_id TEXT PRIMARY KEY,
		input_tokens INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER DEFAULT 0,
		total_cost REAL DEFAULT 0,
		ip_addresses TEXT DEFAULT '[]',
		request_count INTEGER DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS key_daily_stats (
		key_id TEXT NOT NULL,
		date TEXT NOT NULL,
		request_count INTEGER DEFAULT 0,
		input_tokens INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_cost REAL DEFAULT 0,
		PRIMARY KEY (key_id, date)
	);

	CREATE INDEX IF NOT EXISTS idx_key_daily ON key_daily_stats(key_id, date);

	CREATE INDEX IF NOT EXISTS idx_usage_timestamp ON usage_records(timestamp DESC);
	CREATE INDEX IF NOT EXISTS idx_usage_provider ON usage_records(provider_id);
	CREATE INDEX IF NOT EXISTS idx_usage_key ON usage_records(key_id);

	CREATE TABLE IF NOT EXISTS provider_token_history (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		provider_id   TEXT    NOT NULL,
		t_bucket      INTEGER NOT NULL,
		input_tokens  INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens  INTEGER NOT NULL DEFAULT 0,
		request_count INTEGER NOT NULL DEFAULT 0,
		UNIQUE(provider_id, t_bucket)
	);
	CREATE INDEX IF NOT EXISTS idx_pth_pid_t
		ON provider_token_history(provider_id, t_bucket DESC);

	-- 模型维度累计统计（按上游 provider_model 名聚合）
	CREATE TABLE IF NOT EXISTS model_stats (
		model TEXT PRIMARY KEY,
		input_tokens INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER DEFAULT 0,
		request_count INTEGER DEFAULT 0
	);

	-- 模型按「日期 + 小时」聚合：同时支撑当日按小时与近 N 天按天的趋势图
	CREATE TABLE IF NOT EXISTS model_hourly_stats (
		model TEXT NOT NULL,
		date  TEXT NOT NULL,
		hour  INTEGER NOT NULL,
		input_tokens INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER DEFAULT 0,
		request_count INTEGER DEFAULT 0,
		PRIMARY KEY (model, date, hour)
	);
	CREATE INDEX IF NOT EXISTS idx_mhs_date ON model_hourly_stats(date);
	`
	_, err := db.Exec(schema)
	if err != nil {
		return err
	}
	// 兼容老库：为已存在的表补充新增列（CREATE TABLE IF NOT EXISTS 不会迁移已有表）。
	// ALTER ADD COLUMN 重复执行会报 "duplicate column"，故意忽略该错误。
	db.Exec(`ALTER TABLE key_daily_stats ADD COLUMN input_tokens INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE key_daily_stats ADD COLUMN output_tokens INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE usage_records ADD COLUMN user_model TEXT DEFAULT ''`)
	migrations := []string{
		`ALTER TABLE usage_records ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_records ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE provider_stats ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE provider_stats ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE key_stats ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE key_stats ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE key_daily_stats ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE key_daily_stats ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE provider_token_history ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE provider_token_history ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0`,
	}
	for _, migration := range migrations {
		db.Exec(migration)
	}
	return nil
}

// backfillModelStats 在模型统计表为空时，用现有 usage_records 回填一次。
// usage_records 只保留最近 1000 条/7 天，因此更早的历史无法还原。
func backfillModelStats() {
	if db == nil {
		return
	}
	var modelRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM model_stats`).Scan(&modelRows); err != nil || modelRows > 0 {
		return
	}
	var usageRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_records`).Scan(&usageRows); err != nil || usageRows == 0 {
		return
	}

	_, err := db.Exec(`
		INSERT INTO model_stats (model, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, request_count)
		SELECT COALESCE(NULLIF(model, ''), 'unknown'),
			COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(total_tokens), 0), COUNT(*)
		FROM usage_records GROUP BY 1`)
	if err != nil {
		logger.Error("Failed to backfill model_stats: %v", err)
		return
	}

	_, err = db.Exec(`
		INSERT INTO model_hourly_stats (model, date, hour, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, request_count)
		SELECT COALESCE(NULLIF(model, ''), 'unknown'),
			strftime('%Y-%m-%d', timestamp / 1000000000, 'unixepoch', 'localtime'),
			CAST(strftime('%H', timestamp / 1000000000, 'unixepoch', 'localtime') AS INTEGER),
			COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(total_tokens), 0), COUNT(*)
		FROM usage_records GROUP BY 1, 2, 3`)
	if err != nil {
		logger.Error("Failed to backfill model_hourly_stats: %v", err)
		return
	}
	logger.Info("✅ 已从 usage_records 回填模型维度统计（最近 %d 条）", usageRows)
}

// GetKeyTodayBuckets 返回指定 key 按桶切分的时间序列。
// bucket 接受 "5h"（默认，一天 5 段）、"hour"（24 段）或 "7d"（含今天在内的近 7 天，每日 1 桶）；其他值 fallback 到 "5h"。
// 桶大小：5h=18000 秒，hour=3600 秒，7d=86400 秒。
// 返回的 buckets 数组已补齐所有空桶（即使该桶 0 请求）。
func GetKeyTodayBuckets(keyID, bucket string) (*TodayStats, error) {
	if db == nil {
		return &TodayStats{KeyID: keyID, Bucket: bucket, Buckets: []TimeBucket{}}, nil
	}

	if bucket != "5h" && bucket != "hour" && bucket != "7d" {
		bucket = "5h"
	}

	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	// usage_records.timestamp 是纳秒（见 RecordUsage 中 time.Now().UnixNano()），
	// 所以桶大小和起点也必须用纳秒尺度，否则 round-down 会把记录归到错误的桶。
	todayStartUnix := todayStart.UnixNano()

	if bucket == "7d" {
		buckets := make([]TimeBucket, 7)
		for i := 0; i < 7; i++ {
			d := todayStart.AddDate(0, 0, -(6 - i)) // i=0 → today-6, i=6 → today
			var b TimeBucket
			err := db.QueryRow(`
				SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
				       COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
				       COALESCE(SUM(request_count), 0)
				FROM key_daily_stats
				WHERE date = ? AND key_id = ?`,
				d.Format("2006-01-02"), keyID).
				Scan(&b.InputTokens, &b.OutputTokens, &b.CacheReadTokens, &b.CacheWriteTokens, &b.RequestCount)
			if err != nil && err != sql.ErrNoRows {
				return nil, err
			}
			b.CacheHitRate = cacheHitRate(b.InputTokens, b.CacheReadTokens, b.CacheWriteTokens)
			b.T = d
			buckets[i] = b
		}
		return &TodayStats{
			KeyID:   keyID,
			Date:    todayStart.Format("2006-01-02"),
			Bucket:  "7d",
			Buckets: buckets,
		}, nil
	}

	div := int64(3600 * 1e9)
	if bucket == "5h" {
		div = int64(18000 * 1e9)
	}

	query := `
		SELECT ((timestamp - ?) / ?) * ? + ? AS t,
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_write_tokens), 0),
		       COUNT(*)
		FROM usage_records
		WHERE key_id = ? AND timestamp >= ?
		GROUP BY t
		ORDER BY t
	`
	// 把 todayStart 作为锚点再做桶取整，这样桶边界对齐到「今日 00:00」而不是 Unix 纪元，
	// 否则 5h 桶会落到 1782000000000000000 这类与 todayStart 不一致的绝对时间上，
	// 导致后续按 raw[todayStartUnix + i*div] 查表时全部 miss，bucket 全为 0。
	rows, err := db.Query(query, todayStartUnix, div, div, todayStartUnix, keyID, todayStartUnix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	raw := map[int64]TimeBucket{}
	for rows.Next() {
		var t int64
		var b TimeBucket
		if err := rows.Scan(&t, &b.InputTokens, &b.OutputTokens, &b.CacheReadTokens, &b.CacheWriteTokens, &b.RequestCount); err != nil {
			return nil, err
		}
		b.CacheHitRate = cacheHitRate(b.InputTokens, b.CacheReadTokens, b.CacheWriteTokens)
		b.T = time.Unix(0, t).In(now.Location())
		raw[t] = b
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	totalBuckets := 24
	if bucket == "5h" {
		totalBuckets = 5
	}
	buckets := make([]TimeBucket, totalBuckets)
	for i := 0; i < totalBuckets; i++ {
		t := todayStartUnix + int64(i)*div
		if b, ok := raw[t]; ok {
			buckets[i] = b
		} else {
			buckets[i] = TimeBucket{T: time.Unix(0, t).In(now.Location())}
		}
	}

	return &TodayStats{
		KeyID:   keyID,
		Date:    todayStart.Format("2006-01-02"),
		Bucket:  bucket,
		Buckets: buckets,
	}, nil
}

func Shutdown() {
	if db != nil {
		db.Close()
	}
}

func (s *Stats) handleBroadcast() {
	pushTicker := time.NewTicker(pushInterval)
	defer pushTicker.Stop()
	pingTicker := time.NewTicker(pingInterval)
	defer pingTicker.Stop()

	for {
		select {
		case record, ok := <-s.broadcast:
			if !ok {
				return
			}
			// 有新 usage：广播完整摘要（含最新 provider_quotas）。
			s.writeToAllClients(s.GetSummary())
			// 同时广播单条记录给 history WebSocket 客户端
			history.BroadcastRecord(record.ProviderID, record.ProviderName, record.Model, record.UserModel,
				record.InputTokens, record.OutputTokens, record.CacheReadTokens, record.CacheWriteTokens,
				record.Duration, record.Timestamp, record.KeyID, record.ClientIP)
		case <-pushTicker.C:
			// 空闲也定时推：额度重置等 quota 变化不再依赖 usage 事件。
			// 无客户端时跳过昂贵的 GetSummary（DB 查询）。
			if s.clientCount() == 0 {
				continue
			}
			s.writeToAllClients(s.GetSummary())
		case <-pingTicker.C:
			s.pingAllClients()
		}
	}
}

// clientCount returns the number of connected stats WS clients.
func (s *Stats) clientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.clients)
}

// writeToAllClients sends payload to every connected client, serialized via
// writeMu. Dead connections (write error) are closed and removed.
func (s *Stats) writeToAllClients(payload interface{}) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	conns := make([]*websocket.Conn, 0, len(s.clients))
	for client := range s.clients {
		conns = append(conns, client)
	}
	s.mu.RUnlock()

	var dead []*websocket.Conn
	for _, client := range conns {
		if err := client.WriteJSON(payload); err != nil {
			logger.Error("WebSocket write error: %v", err)
			client.Close()
			dead = append(dead, client)
		}
	}
	if len(dead) > 0 {
		s.mu.Lock()
		for _, c := range dead {
			delete(s.clients, c)
		}
		s.mu.Unlock()
	}
}

// pingAllClients sends a WS ping control frame to each client. A dead
// (half-open) connection surfaces either here (write error) or via the
// read-side deadline in handleWebSocket; both paths remove the client.
func (s *Stats) pingAllClients() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	conns := make([]*websocket.Conn, 0, len(s.clients))
	for client := range s.clients {
		conns = append(conns, client)
	}
	s.mu.RUnlock()

	deadline := time.Now().Add(pingInterval)
	var dead []*websocket.Conn
	for _, client := range conns {
		if err := client.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
			client.Close()
			dead = append(dead, client)
		}
	}
	if len(dead) > 0 {
		s.mu.Lock()
		for _, c := range dead {
			delete(s.clients, c)
		}
		s.mu.Unlock()
	}
}

// SendInitialSummary writes the current full summary to a single freshly
// connected client, serialized via writeMu so it cannot interleave with a
// concurrent periodic push on the same connection.
func (s *Stats) SendInitialSummary(conn *websocket.Conn) {
	summary := s.GetSummary()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := conn.WriteJSON(summary); err != nil {
		logger.Error("Error sending initial stats: %v", err)
	}
}

func (s *Stats) AddClient(conn *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clients[conn] = true
}

func (s *Stats) RemoveClient(conn *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.clients, conn)
	conn.Close()
}

func maskKeyID(keyID string) string {
	if len(keyID) <= 8 {
		if len(keyID) == 0 {
			return "(empty)"
		}
		return keyID[:len(keyID)/2] + "..."
	}
	return keyID[:8] + "..."
}

func RecordUsage(providerID, providerName, model, userModel, group, reqType string, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int, duration, timeToFirst int64, keyID, clientIP string) {
	if db == nil {
		return
	}

	totalTokens := totalTokenCount(inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens)

	tx, err := db.Begin()
	if err != nil {
		logger.Error("Failed to begin transaction: %v", err)
		return
	}
	defer tx.Rollback()

	// Insert usage record
	_, err = tx.Exec(`
		INSERT INTO usage_records (provider_id, provider_name, model, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens,
			duration_ms, time_to_first_ms, timestamp, group_name, type_name, key_id, client_ip, user_model)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		providerID, providerName, model, inputTokens, outputTokens,
		cacheReadTokens, cacheWriteTokens, totalTokens,
		duration, timeToFirst, time.Now().UnixNano(), group, reqType, keyID, clientIP, userModel)
	if err != nil {
		logger.Error("Failed to insert usage record: %v", err)
		return
	}

	// Maintain max 1000 records - delete oldest if over limit
	_, err = tx.Exec(`DELETE FROM usage_records WHERE id NOT IN (SELECT id FROM usage_records ORDER BY timestamp DESC LIMIT 1000)`)
	if err != nil {
		logger.Error("Failed to trim usage records: %v", err)
		return
	}

	// Delete records older than 7 days
	sevenDaysAgo := time.Now().AddDate(0, 0, -7).UnixNano()
	_, err = tx.Exec(`DELETE FROM usage_records WHERE timestamp < ?`, sevenDaysAgo)
	if err != nil {
		logger.Error("Failed to delete old usage records: %v", err)
		return
	}

	// Upsert provider_stats
	_, err = tx.Exec(`
		INSERT INTO provider_stats (provider_id, provider_name, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, request_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(provider_id) DO UPDATE SET
			provider_name = excluded.provider_name,
			input_tokens = input_tokens + excluded.input_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
			cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
			total_tokens = total_tokens + excluded.total_tokens,
			request_count = request_count + 1`,
		providerID, providerName, inputTokens, outputTokens,
		cacheReadTokens, cacheWriteTokens, totalTokens)
	if err != nil {
		logger.Error("Failed to upsert provider stats: %v", err)
		return
	}

	// Upsert key_stats
	if keyID != "" {
		// Get existing ip_addresses
		var existingIPs string
		err = tx.QueryRow(`SELECT ip_addresses FROM key_stats WHERE key_id = ?`, keyID).Scan(&existingIPs)
		if err != nil && err != sql.ErrNoRows {
			// 如果是真正的数据库错误，记录日志但继续执行（使用空列表）
			logger.Error("Failed to get existing key stats: %v", err)
		}

		var ips []string
		if err == nil && existingIPs != "" {
			json.Unmarshal([]byte(existingIPs), &ips)
		}

		// Add new IP if not exists
		if clientIP != "" {
			found := false
			for _, ip := range ips {
				if ip == clientIP {
					found = true
					break
				}
			}
			if !found {
				ips = append(ips, clientIP)
			}
		}

		ipsJSON, _ := json.Marshal(ips)
		_, err = tx.Exec(`
			INSERT INTO key_stats (key_id, input_tokens, output_tokens,
				cache_read_tokens, cache_write_tokens, total_tokens, ip_addresses, request_count)
			VALUES (?, ?, ?, ?, ?, ?, ?, 1)
			ON CONFLICT(key_id) DO UPDATE SET
				input_tokens = input_tokens + excluded.input_tokens,
				output_tokens = output_tokens + excluded.output_tokens,
				cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
				cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
				total_tokens = total_tokens + excluded.total_tokens,
				ip_addresses = excluded.ip_addresses,
				request_count = request_count + 1`,
			keyID, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, totalTokens, string(ipsJSON))
		if err != nil {
			logger.Error("Failed to upsert key stats: %v", err)
			return
		}

		// Upsert key_daily_stats
		today := time.Now().Format("2006-01-02")
		_, err = tx.Exec(`
			INSERT INTO key_daily_stats (key_id, date, request_count, input_tokens, output_tokens,
				cache_read_tokens, cache_write_tokens)
			VALUES (?, ?, 1, ?, ?, ?, ?)
			ON CONFLICT(key_id, date) DO UPDATE SET
				request_count = request_count + 1,
				input_tokens = input_tokens + excluded.input_tokens,
				output_tokens = output_tokens + excluded.output_tokens,
				cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
				cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens`,
			keyID, today, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens)
		if err != nil {
			logger.Error("Failed to upsert key daily stats: %v", err)
			return
		}
	}

	// 累加模型维度统计（上游模型名；空模型归入 unknown）
	modelName := model
	if modelName == "" {
		modelName = "unknown"
	}
	now := time.Now()
	dateKey := now.Format("2006-01-02")
	hourKey := now.Hour()

	_, err = tx.Exec(`
		INSERT INTO model_stats (model, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, request_count)
		VALUES (?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(model) DO UPDATE SET
			input_tokens = input_tokens + excluded.input_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
			cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
			total_tokens = total_tokens + excluded.total_tokens,
			request_count = request_count + 1`,
		modelName, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, totalTokens)
	if err != nil {
		logger.Error("Failed to upsert model stats: %v", err)
		return
	}

	_, err = tx.Exec(`
		INSERT INTO model_hourly_stats (model, date, hour, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, request_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(model, date, hour) DO UPDATE SET
			input_tokens = input_tokens + excluded.input_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
			cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
			total_tokens = total_tokens + excluded.total_tokens,
			request_count = request_count + 1`,
		modelName, dateKey, hourKey, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, totalTokens)
	if err != nil {
		logger.Error("Failed to upsert model hourly stats: %v", err)
		return
	}

	// 累加 provider_token_history（10s 桶）
	tb := time.Now().UnixNano() / 1e10 * 10
	_, err = tx.Exec(`
		INSERT INTO provider_token_history (provider_id, t_bucket, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, request_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(provider_id, t_bucket) DO UPDATE SET
			input_tokens  = input_tokens  + excluded.input_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			cache_read_tokens  = cache_read_tokens  + excluded.cache_read_tokens,
			cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
			total_tokens  = total_tokens  + excluded.total_tokens,
			request_count = request_count + 1`,
		providerID, tb, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, totalTokens)
	if err != nil {
		logger.Error("Failed to upsert provider_token_history: %v", err)
		return
	}

	if err := tx.Commit(); err != nil {
		logger.Error("Failed to commit transaction: %v", err)
		return
	}

	// Log
	record := UsageRecord{
		ProviderID:       providerID,
		ProviderName:     providerName,
		Model:            model,
		UserModel:        userModel,
		InputTokens:      inputTokens,
		OutputTokens:     outputTokens,
		CacheReadTokens:  cacheReadTokens,
		CacheWriteTokens: cacheWriteTokens,
		TotalTokens:      totalTokens,
		Duration:         duration,
		TimeToFirst:      timeToFirst,
		Timestamp:        time.Now(),
		Group:            group,
		Type:             reqType,
		KeyID:            keyID,
		ClientIP:         clientIP,
	}

	logger.Info("📊 Token统计 | 时间: %s | 密钥: %s | 令牌: %d输入/%d输出 缓存读:%d 缓存写:%d | 分组: %s | 类型: %s | 模型: %s | 用时: %dms | 首字: %dms | IP: %s",
		record.Timestamp.Format("15:04:05"),
		maskKeyID(keyID),
		inputTokens,
		outputTokens,
		cacheReadTokens,
		cacheWriteTokens,
		group,
		reqType,
		model,
		duration,
		timeToFirst,
		clientIP,
	)

	// Broadcast - block if channel is full to ensure delivery
	stats.broadcast <- record
}

func GetStats() *Stats {
	return stats
}

func (s *Stats) GetSummary() map[string]interface{} {
	if db == nil {
		return emptySummary()
	}

	// Get provider stats
	providerRows, err := db.Query(`SELECT provider_id, provider_name, input_tokens, output_tokens,
		cache_read_tokens, cache_write_tokens, total_tokens, request_count FROM provider_stats`)
	if err != nil {
		logger.Error("Failed to get provider stats: %v", err)
		return emptySummary()
	}
	defer providerRows.Close()

	var providerStatsArray []*ProviderStats
	for providerRows.Next() {
		var ps ProviderStats
		if err := providerRows.Scan(&ps.ProviderID, &ps.ProviderName, &ps.InputTokens, &ps.OutputTokens,
			&ps.CacheReadTokens, &ps.CacheWriteTokens, &ps.TotalTokens, &ps.RequestCount); err != nil {
			continue
		}
		ps.CacheHitRate = cacheHitRate(ps.InputTokens, ps.CacheReadTokens, ps.CacheWriteTokens)
		providerStatsArray = append(providerStatsArray, &ps)
	}
	sort.Slice(providerStatsArray, func(i, j int) bool {
		return providerStatsArray[i].ProviderName < providerStatsArray[j].ProviderName
	})

	// Get key stats
	today := time.Now().Format("2006-01-02")
	keyRows, err := db.Query(`SELECT ks.key_id, ks.input_tokens, ks.output_tokens,
		ks.cache_read_tokens, ks.cache_write_tokens, ks.total_tokens, ks.ip_addresses, ks.request_count,
		COALESCE(kds.request_count, 0), COALESCE(kds.input_tokens, 0), COALESCE(kds.output_tokens, 0),
		COALESCE(kds.cache_read_tokens, 0), COALESCE(kds.cache_write_tokens, 0)
		FROM key_stats ks LEFT JOIN key_daily_stats kds ON ks.key_id = kds.key_id AND kds.date = ?`, today)
	if err != nil {
		logger.Error("Failed to get key stats: %v", err)
		return emptySummary()
	}
	defer keyRows.Close()

	var keyStatsArray []*KeyStats
	for keyRows.Next() {
		var ks KeyStats
		var ipsJSON string
		if err := keyRows.Scan(&ks.KeyID, &ks.InputTokens, &ks.OutputTokens,
			&ks.CacheReadTokens, &ks.CacheWriteTokens, &ks.TotalTokens, &ipsJSON, &ks.RequestCount,
			&ks.TodayReqCount, &ks.TodayInputTokens, &ks.TodayOutputTokens,
			&ks.TodayCacheReadTokens, &ks.TodayCacheWriteTokens); err != nil {
			continue
		}
		json.Unmarshal([]byte(ipsJSON), &ks.IPAddresses)
		ks.CacheHitRate = cacheHitRate(ks.InputTokens, ks.CacheReadTokens, ks.CacheWriteTokens)
		ks.TodayCacheHitRate = cacheHitRate(ks.TodayInputTokens, ks.TodayCacheReadTokens, ks.TodayCacheWriteTokens)
		keyStatsArray = append(keyStatsArray, &ks)
	}
	sort.Slice(keyStatsArray, func(i, j int) bool {
		return keyStatsArray[i].KeyID < keyStatsArray[j].KeyID
	})

	// Get totals from provider_stats (unbounded aggregates maintained via upsert).
	// usage_records is capped at 1000 rows so COUNT(*)/SUM on it underreports.
	var totalInput, totalOutput, totalCacheRead, totalCacheWrite, totalRequestCount int
	err = db.QueryRow(`SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
		COALESCE(SUM(request_count), 0) FROM provider_stats`).Scan(
		&totalInput, &totalOutput, &totalCacheRead, &totalCacheWrite, &totalRequestCount)
	if err != nil {
		logger.Error("Failed to get totals from provider_stats: %v", err)
	}

	// Get recent records (last 10)
	recordRows, err := db.Query(`SELECT provider_id, provider_name, model, input_tokens, output_tokens,
		cache_read_tokens, cache_write_tokens, total_tokens, duration_ms, time_to_first_ms, timestamp, group_name, type_name,
		COALESCE(key_id, ''), COALESCE(client_ip, '')
		FROM usage_records ORDER BY timestamp DESC LIMIT 10`)
	if err != nil {
		logger.Error("Failed to get recent records: %v", err)
		return emptySummary()
	}
	defer recordRows.Close()

	var recentRecords []UsageRecord
	for recordRows.Next() {
		var r UsageRecord
		var timestamp int64
		if err := recordRows.Scan(&r.ProviderID, &r.ProviderName, &r.Model, &r.InputTokens, &r.OutputTokens,
			&r.CacheReadTokens, &r.CacheWriteTokens, &r.TotalTokens, &r.Duration, &r.TimeToFirst,
			&timestamp, &r.Group, &r.Type, &r.KeyID, &r.ClientIP); err != nil {
			continue
		}
		r.Timestamp = time.Unix(0, timestamp)
		recentRecords = append(recentRecords, r)
	}

	return map[string]interface{}{
		"total_input_tokens":       totalInput,
		"total_output_tokens":      totalOutput,
		"total_cache_read_tokens":  totalCacheRead,
		"total_cache_write_tokens": totalCacheWrite,
		"total_tokens":             totalTokenCount(totalInput, totalOutput, totalCacheRead, totalCacheWrite),
		"cache_hit_rate":           cacheHitRate(totalInput, totalCacheRead, totalCacheWrite),
		"total_request_count":      totalRequestCount,
		"provider_stats":           providerStatsArray,
		"key_stats":                keyStatsArray,
		"recent_records":           recentRecords,
		"provider_quotas":          quota.Snapshots(),
	}
}

// GetTodaySummary 获取今日统计
func (s *Stats) GetTodaySummary() map[string]interface{} {
	if db == nil {
		return emptySummary()
	}

	now := time.Now()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	startNano := startOfDay.UnixNano()
	todayDate := startOfDay.Format("2006-01-02")

	// Get provider stats for today (provider_stats is all-time; kept for compatibility)
	providerRows, err := db.Query(`SELECT provider_id, provider_name, input_tokens, output_tokens,
		cache_read_tokens, cache_write_tokens, total_tokens, request_count FROM provider_stats`)
	if err != nil {
		logger.Error("Failed to get provider stats: %v", err)
		return emptySummary()
	}
	defer providerRows.Close()

	var providerStatsArray []*ProviderStats
	for providerRows.Next() {
		var ps ProviderStats
		if err := providerRows.Scan(&ps.ProviderID, &ps.ProviderName, &ps.InputTokens, &ps.OutputTokens,
			&ps.CacheReadTokens, &ps.CacheWriteTokens, &ps.TotalTokens, &ps.RequestCount); err != nil {
			continue
		}
		ps.CacheHitRate = cacheHitRate(ps.InputTokens, ps.CacheReadTokens, ps.CacheWriteTokens)
		providerStatsArray = append(providerStatsArray, &ps)
	}
	sort.Slice(providerStatsArray, func(i, j int) bool {
		return providerStatsArray[i].ProviderName < providerStatsArray[j].ProviderName
	})

	// Get key stats for today
	today := time.Now().Format("2006-01-02")
	keyRows, err := db.Query(`SELECT ks.key_id, ks.input_tokens, ks.output_tokens,
		ks.cache_read_tokens, ks.cache_write_tokens, ks.total_tokens, ks.ip_addresses, ks.request_count,
		COALESCE(kds.request_count, 0), COALESCE(kds.input_tokens, 0), COALESCE(kds.output_tokens, 0),
		COALESCE(kds.cache_read_tokens, 0), COALESCE(kds.cache_write_tokens, 0)
		FROM key_stats ks LEFT JOIN key_daily_stats kds ON ks.key_id = kds.key_id AND kds.date = ?`, today)
	if err != nil {
		logger.Error("Failed to get key stats: %v", err)
		return emptySummary()
	}
	defer keyRows.Close()

	var keyStatsArray []*KeyStats
	for keyRows.Next() {
		var ks KeyStats
		var ipsJSON string
		if err := keyRows.Scan(&ks.KeyID, &ks.InputTokens, &ks.OutputTokens,
			&ks.CacheReadTokens, &ks.CacheWriteTokens, &ks.TotalTokens, &ipsJSON, &ks.RequestCount,
			&ks.TodayReqCount, &ks.TodayInputTokens, &ks.TodayOutputTokens,
			&ks.TodayCacheReadTokens, &ks.TodayCacheWriteTokens); err != nil {
			continue
		}
		json.Unmarshal([]byte(ipsJSON), &ks.IPAddresses)
		ks.CacheHitRate = cacheHitRate(ks.InputTokens, ks.CacheReadTokens, ks.CacheWriteTokens)
		ks.TodayCacheHitRate = cacheHitRate(ks.TodayInputTokens, ks.TodayCacheReadTokens, ks.TodayCacheWriteTokens)
		keyStatsArray = append(keyStatsArray, &ks)
	}
	sort.Slice(keyStatsArray, func(i, j int) bool {
		return keyStatsArray[i].KeyID < keyStatsArray[j].KeyID
	})

	// Get totals for today from key_daily_stats (unbounded per-day aggregates).
	// usage_records is capped at 1000 rows so it can't summarize a busy day.
	var totalInput, totalOutput, totalCacheRead, totalCacheWrite, totalRequestCount int
	err = db.QueryRow(`SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
		COALESCE(SUM(request_count), 0) FROM key_daily_stats WHERE date = ?`, todayDate).Scan(
		&totalInput, &totalOutput, &totalCacheRead, &totalCacheWrite, &totalRequestCount)
	if err != nil {
		logger.Error("Failed to get today totals from key_daily_stats: %v", err)
	}

	// Get recent records for today (last 10)
	recordRows, err := db.Query(`SELECT provider_id, provider_name, model, input_tokens, output_tokens,
		cache_read_tokens, cache_write_tokens, total_tokens, duration_ms, time_to_first_ms, timestamp, group_name, type_name,
		COALESCE(key_id, ''), COALESCE(client_ip, '')
		FROM usage_records WHERE timestamp >= ? ORDER BY timestamp DESC LIMIT 10`, startNano)
	if err != nil {
		logger.Error("Failed to get recent records: %v", err)
		return emptySummary()
	}
	defer recordRows.Close()

	var recentRecords []UsageRecord
	for recordRows.Next() {
		var r UsageRecord
		var timestamp int64
		if err := recordRows.Scan(&r.ProviderID, &r.ProviderName, &r.Model, &r.InputTokens, &r.OutputTokens,
			&r.CacheReadTokens, &r.CacheWriteTokens, &r.TotalTokens, &r.Duration, &r.TimeToFirst,
			&timestamp, &r.Group, &r.Type, &r.KeyID, &r.ClientIP); err != nil {
			continue
		}
		r.Timestamp = time.Unix(0, timestamp)
		recentRecords = append(recentRecords, r)
	}

	return map[string]interface{}{
		"total_input_tokens":       totalInput,
		"total_output_tokens":      totalOutput,
		"total_cache_read_tokens":  totalCacheRead,
		"total_cache_write_tokens": totalCacheWrite,
		"total_tokens":             totalTokenCount(totalInput, totalOutput, totalCacheRead, totalCacheWrite),
		"cache_hit_rate":           cacheHitRate(totalInput, totalCacheRead, totalCacheWrite),
		"total_request_count":      totalRequestCount,
		"provider_stats":           providerStatsArray,
		"key_stats":                keyStatsArray,
		"recent_records":           recentRecords,
	}
}

// DailyStats 每日统计结构
type DailyStats struct {
	Date             string  `json:"date"`
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens"`
	CacheWriteTokens int     `json:"cache_write_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	CacheHitRate     float64 `json:"cache_hit_rate"`
	RequestCount     int     `json:"request_count"`
}

// GetDailyHistory 获取最近7天每日统计
func (s *Stats) GetDailyHistory() []DailyStats {
	if db == nil {
		return []DailyStats{}
	}

	var result []DailyStats
	now := time.Now()

	for i := 0; i < 7; i++ {
		date := now.AddDate(0, 0, -i)
		startOfDay := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location())

		var inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, requestCount int

		// key_daily_stats 维护按天累计的请求数与 token 数，无 1000 行截断限制。
		err := db.QueryRow(`
			SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
			       COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
			       COALESCE(SUM(request_count), 0)
			FROM key_daily_stats WHERE date = ?`,
			startOfDay.Format("2006-01-02")).Scan(&inputTokens, &outputTokens,
			&cacheReadTokens, &cacheWriteTokens, &requestCount)

		if err != nil {
			logger.Error("Failed to get daily stats for %s: %v", startOfDay.Format("2006-01-02"), err)
		}

		result = append(result, DailyStats{
			Date:             startOfDay.Format("2006-01-02"),
			InputTokens:      inputTokens,
			OutputTokens:     outputTokens,
			CacheReadTokens:  cacheReadTokens,
			CacheWriteTokens: cacheWriteTokens,
			TotalTokens:      totalTokenCount(inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens),
			CacheHitRate:     cacheHitRate(inputTokens, cacheReadTokens, cacheWriteTokens),
			RequestCount:     requestCount,
		})
	}

	return result
}

// ModelUsage 是某个模型在所选时间范围内的用量汇总。
type ModelUsage struct {
	Model            string  `json:"model"`
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens"`
	CacheWriteTokens int     `json:"cache_write_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	RequestCount     int     `json:"request_count"`
	CacheHitRate     float64 `json:"cache_hit_rate"`
	Share            float64 `json:"share"`
}

// ModelUsageBucket 是趋势图的时间桶：当日模式按小时，7/30 天模式按天。
type ModelUsageBucket struct {
	Label  string         `json:"label"`
	Date   string         `json:"date"`
	Hour   int            `json:"hour"`   // -1 表示按天桶
	Values map[string]int `json:"values"` // model -> total_tokens
}

// ModelUsageSummary 是统计页顶部卡片的数据。
type ModelUsageSummary struct {
	TotalTokens  int     `json:"total_tokens"`
	AvgTokens    float64 `json:"avg_tokens"`
	CacheHitRate float64 `json:"cache_hit_rate"`
	ActiveDays   int     `json:"active_days"`
	RequestCount int     `json:"request_count"`
	PeakDate     string  `json:"peak_date"`
	PeakTokens   int     `json:"peak_tokens"`
	Days         int     `json:"days"`
}

// ModelUsageReport 是 /api/stats/models 的完整响应。
type ModelUsageReport struct {
	Range      string             `json:"range"`
	Summary    ModelUsageSummary  `json:"summary"`
	Models     []ModelUsage       `json:"models"`
	Buckets    []ModelUsageBucket `json:"buckets"`
	ModelOrder []string           `json:"model_order"`
}

// GetModelUsageReport 返回按上游模型名聚合的用量报告。
// rangeKey: 1d（按小时）、7d / 30d（按天）。时间桶会自动补零。
func GetModelUsageReport(rangeKey string) (*ModelUsageReport, error) {
	if db == nil {
		return nil, fmt.Errorf("stats db not initialized")
	}

	days := 7
	hourly := false
	switch rangeKey {
	case "1d":
		days, hourly = 1, true
	case "7d":
		days = 7
	case "30d":
		days = 30
	default:
		return nil, fmt.Errorf("invalid range: %s", rangeKey)
	}

	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	start := today.AddDate(0, 0, -(days - 1))
	startDate := start.Format("2006-01-02")
	endDate := today.Format("2006-01-02")

	var (
		rows *sql.Rows
		err  error
	)
	if hourly {
		rows, err = db.Query(`
			SELECT date, hour, model,
				COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
				COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
				COALESCE(SUM(total_tokens), 0), COALESCE(SUM(request_count), 0)
			FROM model_hourly_stats
			WHERE date = ?
			GROUP BY date, hour, model`, endDate)
	} else {
		rows, err = db.Query(`
			SELECT date, 0 AS hour, model,
				COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
				COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
				COALESCE(SUM(total_tokens), 0), COALESCE(SUM(request_count), 0)
			FROM model_hourly_stats
			WHERE date >= ? AND date <= ?
			GROUP BY date, model`, startDate, endDate)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type modelAgg struct {
		input, output, cacheRead, cacheWrite, total, requests int
	}
	byModel := map[string]*modelAgg{}
	dayTotals := map[string]int{}
	activeDates := map[string]bool{}
	bucketValues := map[string]map[string]int{} // label -> model -> tokens

	var totalInput, totalOutput, totalCacheRead, totalCacheWrite, totalTokens, totalRequests int

	for rows.Next() {
		var (
			date, model                                      string
			hour, in, out, cacheRead, cacheWrite, total, req int
		)
		if err := rows.Scan(&date, &hour, &model, &in, &out, &cacheRead, &cacheWrite, &total, &req); err != nil {
			return nil, err
		}
		if model == "" {
			model = "unknown"
		}
		// 兼容历史数据里 total_tokens 未写入的情况
		if total == 0 && in+out+cacheRead+cacheWrite > 0 {
			total = in + out + cacheRead + cacheWrite
		}

		agg := byModel[model]
		if agg == nil {
			agg = &modelAgg{}
			byModel[model] = agg
		}
		agg.input += in
		agg.output += out
		agg.cacheRead += cacheRead
		agg.cacheWrite += cacheWrite
		agg.total += total
		agg.requests += req

		totalInput += in
		totalOutput += out
		totalCacheRead += cacheRead
		totalCacheWrite += cacheWrite
		totalTokens += total
		totalRequests += req

		dayTotals[date] += total
		if req > 0 {
			activeDates[date] = true
		}

		label := date // 正常为 YYYY-MM-DD
		if len(date) >= 10 {
			label = date[5:] // MM-DD
		}
		if hourly {
			label = fmt.Sprintf("%02d:00", hour)
		}
		if bucketValues[label] == nil {
			bucketValues[label] = map[string]int{}
		}
		bucketValues[label][model] += total
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	models := make([]ModelUsage, 0, len(byModel))
	for name, agg := range byModel {
		mu := ModelUsage{
			Model:            name,
			InputTokens:      agg.input,
			OutputTokens:     agg.output,
			CacheReadTokens:  agg.cacheRead,
			CacheWriteTokens: agg.cacheWrite,
			TotalTokens:      agg.total,
			RequestCount:     agg.requests,
			CacheHitRate:     cacheHitRate(agg.input, agg.cacheRead, agg.cacheWrite),
		}
		if totalTokens > 0 {
			mu.Share = float64(agg.total) / float64(totalTokens)
		}
		models = append(models, mu)
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].TotalTokens != models[j].TotalTokens {
			return models[i].TotalTokens > models[j].TotalTokens
		}
		return models[i].Model < models[j].Model
	})

	modelOrder := make([]string, len(models))
	for i, m := range models {
		modelOrder[i] = m.Model
	}

	buckets := make([]ModelUsageBucket, 0, days)
	if hourly {
		for h := 0; h < 24; h++ {
			label := fmt.Sprintf("%02d:00", h)
			values := bucketValues[label]
			if values == nil {
				values = map[string]int{}
			}
			buckets = append(buckets, ModelUsageBucket{Label: label, Date: endDate, Hour: h, Values: values})
		}
	} else {
		for i := 0; i < days; i++ {
			d := start.AddDate(0, 0, i)
			dateStr := d.Format("2006-01-02")
			label := dateStr[5:]
			values := bucketValues[label]
			if values == nil {
				values = map[string]int{}
			}
			buckets = append(buckets, ModelUsageBucket{Label: label, Date: dateStr, Hour: -1, Values: values})
		}
	}

	peakDate, peakTokens := "", 0
	for date, tokens := range dayTotals {
		if tokens > peakTokens || (tokens == peakTokens && date > peakDate) {
			peakDate, peakTokens = date, tokens
		}
	}

	report := &ModelUsageReport{
		Range: rangeKey,
		Summary: ModelUsageSummary{
			TotalTokens:  totalTokens,
			AvgTokens:    float64(totalTokens) / float64(days),
			CacheHitRate: cacheHitRate(totalInput, totalCacheRead, totalCacheWrite),
			ActiveDays:   len(activeDates),
			RequestCount: totalRequests,
			PeakDate:     peakDate,
			PeakTokens:   peakTokens,
			Days:         days,
		},
		Models:     models,
		Buckets:    buckets,
		ModelOrder: modelOrder,
	}
	if report.Models == nil {
		report.Models = []ModelUsage{}
	}
	if report.ModelOrder == nil {
		report.ModelOrder = []string{}
	}
	return report, nil
}

func emptySummary() map[string]interface{} {
	return map[string]interface{}{
		"total_input_tokens":       0,
		"total_output_tokens":      0,
		"total_cache_read_tokens":  0,
		"total_cache_write_tokens": 0,
		"total_tokens":             0,
		"cache_hit_rate":           0.0,
		"total_request_count":      0,
		"provider_stats":           []*ProviderStats{},
		"key_stats":                []*KeyStats{},
		"recent_records":           []UsageRecord{},
	}
}

func GetKeyStats(keyID string) *KeyStats {
	if db == nil {
		return nil
	}

	var ks KeyStats
	var ipsJSON string
	today := time.Now().Format("2006-01-02")
	err := db.QueryRow(`SELECT ks.key_id, ks.input_tokens, ks.output_tokens,
		ks.cache_read_tokens, ks.cache_write_tokens, ks.total_tokens, ks.ip_addresses, ks.request_count,
		COALESCE(kds.request_count, 0), COALESCE(kds.input_tokens, 0), COALESCE(kds.output_tokens, 0),
		COALESCE(kds.cache_read_tokens, 0), COALESCE(kds.cache_write_tokens, 0)
		FROM key_stats ks LEFT JOIN key_daily_stats kds ON ks.key_id = kds.key_id AND kds.date = ?
		WHERE ks.key_id = ?`, today, keyID).Scan(
		&ks.KeyID, &ks.InputTokens, &ks.OutputTokens, &ks.CacheReadTokens, &ks.CacheWriteTokens,
		&ks.TotalTokens, &ipsJSON, &ks.RequestCount,
		&ks.TodayReqCount, &ks.TodayInputTokens, &ks.TodayOutputTokens,
		&ks.TodayCacheReadTokens, &ks.TodayCacheWriteTokens)
	if err != nil {
		return nil
	}
	json.Unmarshal([]byte(ipsJSON), &ks.IPAddresses)
	ks.CacheHitRate = cacheHitRate(ks.InputTokens, ks.CacheReadTokens, ks.CacheWriteTokens)
	ks.TodayCacheHitRate = cacheHitRate(ks.TodayInputTokens, ks.TodayCacheReadTokens, ks.TodayCacheWriteTokens)
	return &ks
}

func ResetStats() {
	if db == nil {
		return
	}

	_, err := db.Exec(`DELETE FROM usage_records; DELETE FROM provider_stats; DELETE FROM key_stats;`)
	if err != nil {
		logger.Error("Failed to reset stats: %v", err)
	}
	logger.Info("✅ 所有统计数据已重置")
}

func ResetProviderStats(providerID string) {
	if db == nil {
		return
	}

	tx, err := db.Begin()
	if err != nil {
		logger.Error("Failed to begin transaction: %v", err)
		return
	}
	defer tx.Rollback()

	// First get all key_ids that have usage_records for this provider
	rows, err := tx.Query(`SELECT DISTINCT key_id FROM usage_records WHERE provider_id = ?`, providerID)
	if err != nil {
		logger.Error("Failed to get key_ids: %v", err)
		return
	}
	var keyIDs []string
	for rows.Next() {
		var keyID string
		if err := rows.Scan(&keyID); err != nil {
			continue
		}
		keyIDs = append(keyIDs, keyID)
	}
	rows.Close()

	// Delete usage_records for this provider
	_, err = tx.Exec(`DELETE FROM usage_records WHERE provider_id = ?`, providerID)
	if err != nil {
		logger.Error("Failed to reset provider usage records: %v", err)
		return
	}

	// Delete provider_stats for this provider
	_, err = tx.Exec(`DELETE FROM provider_stats WHERE provider_id = ?`, providerID)
	if err != nil {
		logger.Error("Failed to reset provider stats: %v", err)
		return
	}

	// Recalculate key_stats for affected keys based on remaining usage_records
	for _, keyID := range keyIDs {
		// Get aggregated stats from remaining usage_records for this key
		var inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, totalTokens, requestCount int
		var ipsJSON string

		err := tx.QueryRow(`
			SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
				COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
				COALESCE(SUM(total_tokens), 0), COUNT(*),
				COALESCE((SELECT ip_addresses FROM key_stats WHERE key_id = ?), '[]')
			FROM usage_records WHERE key_id = ?`, keyID, keyID).Scan(
			&inputTokens, &outputTokens, &cacheReadTokens, &cacheWriteTokens, &totalTokens, &requestCount, &ipsJSON)
		if err != nil && err != sql.ErrNoRows {
			logger.Error("Failed to recalculate key stats for %s: %v", keyID, err)
			continue
		}

		if requestCount == 0 {
			// No more usage_records for this key, delete the key_stats entry
			_, err = tx.Exec(`DELETE FROM key_stats WHERE key_id = ?`, keyID)
			if err != nil {
				logger.Error("Failed to delete key_stats for %s: %v", keyID, err)
			}
		} else {
			// Update key_stats with recalculated values
			_, err = tx.Exec(`
				UPDATE key_stats SET
					input_tokens = ?,
					output_tokens = ?,
					cache_read_tokens = ?,
					cache_write_tokens = ?,
					total_tokens = ?,
					request_count = ?
				WHERE key_id = ?`,
				inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, totalTokens, requestCount, keyID)
			if err != nil {
				logger.Error("Failed to update key_stats for %s: %v", keyID, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		logger.Error("Failed to commit: %v", err)
		return
	}

	logger.Info("✅ 供应商 %s 的统计数据已重置", providerID)
}

func ResetKeyStats(keyID string) {
	if db == nil {
		return
	}

	tx, err := db.Begin()
	if err != nil {
		logger.Error("Failed to begin transaction: %v", err)
		return
	}
	defer tx.Rollback()

	_, err = tx.Exec(`DELETE FROM key_stats WHERE key_id = ?`, keyID)
	if err != nil {
		logger.Error("Failed to reset key stats: %v", err)
		return
	}

	_, err = tx.Exec(`DELETE FROM usage_records WHERE key_id = ?`, keyID)
	if err != nil {
		logger.Error("Failed to reset key usage records: %v", err)
		return
	}

	if err := tx.Commit(); err != nil {
		logger.Error("Failed to commit: %v", err)
		return
	}

	logger.Info("✅ 密钥 %s 的统计数据已重置", keyID)
}

// KeyUsage holds current usage for a key
type KeyUsage struct {
	DailyReqCount int
	TotalReqCount int
}

// GetKeyUsage gets the current usage for a key (daily and total)
func GetKeyUsage(keyID string) *KeyUsage {
	if db == nil {
		return nil
	}

	usage := &KeyUsage{}

	// Get daily usage
	today := time.Now().Format("2006-01-02")
	err := db.QueryRow(`SELECT COALESCE(request_count, 0) FROM key_daily_stats WHERE key_id = ? AND date = ?`, keyID, today).Scan(&usage.DailyReqCount)
	if err != nil && err != sql.ErrNoRows {
		logger.Error("Failed to get daily key usage: %v", err)
	}

	// Get total usage
	err = db.QueryRow(`SELECT COALESCE(request_count, 0) FROM key_stats WHERE key_id = ?`, keyID).Scan(&usage.TotalReqCount)
	if err != nil && err != sql.ErrNoRows {
		logger.Error("Failed to get total key usage: %v", err)
	}

	return usage
}

// CheckKeyLimit checks if a request is allowed based on key limits.
// 花费单价因服务商/模型而异，不再作为限额维度；只保留请求次数限额。
func CheckKeyLimit(keyID string, keyDailyReqLimit, keyTotalReqLimit int) (bool, string) {
	if keyDailyReqLimit <= 0 && keyTotalReqLimit <= 0 {
		return true, ""
	}

	usage := GetKeyUsage(keyID)
	if usage == nil {
		return true, ""
	}

	if keyDailyReqLimit > 0 && usage.DailyReqCount >= keyDailyReqLimit {
		return false, fmt.Sprintf("每日请求次数限额已用尽 (%d/%d)", usage.DailyReqCount, keyDailyReqLimit)
	}

	if keyTotalReqLimit > 0 && usage.TotalReqCount >= keyTotalReqLimit {
		return false, fmt.Sprintf("总请求次数限额已用尽 (%d/%d)", usage.TotalReqCount, keyTotalReqLimit)
	}

	return true, ""
}
