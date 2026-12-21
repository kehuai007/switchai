package history

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"switchai/logger"
)

// Product identifiers are reported by the caller and may be changed by a bridge.
// Only emit known product labels and bounded version strings in list responses.
var agentProduct = regexp.MustCompile(`(?i)(?:^|[\s;(])(claude[-_ ](?:code(?:[-_]cli)?|cli)|(?:openai[-_ ])?codex(?:[-_ ](?:cli(?:[-_]rs)?|tui|exec|vscode|desktop|app[-_]server))?)(?:[/\s]+v?(\d+(?:\.\d+){1,3}(?:[-+][\w.+-]+)?))?(?:$|[/\s;,)])`)
var normalizeProduct = strings.NewReplacer("-", "_", " ", "_")
var commonClients = map[string]string{
	"curl": "curl", "python-requests": "Python Requests", "python-httpx": "Python HTTPX",
	"go-http-client": "Go HTTP", "node-fetch": "node-fetch", "postmanruntime": "Postman",
	"opencode": "OpenCode", "cursor": "Cursor", "chatgpt": "ChatGPT", "claude-desktop": "Claude Desktop",
	"minimaxcode": "MiniMaxCode", "minimax-code": "MiniMaxCode", "node": "Node.js", "python-urllib": "Python urllib",
}

func commonClient(agent string) (string, string) {
	fields := strings.Fields(agent)
	if len(fields) == 0 {
		return "", ""
	}
	name, version, _ := strings.Cut(fields[0], "/")
	if label := commonClients[strings.ToLower(name)]; label != "" {
		if !clientVersion.MatchString(version) {
			version = ""
		}
		return label, strings.TrimLeft(version, "vV")
	}
	// Mozilla/5.0 is a compatibility marker. Use a browser's own version.
	if name == "Mozilla" {
		for _, browser := range []struct{ prefix, label string }{{"Edg/", "Edge"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Version/", "Safari"}} {
			if browser.label == "Safari" && !strings.Contains(agent, "Safari/") {
				continue
			}
			for _, field := range fields {
				if v, ok := strings.CutPrefix(field, browser.prefix); ok && clientVersion.MatchString(v) {
					return browser.label, v
				}
			}
		}
	}
	return "", ""
}

// IdentifyClient applies the same product and version filters to a live
// request as to stored JSON. Ignore ambiguous multi-valued version headers.
func IdentifyClient(headers http.Header) (name, version string) {
	h := make(map[string]string)
	for key, values := range headers {
		key = strings.ToLower(key)
		if (key == "user-agent" && len(values) > 0) || (len(values) == 1 && clientHeaderAllowed(key, values[0])) {
			h[key] = values[0]
		}
	}
	return identifyProduct(h)
}

func identifyClient(headers any) (name, version string) {
	raw, _ := headers.(map[string]any)
	h := make(map[string]string, len(raw))
	for k, v := range raw {
		key := strings.ToLower(k)
		if key != "user-agent" && !clientHeaderAllowed(key, v) {
			continue
		}
		if values, ok := v.([]any); ok && len(values) > 0 {
			v = values[0]
		}
		if value, ok := v.(string); ok {
			h[key] = value
		}
	}
	return identifyProduct(h)
}

func identifyProduct(h map[string]string) (name, version string) {
	var product string
	for _, key := range []string{"user-agent", "originator", "x-client-name"} {
		if m := agentProduct.FindStringSubmatch(h[key]); m != nil {
			product, version = normalizeProduct.Replace(strings.ToLower(m[1])), m[2]
			break
		}
	}
	claude := firstValue(h["x-claude-cli-version"], h["x-claude-code-version"])
	codex := firstValue(h["x-codex-version"], h["x-codex-client-version"])
	if product == "" {
		switch {
		case h["x-claude-cli-version"] != "":
			product = "claude_cli"
		case claude != "":
			product = "claude_code"
		case codex != "":
			product = "codex"
		default:
			return commonClient(h["user-agent"])
		}
	}
	// Anthropic-Version is a protocol date. SDK and runtime versions are
	// independent of the CLI, so neither can be used as a fallback.
	if strings.HasPrefix(product, "claude") {
		name = "Claude Code"
		version = firstValue(version, claude, h["x-client-version"])
	} else {
		name = "Codex"
		version = firstValue(version, codex, h["version"], h["x-client-version"])
	}
	switch {
	case strings.Contains(product, "cli") || strings.HasSuffix(product, "_tui"):
		name += " CLI"
	case strings.HasSuffix(product, "_vscode"):
		name += " VS Code"
	case strings.HasSuffix(product, "_desktop"):
		name += " Desktop"
	case strings.HasSuffix(product, "_exec"):
		name += " Exec"
	}
	if !clientVersion.MatchString(version) {
		return name, ""
	}
	return name, strings.TrimLeft(version, "vV")
}

func firstValue(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Keep metadata separate: updating each old history row would rewrite its
// potentially multi-megabyte request and response. Prune alongside history.
const clientSchema = `
CREATE TABLE IF NOT EXISTS history_clients (
    record_id TEXT PRIMARY KEY,
    client TEXT NOT NULL,
    client_version TEXT NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_history_clients ON history_clients(client,client_version);
CREATE TRIGGER IF NOT EXISTS history_clients_cleanup AFTER DELETE ON history
BEGIN
    DELETE FROM history_clients WHERE record_id=OLD.id;
END;`

const insertClient = "INSERT INTO history_clients(record_id,client,client_version) VALUES (?,?,?)"
const historyWithClients = " FROM history LEFT JOIN history_clients ON record_id=history.id"

func backfillClients() error {
	// The history store uses one connection. Finish reading before writing.
	rows, err := db.Query(`SELECT id,request_headers FROM history
        WHERE NOT EXISTS (SELECT 1 FROM history_clients WHERE record_id=history.id)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending [][3]string
	for rows.Next() {
		var id string
		var headers sql.NullString
		if err = rows.Scan(&id, &headers); err != nil {
			return err
		}
		var raw map[string]any
		if json.Unmarshal([]byte(headers.String), &raw) != nil {
			raw = nil
		}
		client, version := identifyClient(raw)
		pending = append(pending, [3]string{id, client, version})
	}
	if err = rows.Err(); err != nil || len(pending) == 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, v := range pending {
		if _, err = tx.Exec(insertClient, v[0], v[1], v[2]); err != nil {
			return fmt.Errorf("backfill client: %w", err)
		}
	}
	return tx.Commit()
}

func populateClientOptions(opts *FilterOptions) {
	opts.Clients = []string{}
	opts.ClientVersions = []string{}
	opts.VersionsByClient = make(map[string][]string)
	rows, err := db.Query("SELECT DISTINCT client,client_version FROM history_clients ORDER BY client,client_version")
	if err != nil {
		logger.Error("load client options: %v", err)
		return
	}
	defer rows.Close()
	seen := make(map[string]bool)
	for rows.Next() {
		var client, version string
		if err := rows.Scan(&client, &version); err != nil {
			logger.Error("scan client options: %v", err)
			return
		}
		if _, ok := opts.VersionsByClient[client]; !ok {
			opts.Clients = append(opts.Clients, client)
		}
		opts.VersionsByClient[client] = append(opts.VersionsByClient[client], version)
		if !seen[version] {
			opts.ClientVersions = append(opts.ClientVersions, version)
			seen[version] = true
		}
	}
	if err := rows.Err(); err != nil {
		logger.Error("read client options: %v", err)
	}
	slices.Sort(opts.ClientVersions)
}
