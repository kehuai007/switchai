package history

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"switchai/appdata"
	"switchai/logger"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	_ "modernc.org/sqlite"
)

type RequestRecord struct {
	RouteSummary
	Route            []RouteStep `json:"route,omitempty"`
	ID               string      `json:"id"`
	Timestamp        time.Time   `json:"timestamp"`
	Method           string      `json:"method"`
	Path             string      `json:"path"`
	ClientIP         string      `json:"client_ip"`
	Client           string      `json:"client"`
	ClientVersion    string      `json:"client_version"`
	KeyID            string      `json:"key_id"`
	Provider         string      `json:"provider"`
	Model            string      `json:"model"`
	UserModel        string      `json:"user_model"`
	StatusCode       int         `json:"status_code"`
	Duration         int64       `json:"duration_ms"`
	RequestBody      string      `json:"request_body"`
	ResponseBody     string      `json:"response_body"`
	RequestHeaders   interface{} `json:"request_headers"`
	ResponseHeaders  interface{} `json:"response_headers"`
	RequestSize      int64       `json:"request_size"`
	ResponseSize     int64       `json:"response_size"`
	InputTokens      int         `json:"input_tokens"`
	OutputTokens     int         `json:"output_tokens"`
	CacheReadTokens  int         `json:"cache_read_tokens"`
	CacheWriteTokens int         `json:"cache_write_tokens"`
	TotalTokens      int         `json:"total_tokens"`
	RetryCount       int         `json:"retry_count"`
	expired          *expiredRecord
}

// Only the fields needed to remove a matching row and update live filter options.
type expiredRecord struct {
	RouteFlags    string `json:"route_flags"`
	ID            string `json:"id"`
	Client        string `json:"client"`
	ClientVersion string `json:"client_version"`
	ClientIP      string `json:"client_ip"`
	KeyID         string `json:"key_id"`
	Provider      string `json:"provider"`
	UserModel     string `json:"user_model"`
	Model         string `json:"model"`
	LastVersion   bool   `json:"last_version"`
}

// RecordFilters 是请求记录的筛选条件；空值表示不限制。
type RecordFilters struct {
	Route         string
	RequestID     string
	UserModel     string
	Model         string
	Provider      string
	KeyID         string
	ClientIP      string
	Client        string
	ClientVersion string
}

func (f RecordFilters) empty() bool {
	return f.Route == "" && f.RequestID == "" && f.UserModel == "" && f.Model == "" &&
		f.Provider == "" && f.KeyID == "" && f.ClientIP == "" && f.Client == "" && f.ClientVersion == ""
}

func (f RecordFilters) whereClause() (string, []interface{}) {
	var conds []string
	var args []interface{}
	// request id 支持前缀匹配：表格展示的是去掉横线的前 8 位，用户可能直接粘贴。
	if f.RequestID != "" {
		conds = append(conds, "id LIKE ?")
		args = append(args, f.RequestID+"%")
	}
	add := func(column, value string) {
		if value != "" {
			conds = append(conds, column+" = ?")
			args = append(args, value)
		}
	}
	add("user_model", f.UserModel)
	add("model", f.Model)
	add("provider", f.Provider)
	add("key_id", f.KeyID)
	add("client_ip", f.ClientIP)
	// Empty query values disable a filter. The sentinel selects missing metadata.
	clientFilter := func(column, value string) {
		if value == "__unknown__" {
			conds = append(conds, "COALESCE("+column+", '') = ''")
			return
		}
		add(column, value)
	}
	clientFilter("client", f.Client)
	clientFilter("client_version", f.ClientVersion)
	if f.Route != "" {
		conds = append(conds, "instr(',' || route_flags || ',', ?) > 0")
		args = append(args, ","+f.Route+",")
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// FilterOptions 是历史记录页下拉筛选的可选值。
type FilterOptions struct {
	UserModels       []string            `json:"user_models"`
	Models           []string            `json:"models"`
	Providers        []string            `json:"providers"`
	KeyIDs           []string            `json:"key_ids"`
	ClientIPs        []string            `json:"client_ips"`
	Clients          []string            `json:"clients"`
	ClientVersions   []string            `json:"client_versions"`
	VersionsByClient map[string][]string `json:"versions_by_client"`
}

var (
	db        *sql.DB
	history   *History
	broadcast chan RequestRecord
	clients   map[*websocket.Conn]bool
	clientsMu sync.RWMutex

	writeMu sync.Mutex
)

type History struct {
	quitChan chan struct{}
	done     chan struct{}
	stop     sync.Once
}

func Init() error {
	// Ensure data directory exists
	dataDir := appdata.GetConfigPath("")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return err
	}

	dbPath := filepath.Join(dataDir, "history.db")
	var err error
	db, err = sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return err
	}

	db.SetMaxOpenConns(1)
	// Create table and index
	if err := initDB(); err != nil {
		db.Close()
		return err
	}

	// 初始化筛选项字典。首次升级时从历史表回填一次，之后由新记录增量维护。
	populateFilterValues()

	history = &History{
		quitChan: make(chan struct{}), done: make(chan struct{}),
	}
	broadcast = make(chan RequestRecord, 1000)
	clients = make(map[*websocket.Conn]bool)

	// Start broadcast goroutine
	go history.handleBroadcast()

	return nil
}

func initDB() error {
	schema := `
	CREATE TABLE IF NOT EXISTS history (
		id TEXT PRIMARY KEY,
		timestamp INTEGER NOT NULL,
		method TEXT,
		path TEXT,
		client_ip TEXT,
		key_id TEXT,
		provider TEXT,
		model TEXT,
		user_model TEXT DEFAULT '',
		status_code INTEGER,
		duration_ms INTEGER,
		request_body TEXT,
		response_body TEXT,
		request_headers TEXT,
		response_headers TEXT,
		request_size INTEGER,
		response_size INTEGER,
		input_tokens INTEGER,
		output_tokens INTEGER,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER,
		cost REAL,
		retry_count INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_history_timestamp ON history(timestamp DESC);

	CREATE TABLE IF NOT EXISTS history_filter_values (
		kind TEXT NOT NULL,
		value TEXT NOT NULL,
		PRIMARY KEY (kind, value)
	);
	`
	_, err := db.Exec(schema + clientSchema + routeSchema)
	if err != nil {
		return err
	}

	// Migration: 老库补列。重复执行会报 duplicate column，故意忽略。
	db.Exec("ALTER TABLE history ADD COLUMN user_model TEXT DEFAULT ''")
	db.Exec("ALTER TABLE history ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0")
	db.Exec("ALTER TABLE history ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0")
	db.Exec("ALTER TABLE history ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0")

	return backfillClients()
}

func filterPairs(record RequestRecord) [][2]string {
	return [][2]string{
		{"user_model", record.UserModel},
		{"model", record.Model},
		{"provider", record.Provider},
		{"key_id", record.KeyID},
		{"client_ip", record.ClientIP},
	}
}

// Backfill inside one transaction, using the same connection even on old databases.
func populateFilterValues() {
	var count int
	if err := db.QueryRow("SELECT count(*) FROM history_filter_values").Scan(&count); err != nil || count > 0 {
		return
	}
	tx, err := db.Begin()
	if err != nil {
		logger.Error("filter backfill: %v", err)
		return
	}
	defer tx.Rollback()
	for _, pair := range filterPairs(RequestRecord{}) {
		col := pair[0]
		if _, err = tx.Exec("INSERT OR IGNORE INTO history_filter_values(kind,value) SELECT ?, "+col+" FROM history WHERE "+col+"<>''", col); err != nil {
			logger.Error("filter backfill: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logger.Error("filter backfill: %v", err)
	}
}

// GetFilterOptions 返回各筛选维度的可选值。
func GetFilterOptions() FilterOptions {
	load := func(kind string) []string {
		values := make([]string, 0)
		rows, err := db.Query(`SELECT value FROM history_filter_values WHERE kind = ? ORDER BY value LIMIT 500`, kind)
		if err != nil {
			logger.Error("Failed to load filter options for %s: %v", kind, err)
			return values
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err == nil {
				values = append(values, v)
			}
		}
		return values
	}

	opts := FilterOptions{
		UserModels: load("user_model"),
		Models:     load("model"),
		Providers:  load("provider"),
		KeyIDs:     load("key_id"),
		ClientIPs:  load("client_ip"),
	}
	populateClientOptions(&opts)
	return opts
}

func Shutdown() {
	if history == nil {
		return
	}
	history.stop.Do(func() { close(history.quitChan); <-history.done; db.Close() })
}

// Serialize initial and incremental writes to each history socket.
func AddClient(conn *websocket.Conn) {
	writeMu.Lock()
	defer writeMu.Unlock()
	records, total := GetRecordsSummary(1, 20, RecordFilters{})
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := conn.WriteJSON(gin.H{"type": "history", "records": records, "total": total}); err != nil {
		conn.Close()
		return
	}
	clientsMu.Lock()
	clients[conn] = true
	clientsMu.Unlock()
}

func RemoveClient(conn *websocket.Conn) {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	conn.Close()
	delete(clients, conn)
}

func (h *History) handleBroadcast() {
	defer close(h.done)
	for {
		select {
		case <-h.quitChan:
			return
		case record := <-broadcast:
			writeMu.Lock()
			clientsMu.RLock()
			sockets := make([]*websocket.Conn, 0, len(clients))
			for c := range clients {
				sockets = append(sockets, c)
			}
			clientsMu.RUnlock()
			msg := buildBroadcastMessage(record)
			for _, c := range sockets {
				c.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := c.WriteJSON(msg); err != nil {
					RemoveClient(c)
				}
			}
			writeMu.Unlock()
		}
	}
}

// buildBroadcastMessage 构造 WebSocket 推送给客户端的 JSON。
// 提取出来便于单测：log.html 的 prependRecord 依赖这些字段名，回归时单测能直接守住。
func buildBroadcastMessage(record RequestRecord) gin.H {
	return gin.H{
		"id":                 record.ID,
		"expired":            record.expired,
		"timestamp":          record.Timestamp,
		"method":             record.Method,
		"path":               record.Path,
		"client_ip":          record.ClientIP,
		"client":             record.Client,
		"client_version":     record.ClientVersion,
		"key_id":             record.KeyID,
		"provider":           record.Provider,
		"model":              record.Model,
		"user_model":         record.UserModel,
		"status_code":        record.StatusCode,
		"duration_ms":        record.Duration,
		"input_tokens":       record.InputTokens,
		"output_tokens":      record.OutputTokens,
		"cache_read_tokens":  record.CacheReadTokens,
		"cache_write_tokens": record.CacheWriteTokens,
		"total_tokens":       record.TotalTokens,
		"retry_count":        record.RetryCount,
		"attempt_count":      record.AttemptCount,
		"switch_count":       record.SwitchCount,
		"route_flags":        record.RouteFlags,
	}
}

// Client metadata is optional and untrusted. Keep only a single product name
// or version, never arbitrary client attributes, session IDs or credentials.
var clientProduct = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
var clientVersion = regexp.MustCompile(`^[vV]?[0-9]{1,10}(\.[0-9]{1,10}){1,3}([-+][A-Za-z0-9.+-]{1,40})?$`)

func clientHeaderAllowed(key string, v any) bool {
	// net/http stores slices. Older rows may store scalar strings.
	if values, ok := v.([]any); ok && len(values) == 1 {
		v = values[0]
	}
	value, ok := v.(string)
	if !ok {
		return false
	}
	switch key {
	case "originator", "x-client-name":
		return clientProduct.MatchString(value)
	case "version", "x-client-version", "x-codex-version", "x-codex-client-version", "x-claude-code-version", "x-claude-cli-version":
		return clientVersion.MatchString(value)
	}
	return false
}

// Store a small allowlist. Apply it to old records on read as well.
func safeHeaders(v any, request bool) any {
	if v == nil {
		return nil
	}
	data, _ := json.Marshal(v)
	var headers map[string]any
	if json.Unmarshal(data, &headers) != nil {
		return nil
	}
	for k, value := range headers {
		key := strings.ToLower(k)
		switch key {
		case "content-type", "user-agent", "accept", "content-length", "anthropic-version", "x-request-id", "request-id":
		default:
			if !request || !clientHeaderAllowed(key, value) {
				delete(headers, k)
			}
		}
	}
	return headers
}

const MaxStoredBody = 4 << 20
const OmittedBody = "[body omitted: exceeds history limit]"

func AddRecord(record RequestRecord) {
	if db == nil {
		return
	}
	record.RequestHeaders = safeHeaders(record.RequestHeaders, true)
	record.Client, record.ClientVersion = identifyClient(record.RequestHeaders)
	record.ResponseHeaders = safeHeaders(record.ResponseHeaders, false)
	if len(record.RequestBody) > MaxStoredBody {
		record.RequestBody = OmittedBody
	}
	if len(record.ResponseBody) > MaxStoredBody {
		record.ResponseBody = OmittedBody
	}
	if err := persist(&record); err != nil {
		logger.Error("history write request_id=%s: %v", record.ID, err)
		return
	}
	clientsMu.RLock()
	active := len(clients) > 0
	clientsMu.RUnlock()
	if !active || (record.expired != nil && record.expired.ID == record.ID) {
		return
	}
	record.Route = nil
	record.RequestBody, record.ResponseBody = "", ""
	record.RequestHeaders, record.ResponseHeaders = nil, nil
	select {
	case broadcast <- record:
	default:
		logger.Info("history notifications full; refresh to load persisted records")
	}
}

func persist(record *RequestRecord) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Insert into SQLite
	var reqHeaders, respHeaders string
	if record.RequestHeaders != nil {
		b, _ := json.Marshal(record.RequestHeaders)
		reqHeaders = string(b)
	}
	if record.ResponseHeaders != nil {
		b, _ := json.Marshal(record.ResponseHeaders)
		respHeaders = string(b)
	}

	_, err = tx.Exec(`
		INSERT INTO history (id, timestamp, method, path, client_ip, key_id, provider, model, user_model,
			status_code, duration_ms, request_body, response_body, request_headers, response_headers,
			request_size, response_size, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, retry_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.Timestamp.UnixNano(), record.Method, record.Path, record.ClientIP,
		record.KeyID, record.Provider, record.Model, record.UserModel, record.StatusCode, record.Duration,
		record.RequestBody, record.ResponseBody, reqHeaders, respHeaders,
		record.RequestSize, record.ResponseSize, record.InputTokens, record.OutputTokens,
		record.CacheReadTokens, record.CacheWriteTokens, record.TotalTokens, record.RetryCount)
	if err != nil {
		return err
	}
	if err := saveRoute(tx, record); err != nil {
		return err
	}
	if _, err = tx.Exec(insertClient, record.ID, record.Client, record.ClientVersion); err != nil {
		return err
	}
	for _, pair := range filterPairs(*record) {
		if pair[1] == "" {
			continue
		}
		if _, err = tx.Exec("INSERT OR IGNORE INTO history_filter_values(kind,value) VALUES(?,?)", pair[0], pair[1]); err != nil {
			return err
		}
	}
	// Find the one row displaced by this insert using the timestamp index.
	// Push its filter fields along with the new record so filtered totals stay
	// correct without polling the history endpoint on every message.
	var old expiredRecord
	err = tx.QueryRow(`SELECT id, COALESCE(client,''), COALESCE(client_version,''), COALESCE(client_ip,''),
          COALESCE(key_id,''), COALESCE(provider,''), COALESCE(user_model,''), COALESCE(model,''), COALESCE(route_flags,'')`+
		historyWithClients+routeJoin+` WHERE history.rowid=(SELECT rowid FROM history
          ORDER BY timestamp DESC, rowid DESC LIMIT 1 OFFSET 1000)`).Scan(
		&old.ID, &old.Client, &old.ClientVersion, &old.ClientIP, &old.KeyID, &old.Provider, &old.UserModel, &old.Model, &old.RouteFlags)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil {
		if _, err = tx.Exec("DELETE FROM history WHERE rowid IN (SELECT rowid FROM history ORDER BY timestamp DESC, rowid DESC LIMIT -1 OFFSET 1000)"); err != nil {
			return err
		}
		if err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM history_clients WHERE client=? AND client_version=?)`, old.Client, old.ClientVersion).Scan(&old.LastVersion); err != nil {
			return err
		}
		record.expired = &old
	}
	return tx.Commit()
}

// RecordSummary 列表展示用的精简记录
type RecordSummary struct {
	RouteSummary
	ID               string    `json:"id"`
	Timestamp        time.Time `json:"timestamp"`
	Method           string    `json:"method"`
	Path             string    `json:"path"`
	ClientIP         string    `json:"client_ip"`
	Client           string    `json:"client"`
	ClientVersion    string    `json:"client_version"`
	KeyID            string    `json:"key_id"`
	Provider         string    `json:"provider"`
	Model            string    `json:"model"`
	UserModel        string    `json:"user_model"`
	StatusCode       int       `json:"status_code"`
	Duration         int64     `json:"duration_ms"`
	RequestSize      int64     `json:"request_size"`
	ResponseSize     int64     `json:"response_size"`
	InputTokens      int       `json:"input_tokens"`
	OutputTokens     int       `json:"output_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	CacheWriteTokens int       `json:"cache_write_tokens"`
	TotalTokens      int       `json:"total_tokens"`
	RetryCount       int       `json:"retry_count"`
}

func GetRecords(page, pageSize int) ([]RequestRecord, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	// Get total count
	var total int
	err := db.QueryRow("SELECT COUNT(*) FROM history").Scan(&total)
	if err != nil {
		logger.Error("Failed to count records: %v", err)
		return []RequestRecord{}, 0
	}

	offset := (page - 1) * pageSize
	rows, err := db.Query(`
		SELECT id, timestamp, method, path, client_ip, key_id, provider, model, user_model,
			status_code, duration_ms, request_body, response_body, request_headers, response_headers,
			request_size, response_size, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, retry_count,COALESCE(steps,'')
		FROM history`+routeJoin+` ORDER BY timestamp DESC, history.rowid DESC LIMIT ? OFFSET ?`, pageSize, offset)
	if err != nil {
		logger.Error("Failed to query records: %v", err)
		return []RequestRecord{}, 0
	}
	defer rows.Close()

	var records []RequestRecord
	for rows.Next() {
		var r RequestRecord
		var timestamp int64
		var reqHeaders, respHeaders sql.NullString
		var method, path, clientIP, keyID, provider, model, userModel sql.NullString
		var statusCode, durationMs, inputTokens, outputTokens sql.NullInt64
		var cacheReadTokens, cacheWriteTokens, totalTokens sql.NullInt64
		var routeJSON string
		var requestBody, responseBody sql.NullString
		var requestSize, responseSize sql.NullInt64

		err := rows.Scan(&r.ID, &timestamp, &method, &path, &clientIP, &keyID, &provider, &model, &userModel,
			&statusCode, &durationMs, &requestBody, &responseBody, &reqHeaders, &respHeaders,
			&requestSize, &responseSize, &inputTokens, &outputTokens,
			&cacheReadTokens, &cacheWriteTokens, &totalTokens, &r.RetryCount, &routeJSON)
		if err != nil {
			logger.Error("Failed to scan record: %v", err)
			continue
		}

		r.Timestamp = time.Unix(0, timestamp)
		r.Method = method.String
		r.Path = path.String
		r.ClientIP = clientIP.String
		r.KeyID = keyID.String
		r.Provider = provider.String
		r.Model = model.String
		r.UserModel = userModel.String
		r.StatusCode = int(statusCode.Int64)
		r.Duration = durationMs.Int64
		if routeJSON != "" && json.Unmarshal([]byte(routeJSON), &r.Route) == nil {
			r.summarizeRoute()
		}
		r.RequestBody = requestBody.String
		r.ResponseBody = responseBody.String
		r.RequestSize = requestSize.Int64
		r.ResponseSize = responseSize.Int64
		r.InputTokens = int(inputTokens.Int64)
		r.OutputTokens = int(outputTokens.Int64)
		r.CacheReadTokens = int(cacheReadTokens.Int64)
		r.CacheWriteTokens = int(cacheWriteTokens.Int64)
		r.TotalTokens = int(totalTokens.Int64)

		if reqHeaders.Valid {
			json.Unmarshal([]byte(reqHeaders.String), &r.RequestHeaders)
			r.RequestHeaders = safeHeaders(r.RequestHeaders, true)
			r.Client, r.ClientVersion = identifyClient(r.RequestHeaders)
		}
		if respHeaders.Valid {
			json.Unmarshal([]byte(respHeaders.String), &r.ResponseHeaders)
			r.ResponseHeaders = safeHeaders(r.ResponseHeaders, false)
		}

		records = append(records, r)
	}

	return records, total
}

// GetRecordsSummary 获取精简的记录列表（不含 request_body、response_body 等大字段）。
// 直接读取有索引的摘要列，避免完整正文驻留内存和缓存计数漂移。
func GetRecordsSummary(page, pageSize int, filters RecordFilters) ([]RecordSummary, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	where, filterArgs := filters.whereClause()

	// Get total count
	var total int
	from := " FROM history"
	if filters.Client != "" || filters.ClientVersion != "" {
		from = historyWithClients
	}
	if filters.Route != "" {
		from += routeJoin
	}
	err := db.QueryRow("SELECT COUNT(*)"+from+where, filterArgs...).Scan(&total)
	if err != nil {
		logger.Error("Failed to count records: %v", err)
		return []RecordSummary{}, 0
	}

	offset := (page - 1) * pageSize
	queryArgs := make([]interface{}, 0, len(filterArgs)+2)
	queryArgs = append(queryArgs, filterArgs...)
	queryArgs = append(queryArgs, pageSize, offset)
	rows, err := db.Query(`
		SELECT id, timestamp, method, path, client_ip, key_id, provider, model, user_model,
			status_code, duration_ms, request_size, response_size,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, total_tokens, retry_count,
			COALESCE(client,''), COALESCE(client_version,''),`+routeColumns+historyWithClients+routeJoin+where+` ORDER BY timestamp DESC, history.rowid DESC LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		logger.Error("Failed to query records: %v", err)
		return []RecordSummary{}, 0
	}
	defer rows.Close()

	var records []RecordSummary
	for rows.Next() {
		var r RecordSummary
		var timestamp int64
		var method, path, clientIP, keyID, provider, model, userModel sql.NullString
		var statusCode, durationMs, inputTokens, outputTokens, retryCount sql.NullInt64
		var cacheReadTokens, cacheWriteTokens, totalTokens sql.NullInt64
		var requestSize, responseSize sql.NullInt64

		err := rows.Scan(&r.ID, &timestamp, &method, &path, &clientIP, &keyID, &provider, &model, &userModel,
			&statusCode, &durationMs, &requestSize, &responseSize,
			&inputTokens, &outputTokens, &cacheReadTokens, &cacheWriteTokens, &totalTokens, &retryCount, &r.Client, &r.ClientVersion, &r.AttemptCount, &r.SwitchCount, &r.RouteFlags)
		if err != nil {
			logger.Error("Failed to scan record: %v", err)
			continue
		}

		r.Timestamp = time.Unix(0, timestamp)
		r.Method = method.String
		r.Path = path.String
		r.ClientIP = clientIP.String
		r.KeyID = keyID.String
		r.Provider = provider.String
		r.Model = model.String
		r.UserModel = userModel.String
		r.StatusCode = int(statusCode.Int64)
		r.Duration = durationMs.Int64
		r.RequestSize = requestSize.Int64
		r.ResponseSize = responseSize.Int64
		r.InputTokens = int(inputTokens.Int64)
		r.OutputTokens = int(outputTokens.Int64)
		r.CacheReadTokens = int(cacheReadTokens.Int64)
		r.CacheWriteTokens = int(cacheWriteTokens.Int64)
		r.TotalTokens = int(totalTokens.Int64)
		r.RetryCount = int(retryCount.Int64)

		records = append(records, r)
	}

	return records, total
}

func GetRecord(id string) *RequestRecord {
	var r RequestRecord
	var timestamp int64
	var reqHeaders, respHeaders sql.NullString
	var method, path, clientIP, keyID, provider, model, userModel sql.NullString
	var statusCode, durationMs, inputTokens, outputTokens sql.NullInt64
	var cacheReadTokens, cacheWriteTokens, totalTokens sql.NullInt64
	var routeJSON string
	var requestBody, responseBody sql.NullString
	var requestSize, responseSize sql.NullInt64

	err := db.QueryRow(`
		SELECT id, timestamp, method, path, client_ip, key_id, provider, model, user_model,
			status_code, duration_ms, request_body, response_body, request_headers, response_headers,
			request_size, response_size, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, total_tokens, retry_count,COALESCE(steps,'')
		FROM history`+routeJoin+` WHERE id = ?`, id).Scan(&r.ID, &timestamp, &method, &path, &clientIP, &keyID, &provider, &model, &userModel,
		&statusCode, &durationMs, &requestBody, &responseBody, &reqHeaders, &respHeaders,
		&requestSize, &responseSize, &inputTokens, &outputTokens,
		&cacheReadTokens, &cacheWriteTokens, &totalTokens, &r.RetryCount, &routeJSON)
	if err != nil {
		return nil
	}

	r.Timestamp = time.Unix(0, timestamp)
	r.Method = method.String
	r.Path = path.String
	r.ClientIP = clientIP.String
	r.KeyID = keyID.String
	r.Provider = provider.String
	r.Model = model.String
	r.UserModel = userModel.String
	r.StatusCode = int(statusCode.Int64)
	r.Duration = durationMs.Int64
	if routeJSON != "" && json.Unmarshal([]byte(routeJSON), &r.Route) == nil {
		r.summarizeRoute()
	}
	r.RequestBody = requestBody.String
	r.ResponseBody = responseBody.String
	r.RequestSize = requestSize.Int64
	r.ResponseSize = responseSize.Int64
	r.InputTokens = int(inputTokens.Int64)
	r.OutputTokens = int(outputTokens.Int64)
	r.CacheReadTokens = int(cacheReadTokens.Int64)
	r.CacheWriteTokens = int(cacheWriteTokens.Int64)
	r.TotalTokens = int(totalTokens.Int64)

	if reqHeaders.Valid {
		json.Unmarshal([]byte(reqHeaders.String), &r.RequestHeaders)
		r.RequestHeaders = safeHeaders(r.RequestHeaders, true)
		r.Client, r.ClientVersion = identifyClient(r.RequestHeaders)
	}
	if respHeaders.Valid {
		json.Unmarshal([]byte(respHeaders.String), &r.ResponseHeaders)
		r.ResponseHeaders = safeHeaders(r.ResponseHeaders, false)
	}

	return &r
}
