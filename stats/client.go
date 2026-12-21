package stats

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sort"

	"switchai/appdata"
)

// Keep provider_id for provider resets. No headers, keys or IPs are stored here.
const clientSchema = `
CREATE TABLE IF NOT EXISTS client_daily_stats (
	date TEXT NOT NULL,
	provider_id TEXT NOT NULL,
	client TEXT NOT NULL,
	client_version TEXT NOT NULL,
	input_tokens INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	cache_read_tokens INTEGER NOT NULL,
	cache_write_tokens INTEGER NOT NULL,
	total_tokens INTEGER NOT NULL,
	request_count INTEGER NOT NULL,
	PRIMARY KEY (date,provider_id,client,client_version)
) WITHOUT ROWID;`

const addClientUsage = `
INSERT INTO client_daily_stats(date,provider_id,client,client_version,
	input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,total_tokens,request_count)
VALUES (?,?,?,?,?,?,?,?,?,1)
ON CONFLICT DO UPDATE SET
	input_tokens=input_tokens+excluded.input_tokens,
	output_tokens=output_tokens+excluded.output_tokens,
	cache_read_tokens=cache_read_tokens+excluded.cache_read_tokens,
	cache_write_tokens=cache_write_tokens+excluded.cache_write_tokens,
	total_tokens=total_tokens+excluded.total_tokens,
	request_count=request_count+1`

// BackfillClientUsage runs after history has populated history_clients and before
// serving requests. The legacy tables lack a common request ID. Only accept a
// one-to-one match on routing, usage, duration and completion time. The history
// duration is truncated to milliseconds just before stats captures its timestamp.
// Allow that millisecond plus 100µs for dispatch. Skip slower/ambiguous pairs.
func BackfillClientUsage() error {
	if db == nil {
		return errors.New("statistics unavailable")
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// One atomic INSERT seeds an empty table. Stats resets also delete the
	// corresponding usage_records, so old logs cannot resurrect cleared usage.
	// Idle installations may still have raw rows past the report retention window.
	cutoff := usageCutoff().UnixNano()
	var needed bool
	if err := conn.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM client_daily_stats)
		AND EXISTS(SELECT 1 FROM usage_records WHERE timestamp >= ?)`, cutoff).Scan(&needed); err != nil || !needed {
		return err
	}
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS logs", "file:"+filepath.ToSlash(appdata.GetConfigPath("history.db"))+"?mode=ro"); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, "DETACH DATABASE logs")
	_, err = conn.ExecContext(ctx, `
		WITH matches AS (
			SELECT u.id, c.client, c.client_version,
				COUNT(*) OVER (PARTITION BY u.id) AS per_usage,
				COUNT(*) OVER (PARTITION BY h.id) AS per_log
			FROM logs.history h LEFT JOIN logs.history_clients c ON c.record_id=h.id
			JOIN usage_records u INDEXED BY idx_usage_timestamp
				ON u.timestamp BETWEEN h.timestamp + h.duration_ms*1000000
					AND h.timestamp + h.duration_ms*1000000 + 1100000
				AND u.duration_ms=h.duration_ms AND u.provider_name=h.provider
				AND u.model=h.model AND u.user_model=h.user_model
				AND u.key_id=h.key_id AND u.client_ip=h.client_ip
				AND u.input_tokens=h.input_tokens AND u.output_tokens=h.output_tokens
				AND u.cache_read_tokens=h.cache_read_tokens AND u.cache_write_tokens=h.cache_write_tokens
		)
		INSERT INTO client_daily_stats(date,provider_id,client,client_version,
			input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,total_tokens,request_count)
		SELECT strftime('%Y-%m-%d',u.timestamp/1000000000,'unixepoch','localtime'),
			u.provider_id,m.client,m.client_version,
			SUM(u.input_tokens),SUM(u.output_tokens),SUM(u.cache_read_tokens),SUM(u.cache_write_tokens),
			SUM(u.total_tokens),COUNT(*)
		FROM matches m JOIN usage_records u ON u.id=m.id
		WHERE per_usage=1 AND per_log=1 AND m.client IS NOT NULL
			AND u.timestamp >= ?
		GROUP BY 1,2,3,4`, cutoff)
	return err
}

type UsageTotals struct {
	RequestCount     int `json:"request_count"`
	TotalTokens      int `json:"total_tokens"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

type ClientVersionUsage struct {
	ClientVersion string `json:"client_version"`
	UsageTotals
}

type ClientUsage struct {
	Client string `json:"client"`
	UsageTotals
	Versions []ClientVersionUsage `json:"versions"`
}

// The difference from the model totals represents older aggregates for which
// there is no request left to match. An unrecognized live client has its own
// group (empty name) and is never counted in that difference.
func clientUsage(tx *sql.Tx, start, end string, remaining UsageTotals) ([]ClientUsage, UsageTotals, error) {
	rows, err := tx.Query(`SELECT client,client_version,SUM(request_count) AS requests,SUM(total_tokens) AS tokens,
		SUM(input_tokens),SUM(output_tokens),SUM(cache_read_tokens),SUM(cache_write_tokens)
		FROM client_daily_stats WHERE date BETWEEN ? AND ?
		GROUP BY client,client_version ORDER BY client,tokens DESC,requests DESC,client_version`, start, end)
	if err != nil {
		return nil, UsageTotals{}, err
	}
	defer rows.Close()
	clients := make([]ClientUsage, 0)
	for rows.Next() {
		var name string
		var v ClientVersionUsage
		if err := rows.Scan(&name, &v.ClientVersion, &v.RequestCount, &v.TotalTokens, &v.InputTokens, &v.OutputTokens, &v.CacheReadTokens, &v.CacheWriteTokens); err != nil {
			return nil, UsageTotals{}, err
		}
		if len(clients) == 0 || clients[len(clients)-1].Client != name {
			clients = append(clients, ClientUsage{Client: name})
		}
		c := &clients[len(clients)-1]
		c.Versions = append(c.Versions, v)
		c.RequestCount += v.RequestCount
		c.TotalTokens += v.TotalTokens
		c.InputTokens += v.InputTokens
		c.OutputTokens += v.OutputTokens
		c.CacheReadTokens += v.CacheReadTokens
		c.CacheWriteTokens += v.CacheWriteTokens
		remaining.RequestCount -= v.RequestCount
		remaining.TotalTokens -= v.TotalTokens
		remaining.InputTokens -= v.InputTokens
		remaining.OutputTokens -= v.OutputTokens
		remaining.CacheReadTokens -= v.CacheReadTokens
		remaining.CacheWriteTokens -= v.CacheWriteTokens
	}
	if err := rows.Err(); err != nil {
		return nil, UsageTotals{}, err
	}
	sort.SliceStable(clients, func(i, j int) bool {
		if clients[i].TotalTokens != clients[j].TotalTokens {
			return clients[i].TotalTokens > clients[j].TotalTokens
		}
		return clients[i].RequestCount > clients[j].RequestCount
	})
	return clients, remaining, nil
}
