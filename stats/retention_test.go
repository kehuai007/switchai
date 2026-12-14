package stats

import (
	"switchai/appdata"
	"sync"
	"testing"
	"time"
)

func TestResetAllUsage(t *testing.T) {
	defer setupTestDB(t)()
	prev := stats
	stats = &Stats{broadcast: make(chan UsageRecord, 3)}
	defer func() { stats = prev }()
	for i := 0; i < 2; i++ {
		RecordUsage("p", "mock", "m", "alias", "stream", "claude", 1, 1, 0, 0, 1, 1, "test", "")
	}
	if err := ResetStats(); err != nil {
		t.Fatal(err)
	}
	after := GetKeyUsage("test")
	ok, _ := CheckKeyLimit("test", 1, 0)
	var count int
	if err := db.QueryRow("SELECT COALESCE(sum(request_count),0) FROM model_hourly_stats WHERE date=?", time.Now().Format("2006-01-02")).Scan(&count); err != nil {
		t.Fatal(err)
	}
	t.Logf("after reset: key=%+v admitted=%v model_hourly=%d", *after, ok, count)
	if after.TotalReqCount != 0 || after.DailyReqCount != 0 || !ok || count != 0 {
		t.Fail()
	}
}

func TestTrimPreservesAggregates(t *testing.T) {
	defer setupTestDB(t)()
	// Simulate an upgrade from a database that contains only raw records.
	if _, err := db.Exec("DROP TRIGGER rollup_usage; DROP TABLE usage_hourly"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_, err := db.Exec("WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<1100) INSERT INTO usage_records(provider_id,key_id,timestamp) SELECT CASE WHEN i=1100 THEN 'A' ELSE 'B' END,'K',?+i FROM seq", now.UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO key_stats(key_id,request_count) VALUES('K',1100)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO key_daily_stats(key_id,date,request_count) VALUES('K',?,1100)", now.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	if err := initDB(); err != nil {
		t.Fatal(err)
	}
	trimUsageRecordsToLimit(t, 1000)
	hourly, err := GetKeyTodayBuckets("K", "hour")
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, b := range hourly.Buckets {
		total += b.RequestCount
	}
	if err := ResetProviderStats("A"); err != nil {
		t.Fatal(err)
	}
	usage := GetKeyUsage("K")
	t.Logf("hourly=%d daily=%d after removing 1 call of A: total=%d expected B=1099", total, usage.DailyReqCount, usage.TotalReqCount)
	if total != 1100 || usage.TotalReqCount != 1099 || usage.DailyReqCount != 1099 {
		t.Fail()
	}
}

func TestReserveLastRequest(t *testing.T) {
	defer setupTestDB(t)()
	slot, why := ReserveKeyRequest("key", 1, 0)
	if slot == nil {
		t.Fatal(why)
	}
	defer slot.Release()
	if other, _ := ReserveKeyRequest("key", 1, 0); other != nil {
		other.Release()
		t.Fatal("admitted twice")
	}
	slot.Release()
	retry, why := ReserveKeyRequest("key", 1, 0)
	if retry == nil {
		t.Fatal(why)
	}
	retry.Release()
}

func TestConcurrentUsageOnDisk(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	oldDB, oldStats := db, stats
	db, stats = nil, nil
	defer func() { Shutdown(); db, stats = oldDB, oldStats }()
	Init()
	if stats == nil {
		t.Fatal("stats initialization failed")
	}
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			RecordUsage("p", "mock", "m", "alias", "stream", "claude", 1, 1, 0, 0, 1, 1, "test", "")
		})
	}
	wg.Wait()
	if got := GetKeyUsage("test"); got == nil || got.TotalReqCount != 40 || got.DailyReqCount != 40 {
		t.Fatal(got)
	}
	if _, err := GetModelUsageReport("1d"); err != nil {
		t.Fatal(err)
	}
	if _, err := GetKeyTodayBuckets("test", "hour"); err != nil {
		t.Fatal(err)
	}
}

func TestSettleBeforeHandlerReturns(t *testing.T) {
	defer setupTestDB(t)()
	first, err := ReserveKeyRequest("k", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	first.RecordUsage("p", "p", "m", "alias", "g", "t", 1, 1, 0, 0, 1, 0, "")
	second, err := ReserveKeyRequest("k", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if extra, _ := ReserveKeyRequest("k", 0, 2); extra != nil {
		extra.Release()
		t.Fatal("expected 1 committed + 1 pending")
	}
}
