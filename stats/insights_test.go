package stats

import (
	"math"
	"testing"
	"time"
)

func TestInsightsOutcomeAndPriceVersions(t *testing.T) {
	defer setupTestDB(t)()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.Local)
	p := Price{ProviderID: "b", Model: "vision", Currency: "CNY", EffectiveMS: now.Add(-time.Hour).UnixMilli(), Input: 3, Output: 12, CacheRead: 0.3, CacheWrite: 4}
	if err := AddPrice(p); err != nil {
		t.Fatal(err)
	}
	if AddPrice(p) == nil {
		t.Fatal("duplicate price accepted")
	}
	save := func(id string, first, duration int64, output, status int, count bool) {
		o := Outcome{RequestID: id, Status: status, FirstMS: first, DurationMS: duration, Counting: count, Attempts: []Attempt{
			{ProviderID: "a", Provider: "Text", Model: "text", AtMS: now.UnixMilli()},
			{ProviderID: "b", Provider: "Vision", Model: "vision", AtMS: now.UnixMilli(), Success: status == 200, Tokens: Tokens{Input: 600, Output: output, CacheRead: 400, CacheWrite: 100}},
		}}
		if err := saveOutcome(db, o, now); err != nil {
			t.Fatal(err)
		}
	}
	save("one", 100, 1100, 20, 200, false)
	save("two", 300, 2300, 40, 200, false)
	save("three", 400, 1400, 2, 200, false)
	save("cancel", 120, 2300, 12, 499, false)
	save("count", 100, 200, 30, 200, true)
	save("zero", 0, 2000, 20, 200, false)
	save("invalid", 500, 500, 20, 200, false)
	report, err := getInsights(7, now)
	if err != nil {
		t.Fatal(err)
	}
	m := report.Summary
	if m.Requests != 6 || m.Successes != 5 || m.Attempts != 12 || m.Accepted != 5 || m.Canceled != 1 || m.Counting != 1 || m.Samples != 3 || m.P50MS != 300 || m.P95MS != 400 || m.SpeedSamples != 2 || m.TPS != 20 {
		t.Fatalf("%+v", m)
	}
	if len(report.Bills) != 1 {
		t.Fatal(report.Bills)
	}
	bill := report.Bills[0]
	want := (600*3*6 + 114*12 + 400*0.3*6 + 100*4*6) / 1e6
	if math.Abs(bill.Amount-want) > 1e-12 || bill.Currency != "CNY" || bill.Priced != 6 {
		t.Fatal(bill, want)
	}
	p.EffectiveMS = now.Add(-time.Minute).UnixMilli()
	p.Input, p.Output, p.CacheRead, p.CacheWrite = 0, 0, 0, 0
	if err := AddPrice(p); err != nil {
		t.Fatal(err)
	}
	save("free", 120, 220, 12, 200, false)
	p.Model = "other"
	p.EffectiveMS = now.Add(time.Hour).UnixMilli()
	if err := AddPrice(p); err != nil {
		t.Fatal(err)
	}
	if err := saveOutcome(db, Outcome{RequestID: "unpriced", Status: 200, Attempts: []Attempt{{ProviderID: "b", Model: "other", Success: true, AtMS: now.UnixMilli(), Tokens: Tokens{Input: 23}}}}, now); err != nil {
		t.Fatal(err)
	}
	report, err = getInsights(1, now)
	if err != nil || len(report.Bills) != 3 {
		t.Fatal(err, report.Bills)
	}
	var priced, free, unpriced int
	var total float64
	for _, b := range report.Bills {
		priced += b.Priced
		free += b.Free
		unpriced += b.Unpriced
		total += b.Amount
	}
	if priced != 7 || free != 1 || unpriced != 1 || math.Abs(total-want) > 1e-12 {
		t.Fatal(report.Bills)
	}
	if err := ResetProviderStats("b"); err != nil {
		t.Fatal(err)
	}
	report, err = getInsights(1, now)
	if err != nil || len(report.Bills) != 0 || report.Summary.Requests != 0 || report.Summary.Attempts != 7 {
		t.Fatal(report, err)
	}
}

func TestCalendarCoverageAndPlan(t *testing.T) {
	defer setupTestDB(t)()
	now := time.Now()
	day := now.Format(time.DateOnly)
	if err := observeDay(day); err != nil {
		t.Fatal(err)
	}
	r, err := getInsights(7, now)
	if err != nil || len(r.Calendar) != 120 || r.Calendar[118].Known || !r.Calendar[119].Known || r.Calendar[119].Requests != 0 {
		t.Fatal("missing dates must differ from observed idle days", err)
	}
	RecordUsage("p", "provider", "m", "a", "stream", "claude", 10, 3, 2, 1, 50, 0, "k", "localhost")
	if err := AddPayment(Payment{ProviderID: "p", Currency: "USD", Day: day, Amount: 9.95}); err != nil {
		t.Fatal(err)
	}
	r, err = getInsights(7, now)
	if err != nil || r.Calendar[119].Tokens != 16 || len(r.Payments) != 1 || len(r.Bills) != 0 {
		t.Fatal(err, r.Calendar[119], r.Payments)
	}
	if err := ResetStats(); err != nil {
		t.Fatal(err)
	}
	r, err = getInsights(7, now)
	if err != nil || r.Calendar[119].Tokens != 0 || len(r.Payments) != 0 {
		t.Fatal("reset", err)
	}
}
