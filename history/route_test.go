package history

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRouteDetailAndFilters(t *testing.T) {
	resetForTest(t)
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	defer Shutdown()
	AddRecord(RequestRecord{ID: "old", Timestamp: time.Now()})
	AddRecord(RequestRecord{ID: "new", Timestamp: time.Now(), StatusCode: 200, RequestHeaders: map[string]string{"User-Agent": "claude-cli/2.0.1"}, Route: []RouteStep{
		{Target: 0, Attempt: 1, Reason: "image_unsupported", Status: 400},
		{Target: 1, Reason: "text_only"},
		{Target: 2, Attempt: 1, Status: 200, Reason: "success", Model: "detail-unique"},
	}})
	for _, filter := range []string{"switched", "image_switched", "image_unsupported", "text_only"} {
		rows, n := GetRecordsSummary(1, 20, RecordFilters{Route: filter, Client: "Claude Code CLI"})
		if n != 1 || len(rows) != 1 || rows[0].SwitchCount != 1 || rows[0].AttemptCount != 2 {
			t.Fatal(filter, n, rows)
		}
		raw, _ := json.Marshal(rows)
		if strings.Contains(string(raw), "detail-unique") {
			t.Fatal("list leaked route payload")
		}
	}
	if _, n := GetRecordsSummary(1, 10, RecordFilters{Route: "timeout"}); n != 0 {
		t.Fatal(n)
	}
	if len(GetRecord("old").Route) != 0 || len(GetRecord("new").Route) != 3 {
		t.Fatal("route mismatch")
	}
	if _, err := db.Exec("DELETE FROM history WHERE id='new'"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow("SELECT count(*) FROM history_routes").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}
