package history

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPaginationAfterTrimming(t *testing.T) {
	resetForTest(t)
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	defer Shutdown()
	start := time.Now()
	if _, err := db.Exec("WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<1000) INSERT INTO history(id,timestamp) SELECT CAST(i AS TEXT),?+i FROM seq", start.UnixNano()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		AddRecord(RequestRecord{ID: fmt.Sprint("review", i), Timestamp: start.Add(time.Duration(i+1) * time.Second)})
	}
	first, n := GetRecordsSummary(1, 5, RecordFilters{})
	_, n2 := GetRecordsSummary(2, 5, RecordFilters{})
	t.Logf("requested 5, got %d, total1=%d total2=%d", len(first), n, n2)
	if len(first) != 5 || n != 1000 || n2 != 1000 {
		t.Fail()
	}
	if _, err := db.Exec("CREATE TRIGGER review_reject BEFORE INSERT ON history BEGIN SELECT RAISE(ABORT, 'test failure'); END"); err != nil {
		t.Fatal(err)
	}
	AddRecord(RequestRecord{ID: "lost", Timestamp: time.Now()})
	recs, _ := GetRecordsSummary(1, 20, RecordFilters{})
	if recs[0].ID == "lost" || GetRecord("lost") != nil {
		t.Fail()
	}
	t.Log("forced insert failure: no cached row, detail absent")
}

func TestConcurrentRecordAndRedaction(t *testing.T) {
	resetForTest(t)
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	defer Shutdown()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			id := fmt.Sprintf("r%d", i)
			AddRecord(RequestRecord{ID: id, Timestamp: time.Now(), RequestHeaders: map[string]string{"Authorization": "mock-key", "x-api-key": "mock-key", "Content-Type": "application/json"}, ResponseHeaders: map[string]string{"Set-Cookie": "mock-key"}})
		})
	}
	wg.Wait()
	rows, n := GetRecordsSummary(1, 100, RecordFilters{})
	if n != 40 || len(rows) != 40 {
		t.Fatal(n, len(rows))
	}
	var leaked int
	if err := db.QueryRow("SELECT count(*) FROM history WHERE request_headers LIKE '%mock-key%' OR response_headers LIKE '%mock-key%'").Scan(&leaked); err != nil || leaked != 0 {
		t.Fatal(err, leaked)
	}
	if _, err := db.Exec(`UPDATE history SET request_headers='{"AUTHORIZATION":"mock-key"}' WHERE id='r1'`); err != nil {
		t.Fatal(err)
	}
	rec := GetRecord("r1")
	if rec == nil || strings.Contains(fmt.Sprint(rec.RequestHeaders), "mock-key") {
		t.Fatal("old row not redacted")
	}
}
