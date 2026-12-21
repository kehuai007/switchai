package stats

import (
	"testing"
	"time"

	"switchai/appdata"
	"switchai/history"
)

func clientReport(t *testing.T, period string) *ModelUsageReport {
	t.Helper()
	r, err := GetModelUsageReport(period)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestClientUsageAggregatesAndResets(t *testing.T) {
	defer setupTestDB(t)()
	db.SetMaxOpenConns(1)
	for _, row := range []struct {
		provider, name, version string
		tokens                  int
	}{
		{"p", "Codex CLI", "1.1", 20}, {"q", "Codex CLI", "1.1", 5},
		{"q", "Codex CLI", "1.2", 7}, {"p", "MiniMaxCode", "", 2},
		{"q", "Claude Code CLI", "1.2", 1}, {"q", "", "", 0},
	} {
		slot, err := ReserveKeyRequest("K", 100, 0)
		if err != nil {
			t.Fatal(err)
		}
		slot.SetClient(row.name, row.version)
		slot.RecordUsage(row.provider, "P", "m", "alias", "stream", "claude", row.tokens, 3, 4, 5, 10, 1, "ip")
	}
	trimUsageRecordsToLimit(t, 1)
	r := clientReport(t, "1d")
	if len(r.Clients) != 4 || r.Summary.RequestCount != 6 || r.Summary.TotalTokens != 107 || r.Unattributed.RequestCount != 0 {
		t.Fatalf("wrong totals: %+v", r)
	}
	c := r.Clients[0]
	if c.Client != "Codex CLI" || c.RequestCount != 3 || c.TotalTokens != 68 || c.InputTokens != 32 || c.OutputTokens != 9 || c.CacheReadTokens != 12 || c.CacheWriteTokens != 15 || len(c.Versions) != 2 {
		t.Fatalf("wrong group: %+v", c)
	}
	v := c.Versions[0]
	if v.ClientVersion != "1.1" || v.RequestCount != 2 || v.TotalTokens != 49 || r.Clients[1].Versions[0].ClientVersion != "" || r.Clients[3].Client != "" {
		t.Fatalf("wrong versions: %+v", r.Clients)
	}
	if err := ResetProviderStats("p"); err != nil {
		t.Fatal(err)
	}
	r = clientReport(t, "7d")
	if len(r.Clients) != 3 || r.Clients[0].TotalTokens != 36 || r.Clients[0].RequestCount != 2 || r.Summary.RequestCount != 4 || r.Unattributed.RequestCount != 0 {
		t.Fatalf("provider reset: %+v", r)
	}
	if err := ResetStats(); err != nil {
		t.Fatal(err)
	}
	r = clientReport(t, "30d")
	if len(r.Clients) != 0 || r.Unattributed.RequestCount != 0 {
		t.Fatalf("reset: %+v", r)
	}
}

func TestClientUsageRanges(t *testing.T) {
	defer setupTestDB(t)()
	for _, offset := range []int{0, 6, 7, 29, 30, -1} {
		date := time.Now().AddDate(0, 0, -offset).Format(time.DateOnly)
		if _, err := db.Exec(`INSERT INTO client_daily_stats(date,provider_id,client,client_version,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,total_tokens,request_count) VALUES (?,'p','Codex CLI','1.2',3,0,0,0,3,1)`, date); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO model_hourly_stats(model,date,hour,input_tokens,total_tokens,request_count) VALUES ('m',?,0,9,9,3)`, date); err != nil {
			t.Fatal(err)
		}
	}
	for period, n := range map[string]int{"1d": 1, "7d": 2, "30d": 4} {
		r := clientReport(t, period)
		if len(r.Clients) != 1 || r.Clients[0].RequestCount != n || r.Clients[0].TotalTokens != 3*n || r.Unattributed.RequestCount != 2*n || r.Unattributed.TotalTokens != 6*n {
			t.Errorf("%s: %+v", period, r)
		}
	}
}

func TestClientUsageBackfillOnlyUniqueMatchesOnce(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := history.Init(); err != nil {
		t.Fatal(err)
	}
	defer history.Shutdown()
	defer setupTestDB(t)()
	if err := initDB(); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	now := time.Now()
	for _, ms := range []int64{10, 20, 30, 40, 40} {
		RecordUsage("p", "Provider", "m", "alias", "stream", "claude", 1, 2, 3, 4, ms, 0, "K", "ip")
	}
	// Simulate the pre-upgrade database. One pair is unique. Other pairs
	// are ambiguous in either direction or have different token counts.
	if _, err := db.Exec(`DELETE FROM client_daily_stats; UPDATE usage_records SET timestamp=?`, now.UnixNano()); err != nil {
		t.Fatal(err)
	}
	for i, ms := range []int64{10, 20, 20, 30, 40} {
		input := 1
		if ms == 30 {
			input = 9
		}
		history.AddRecord(history.RequestRecord{
			ID: string(rune('a' + i)), Timestamp: now.Add(-time.Duration(ms)*time.Millisecond - 500*time.Microsecond),
			Provider: "Provider", Model: "m", UserModel: "alias", ClientIP: "ip", KeyID: "K", Duration: ms,
			InputTokens: input, OutputTokens: 2, CacheReadTokens: 3, CacheWriteTokens: 4,
			RequestHeaders: map[string]string{"User-Agent": "claude-cli/2.1.42"},
		})
	}
	for range 2 {
		if err := BackfillClientUsage(); err != nil {
			t.Fatal(err)
		}
		r := clientReport(t, "7d")
		if len(r.Clients) != 1 || r.Clients[0].Client != "Claude Code CLI" || r.Clients[0].Versions[0].ClientVersion != "2.1.42" || r.Clients[0].RequestCount != 1 || r.Clients[0].TotalTokens != 10 || r.Unattributed.RequestCount != 4 || r.Unattributed.TotalTokens != 40 {
			t.Fatalf("backfill: %+v", r)
		}
	}
}
