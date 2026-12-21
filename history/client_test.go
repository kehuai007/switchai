package history

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIdentifyClient(t *testing.T) {
	for _, tc := range []struct {
		userAgent, originator, version, client, wantVersion string
	}{
		{"claude-cli/2.1.42 (external, cli)", "", "", "Claude Code CLI", "2.1.42"},
		{"Claude-Code/1.5.1", "", "", "Claude Code", "1.5.1"},
		{"claude-cli", "", "2.0.1", "Claude Code CLI", ""},
		{"codex_cli_rs/0.75.0-alpha.2 (Linux; x86_64)", "", "", "Codex CLI", "0.75.0-alpha.2"},
		{"codex_vscode/0.91.0 (Windows NT 10.0)", "", "", "Codex VS Code", "0.91.0"},
		{"Codex/1.2.3", "", "", "Codex", "1.2.3"},
		{"codex_desktop/0.103.1", "", "", "Codex Desktop", "0.103.1"},
		{"Go-http-client/1.1", "codex_cli_rs", "0.88.1", "Codex CLI", "0.88.1"},
		{"MiniMaxCode", "", "", "MiniMaxCode", ""},
		{"MiniMaxCode/1.2.3 (Linux)", "", "", "MiniMaxCode", "1.2.3"},
		{"Python-urllib/3.12", "", "", "Python urllib", "3.12"},
		{"node", "", "", "Node.js", ""},
		{"Mozilla/5.0", "", "", "", ""},
		{"Mozilla/5.0 (X11) Chrome/141.0.0.0 Safari/537.36 Edg/141.0.9.1", "", "", "Edge", "141.0.9.1"},
		{"not-codex/3.4.5", "", "2.0.1", "", ""},
		{"", "", "", "", ""},
	} {
		h := map[string]any{"UsEr-AgEnT": []any{tc.userAgent}, "Originator": tc.originator, "Version": tc.version, "Anthropic-Version": "2023-06-01", "X-Stainless-Package-Version": "0.60.0"}
		c, v := identifyClient(h)
		live := http.Header{"User-Agent": {tc.userAgent}, "Originator": {tc.originator}, "Version": {tc.version}}
		if name, version := IdentifyClient(live); name != c || version != v {
			t.Errorf("live client %q %q differs from log %q %q", name, version, c, v)
		}
		if c != tc.client || v != tc.wantVersion {
			t.Errorf("%q/%q: got (%q, %q), want (%q, %q)", tc.userAgent, tc.originator, c, v, tc.client, tc.wantVersion)
		}
	}
	if c, v := identifyClient(map[string]any{"X-Claude-Code-Version": "v2.1.9"}); c != "Claude Code" || v != "2.1.9" {
		t.Fatalf("dedicated version: %q %q", c, v)
	}
}

func TestHistoryClientFilters(t *testing.T) {
	resetForTest(t)
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	defer Shutdown()
	start := time.Now()
	for i := 0; i < 27; i++ {
		agent, provider := "codex_cli_rs/0.91.0", "provider-1"
		switch i {
		case 22:
			agent = "codex_cli_rs/0.93.0"
		case 23:
			agent = "claude-cli/0.91.0"
		case 24:
			agent = "claude-cli/2.0.0"
		case 25:
			agent = "claude-cli"
		case 26:
			agent = ""
			provider = "provider-2"
		}
		AddRecord(RequestRecord{ID: fmt.Sprintf("row-%02d", i), Timestamp: start.Add(time.Duration(i) * time.Second), Provider: provider, RequestHeaders: http.Header{"User-Agent": {agent + " (private metadata)"}, "Authorization": {"secret"}}})
	}
	f := RecordFilters{Client: "Codex CLI", ClientVersion: "0.91.0", Provider: "provider-1"}
	rows, n := GetRecordsSummary(2, 20, f)
	if n != 22 || len(rows) != 2 || rows[0].ID != "row-01" || rows[0].Client != "Codex CLI" || rows[0].ClientVersion != "0.91.0" {
		t.Fatalf("filtered second page: count=%d, rows=%+v", n, rows)
	}
	body, _ := json.Marshal(rows)
	if strings.Contains(string(body), "private metadata") || strings.Contains(string(body), "request_headers") {
		t.Fatal("headers in list response")
	}
	for _, test := range []struct {
		f    RecordFilters
		want int
	}{
		{RecordFilters{Client: "Claude Code CLI"}, 3},
		{RecordFilters{ClientVersion: "0.91.0"}, 23},
		{RecordFilters{Client: "Claude Code CLI", ClientVersion: "0.93.0"}, 0},
		{RecordFilters{Client: "Codex CLI", Provider: "provider-2"}, 0},
		{RecordFilters{Client: "__unknown__"}, 1},
		{RecordFilters{ClientVersion: "__unknown__"}, 2},
		{RecordFilters{Client: "' OR 1=1 --"}, 0},
	} {
		_, count := GetRecordsSummary(1, 20, test.f)
		if count != test.want {
			t.Errorf("filters %+v: got %d want %d", test.f, count, test.want)
		}
	}
	opts := GetFilterOptions()
	if !slices.Contains(opts.Clients, "Codex CLI") || !slices.Contains(opts.ClientVersions, "2.0.0") || !slices.Equal(opts.VersionsByClient["Codex CLI"], []string{"0.91.0", "0.93.0"}) {
		t.Fatalf("bad options %+v", opts)
	}
	rec := GetRecord("row-24")
	if rec == nil || rec.Client != "Claude Code CLI" || rec.ClientVersion != "2.0.0" {
		t.Fatal("detail inconsistent with list")
	}
	msg := buildBroadcastMessage(*rec)
	if msg["client"] != rec.Client || msg["client_version"] != rec.ClientVersion || msg["request_headers"] != nil {
		t.Fatal("incorrect socket summary")
	}
}

func TestClientBackfillAndRetention(t *testing.T) {
	resetForTest(t)
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)
	// Simulate a pre-upgrade database with a populated filter dictionary.
	if _, err := db.Exec(`INSERT INTO history_filter_values(kind,value) VALUES ('provider','old');
        INSERT INTO history(id,timestamp,request_headers,request_body) VALUES
        ('old',1,'{"user-agent":["codex_cli_rs/0.60.1"]}','keep me'),
        ('broken',2,'not json','unchanged'),('empty',3,NULL,NULL);`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		Shutdown()
		if err := Init(); err != nil {
			t.Fatal(err)
		}
		rows, n := GetRecordsSummary(1, 20, RecordFilters{Client: "Codex CLI", ClientVersion: "0.60.1"})
		if n != 1 || len(rows) != 1 || rows[0].ID != "old" || GetRecord("old").RequestBody != "keep me" {
			t.Fatal("old row not backfilled correctly")
		}
		if _, n := GetRecordsSummary(1, 20, RecordFilters{Client: "__unknown__"}); n != 2 {
			t.Fatal("missing/malformed headers lost")
		}
	}
	if _, err := db.Exec("DELETE FROM history WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(GetFilterOptions().Clients, "Codex CLI") {
		t.Fatal("expired clients still in filter options")
	}
}

func TestClientRetentionUpdate(t *testing.T) {
	resetForTest(t)
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	defer Shutdown()
	AddRecord(RequestRecord{ID: "old", Timestamp: time.Unix(0, 1), Provider: "old-provider", RequestHeaders: http.Header{"User-Agent": {"claude-cli/2.1.9"}}})
	if _, err := db.Exec(`WITH RECURSIVE seq(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM seq WHERE i<1000)
        INSERT INTO history(id, timestamp) SELECT CAST(i AS TEXT), i FROM seq`); err != nil {
		t.Fatal(err)
	}
	latest := RequestRecord{ID: "new", Timestamp: time.Now(), Client: "Codex CLI", ClientVersion: "0.99.0"}
	if err := persist(&latest); err != nil {
		t.Fatal(err)
	}
	old := latest.expired
	if old == nil || old.ID != "old" || old.Provider != "old-provider" || old.Client != "Claude Code CLI" || old.ClientVersion != "2.1.9" || !old.LastVersion {
		t.Fatalf("missing client retention update: %+v", old)
	}
	if _, n := GetRecordsSummary(1, 20, RecordFilters{Client: old.Client}); n != 0 {
		t.Fatal("expired row still matches")
	}
	if slices.Contains(GetFilterOptions().Clients, old.Client) {
		t.Fatal("expired client still selectable")
	}
}
