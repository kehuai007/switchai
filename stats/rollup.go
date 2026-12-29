package stats

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Keep the dimensions needed to subtract one provider without recomputing
// lifetime totals from the last 1,000 requests. Backfill just once, before
// enabling the insert trigger. Older, already-trimmed totals stay intact.
func initRollups() error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name='rollup_usage'").Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	_, err = tx.Exec(`
 CREATE TABLE IF NOT EXISTS usage_hourly(
  provider_id TEXT NOT NULL,key_id TEXT NOT NULL,model TEXT NOT NULL,
  date TEXT NOT NULL,hour INTEGER NOT NULL,
  input_tokens INTEGER NOT NULL,output_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL,cache_write_tokens INTEGER NOT NULL,
  total_tokens INTEGER NOT NULL,request_count INTEGER NOT NULL,
  PRIMARY KEY(provider_id,key_id,model,date,hour)
 ) WITHOUT ROWID;
 CREATE INDEX IF NOT EXISTS hourly_key_date ON usage_hourly(key_id,date);
 INSERT OR IGNORE INTO usage_hourly
 SELECT provider_id,COALESCE(key_id,''),COALESCE(NULLIF(model,''),'unknown'),
 strftime('%Y-%m-%d',timestamp/1000000000,'unixepoch','localtime'),
 CAST(strftime('%H',timestamp/1000000000,'unixepoch','localtime') AS INTEGER),
 COALESCE(sum(input_tokens),0),COALESCE(sum(output_tokens),0),
 COALESCE(sum(cache_read_tokens),0),COALESCE(sum(cache_write_tokens),0),
 COALESCE(sum(total_tokens),0),count(*) FROM usage_records GROUP BY 1,2,3,4,5;
 CREATE TRIGGER rollup_usage AFTER INSERT ON usage_records BEGIN
 INSERT INTO usage_hourly VALUES(
 NEW.provider_id,COALESCE(NEW.key_id,''),COALESCE(NULLIF(NEW.model,''),'unknown'),
 strftime('%Y-%m-%d',NEW.timestamp/1000000000,'unixepoch','localtime'),
 CAST(strftime('%H',NEW.timestamp/1000000000,'unixepoch','localtime') AS INTEGER),
 COALESCE(NEW.input_tokens,0),COALESCE(NEW.output_tokens,0),
 COALESCE(NEW.cache_read_tokens,0),COALESCE(NEW.cache_write_tokens,0),
 COALESCE(NEW.total_tokens,0),1)
 ON CONFLICT DO UPDATE SET
 input_tokens=input_tokens+excluded.input_tokens,output_tokens=output_tokens+excluded.output_tokens,
 cache_read_tokens=cache_read_tokens+excluded.cache_read_tokens,
 cache_write_tokens=cache_write_tokens+excluded.cache_write_tokens,
 total_tokens=total_tokens+excluded.total_tokens,request_count=request_count+1;
 END;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func resetInTransaction(f func(*sql.Tx) error) error {
	if db == nil {
		return errors.New("statistics unavailable")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func ResetStats() error {
	return resetInTransaction(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM usage_records;DELETE FROM usage_hourly;DELETE FROM provider_stats;
 DELETE FROM key_stats;DELETE FROM key_daily_stats;DELETE FROM model_stats;
 DELETE FROM model_hourly_stats;DELETE FROM client_daily_stats;DELETE FROM provider_token_history;
 DELETE FROM insight_attempts; DELETE FROM plan_payments; DELETE FROM observed_days;
 INSERT INTO observed_days VALUES(date('now','localtime'));`)
		return err
	})
}

func ResetProviderStats(providerID string) error {
	return resetInTransaction(func(tx *sql.Tx) error {
		// All identifiers come from the static table definitions below.
		for _, group := range []struct {
			table string
			keys  []string
		}{
			{"key_stats", []string{"key_id"}}, {"key_daily_stats", []string{"key_id", "date"}},
			{"model_stats", []string{"model"}}, {"model_hourly_stats", []string{"model", "date", "hour"}},
		} {
			var sums, sets, where []string
			for _, col := range []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "request_count", "total_tokens"} {
				if col == "total_tokens" && group.table == "key_daily_stats" {
					continue
				}
				sums = append(sums, "SUM("+col+") AS "+col)
				sets = append(sets, col+"=MAX(0,t."+col+"-u."+col+")")
			}
			for _, key := range group.keys {
				where = append(where, "t."+key+"=u."+key)
			}
			keys := strings.Join(group.keys, ",")
			query := fmt.Sprintf("UPDATE %s AS t SET %s FROM (SELECT %s,%s FROM usage_hourly WHERE provider_id=? GROUP BY %s) AS u WHERE %s",
				group.table, strings.Join(sets, ","), keys, strings.Join(sums, ","), keys, strings.Join(where, " AND "))
			if _, err := tx.Exec(query, providerID); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM " + group.table + " WHERE request_count=0"); err != nil {
				return err
			}
		}
		for _, table := range []string{"usage_records", "usage_hourly", "client_daily_stats", "provider_stats", "provider_token_history", "insight_attempts", "plan_payments"} {
			if _, err := tx.Exec("DELETE FROM "+table+" WHERE provider_id=?", providerID); err != nil {
				return err
			}
		}
		return nil
	})
}

// A single gateway process owns the stats store. Include outstanding requests
// during admission, and release on all handler exits, including local errors.
var admissions = struct {
	sync.Mutex
	pending map[string]int
}{pending: make(map[string]int)}

var ErrUsageUnavailable = errors.New("无法核对请求额度")

type KeyReservation struct {
	outcome               *Outcome
	client, clientVersion string
	id                    string
	limited               bool
	released              bool
}

// SetClient binds the original caller to a reservation, including on fallback.
func (r *KeyReservation) SetClient(name, version string) {
	r.client, r.clientVersion = name, version
}

func ReserveKeyRequest(id string, daily, total int) (*KeyReservation, error) {
	r := &KeyReservation{id: id, limited: daily > 0 || total > 0}
	if !r.limited {
		return r, nil
	}
	admissions.Lock()
	defer admissions.Unlock()
	if db == nil {
		return nil, ErrUsageUnavailable
	}
	var today, all int
	err := db.QueryRow(`SELECT COALESCE((SELECT request_count FROM key_daily_stats WHERE key_id=? AND date=?),0),
 COALESCE((SELECT request_count FROM key_stats WHERE key_id=?),0)`, id, time.Now().Format("2006-01-02"), id).Scan(&today, &all)
	if err != nil {
		return nil, ErrUsageUnavailable
	}
	n := admissions.pending[id]
	if daily > 0 && today+n >= daily {
		return nil, fmt.Errorf("每日请求次数限额已用尽 (%d/%d)", today+n, daily)
	}
	if total > 0 && all+n >= total {
		return nil, fmt.Errorf("总请求次数限额已用尽 (%d/%d)", all+n, total)
	}
	admissions.pending[id]++
	return r, nil
}

func (r *KeyReservation) releaseLocked() {
	if r.released {
		return
	}
	r.released = true
	admissions.pending[r.id]--
	if admissions.pending[r.id] == 0 {
		delete(admissions.pending, r.id)
	}
}

func (r *KeyReservation) Release() {
	if !r.limited {
		return
	}
	admissions.Lock()
	defer admissions.Unlock()
	r.releaseLocked()
}

// Keep admission and settlement in the same lock order (admissions before DB).
// No new request can see both the committed row and the same pending slot.
func (r *KeyReservation) RecordUsage(providerID, providerName, model, userModel, group, reqType string, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int, duration, timeToFirst int64, clientIP string) {
	if r.limited {
		admissions.Lock()
		defer admissions.Unlock()
		if r.released {
			return
		}
		defer r.releaseLocked()
	}
	r.recordUsage(providerID, providerName, model, userModel, group, reqType, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, duration, timeToFirst, clientIP)
}
