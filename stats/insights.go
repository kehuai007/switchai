package stats

import (
	"database/sql"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"switchai/logger"
)

// Prices are immutable. Each attempt references the version chosen when the
// request settled, so backdated prices cannot reprice previous requests.
const insightSchema = `
CREATE TABLE IF NOT EXISTS price_versions(
 id INTEGER PRIMARY KEY, provider_id TEXT NOT NULL, model TEXT NOT NULL,
 effective_ms INTEGER NOT NULL, currency TEXT NOT NULL,
 input REAL NOT NULL, output REAL NOT NULL, cache_read REAL NOT NULL, cache_write REAL NOT NULL,
 UNIQUE(provider_id,model,effective_ms)
);
CREATE TABLE IF NOT EXISTS plan_payments(
 id INTEGER PRIMARY KEY AUTOINCREMENT, provider_id TEXT NOT NULL, day TEXT NOT NULL, currency TEXT NOT NULL, amount REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS observed_days(day TEXT PRIMARY KEY) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS insight_attempts(
 request_id TEXT NOT NULL, seq INTEGER NOT NULL, day TEXT NOT NULL,
 provider_id TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL,
 accepted INTEGER NOT NULL, final_status INTEGER NOT NULL, counting INTEGER NOT NULL,
 first_ms INTEGER NOT NULL, duration_ms INTEGER NOT NULL,
 input INTEGER NOT NULL, output INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL,
 price_id INTEGER REFERENCES price_versions(id),
 PRIMARY KEY(request_id,seq)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS insight_day ON insight_attempts(day);
`

type Price struct {
	ID          int64   `json:"id"`
	ProviderID  string  `json:"provider_id"`
	Model       string  `json:"model"`
	EffectiveMS int64   `json:"effective_ms"`
	Currency    string  `json:"currency"`
	Input       float64 `json:"input"`
	Output      float64 `json:"output"`
	CacheRead   float64 `json:"cache_read"`
	CacheWrite  float64 `json:"cache_write"`
}
type Payment struct {
	ID         int64   `json:"id"`
	ProviderID string  `json:"provider_id"`
	Day        string  `json:"day"`
	Currency   string  `json:"currency"`
	Amount     float64 `json:"amount"`
}

func validMoney(provider, currency string, values ...float64) bool {
	if provider == "" || (currency != "CNY" && currency != "USD") {
		return false
	}
	for _, v := range values {
		if v < 0 || v > 1e9 || math.IsNaN(v) {
			return false
		}
	}
	return true
}
func AddPrice(p Price) error {
	p.Model = strings.TrimSpace(p.Model)
	if p.EffectiveMS < 1 || p.EffectiveMS > 253402300799999 || p.Model == "" || len(p.Model) > 512 || !validMoney(p.ProviderID, p.Currency, p.Input, p.Output, p.CacheRead, p.CacheWrite) {
		return errors.New("请检查模型、币种、非负单价和生效时间")
	}
	if db == nil {
		return ErrUsageUnavailable
	}
	res, err := db.Exec(`INSERT INTO price_versions(provider_id,model,effective_ms,currency,input,output,cache_read,cache_write) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, p.ProviderID, p.Model, p.EffectiveMS, p.Currency, p.Input, p.Output, p.CacheRead, p.CacheWrite)
	if err != nil {
		return ErrUsageUnavailable
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("同一生效时间已有报价，请选择其他时间")
	}
	return nil
}
func AddPayment(p Payment) error {
	if _, err := time.Parse(time.DateOnly, p.Day); err != nil || p.Amount <= 0 || !validMoney(p.ProviderID, p.Currency, p.Amount) {
		return errors.New("请检查付款日期、币种和金额")
	}
	if db == nil {
		return ErrUsageUnavailable
	}
	_, err := db.Exec("INSERT INTO plan_payments(provider_id,day,currency,amount) VALUES(?,?,?,?)", p.ProviderID, p.Day, p.Currency, p.Amount)
	if err != nil {
		return ErrUsageUnavailable
	}
	return nil
}
func DeletePayment(id int64) error {
	if db == nil {
		return ErrUsageUnavailable
	}
	res, err := db.Exec("DELETE FROM plan_payments WHERE id=?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("未找到付款记录")
	}
	return nil
}

type Tokens struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
}
type Attempt struct {
	ProviderID, Provider, Model string
	AtMS                        int64
	Success                     bool
	Tokens                      Tokens
}
type Outcome struct {
	RequestID           string
	Status              int
	DurationMS, FirstMS int64
	Counting            bool
	Attempts            []Attempt
}
type executor interface {
	Exec(string, ...any) (sql.Result, error)
}

// Exactly one final status per request. seq=0 means no upstream was called.
func saveOutcome(tx executor, o Outcome, at time.Time) error {
	if o.RequestID == "" {
		return nil
	}
	day := at.Format(time.DateOnly)
	seq := 1
	if len(o.Attempts) == 0 {
		o.Attempts = []Attempt{{}}
		seq = 0
	}
	for i, a := range o.Attempts {
		final := 0
		var first, elapsed int64
		if i == len(o.Attempts)-1 {
			final = o.Status
			first = o.FirstMS
			elapsed = o.DurationMS
		}
		t := a.Tokens
		if o.Counting {
			t = Tokens{}
		}
		_, err := tx.Exec(`INSERT INTO insight_attempts VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,
    (SELECT id FROM price_versions WHERE provider_id=? AND model=? AND effective_ms<=? ORDER BY effective_ms DESC LIMIT 1))`,
			o.RequestID, seq+i, day, a.ProviderID, a.Provider, a.Model, a.Success, final, o.Counting, first, elapsed,
			max(0, t.Input), max(0, t.Output), max(0, t.CacheRead), max(0, t.CacheWrite), a.ProviderID, a.Model, a.AtMS)
		if err != nil {
			return err
		}
	}
	return nil
}

// Diagnostics must never discard a usage or quota update.
func (r *KeyReservation) SetOutcome(o Outcome) { r.outcome = &o }
func (r *KeyReservation) saveInsights(tx *sql.Tx, now time.Time) {
	if r.outcome == nil {
		return
	}
	if _, err := tx.Exec("SAVEPOINT metrics"); err != nil {
		return
	}
	if err := saveOutcome(tx, *r.outcome, now); err != nil {
		_, _ = tx.Exec("ROLLBACK TO metrics")
		logger.Error("record route metrics: %v", err)
	}
	_, _ = tx.Exec("RELEASE metrics")
}

// Failures before headers have no existing usage transaction.
func RecordFailedOutcome(o Outcome) {
	if db == nil {
		return
	}
	if err := resetInTransaction(func(tx *sql.Tx) error { return saveOutcome(tx, o, time.Now()) }); err != nil {
		logger.Error("record failed route: %v", err)
	}
}
func observeDay(day string) error {
	_, err := db.Exec("INSERT OR IGNORE INTO observed_days(day) VALUES(?)", day)
	return err
}
func retainInsights(now time.Time) error {
	cutoff := now.AddDate(0, 0, -119).Format(time.DateOnly)
	if _, err := db.Exec("DELETE FROM insight_attempts WHERE day<?", cutoff); err != nil {
		return err
	}
	if _, err := db.Exec("DELETE FROM observed_days WHERE day<?", cutoff); err != nil {
		return err
	}
	return observeDay(now.Format(time.DateOnly))
}

type Performance struct {
	Requests     int     `json:"requests"`
	Successes    int     `json:"successes"`
	Attempts     int     `json:"attempts"`
	Accepted     int     `json:"accepted"`
	Canceled     int     `json:"canceled"`
	Counting     int     `json:"counting"`
	Samples      int     `json:"samples"`
	P50MS        float64 `json:"p50_ms"`
	P95MS        int64   `json:"p95_ms"`
	SpeedSamples int     `json:"speed_samples"`
	TPS          float64 `json:"tps"`
	first        []int64
	output, span int64
}
type TargetPerformance struct {
	ProviderID string `json:"provider_id"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Performance
}
type Bill struct {
	Price
	Provider string  `json:"provider"`
	Tokens   Tokens  `json:"tokens"`
	Priced   int     `json:"priced"`
	Free     int     `json:"free"`
	Unpriced int     `json:"unpriced"`
	Amount   float64 `json:"amount"`
}
type CalendarDay struct {
	Day      string `json:"day"`
	Known    bool   `json:"known"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
}
type Insights struct {
	Summary  Performance         `json:"summary"`
	Targets  []TargetPerformance `json:"targets"`
	Calendar []CalendarDay       `json:"calendar"`
	Bills    []Bill              `json:"bills"`
	Prices   []Price             `json:"prices"`
	Payments []Payment           `json:"payments"`
}

func (m *Performance) add(seq, status int, ok, count bool, first, duration int64, output int) {
	if count {
		if status != 0 {
			m.Counting++
		}
		return
	}
	if seq > 0 {
		m.Attempts++
		if ok {
			m.Accepted++
		}
	}
	if status == 0 {
		return
	}
	m.Requests++
	if status == 499 {
		m.Canceled++
	}
	if status < 200 || status >= 300 {
		return
	}
	m.Successes++
	if first <= 0 || duration <= first {
		return
	}
	m.first = append(m.first, first)
	if output >= 8 {
		m.SpeedSamples++
		m.output += int64(output)
		m.span += duration - first
	}
}
func (m *Performance) finish() {
	n := len(m.first)
	m.Samples = n
	if n > 0 {
		sort.Slice(m.first, func(i, j int) bool { return m.first[i] < m.first[j] })
		m.P50MS = (float64(m.first[(n-1)/2]) + float64(m.first[n/2])) / 2
		m.P95MS = m.first[(95*n+99)/100-1]
		m.first = nil
	}
	if m.span > 0 {
		m.TPS = float64(m.output) * 1000 / float64(m.span)
	}
}

func GetInsights(days int) (Insights, error) { return getInsights(days, time.Now()) }

func getInsights(days int, now time.Time) (Insights, error) {
	var report Insights
	if db == nil {
		return report, ErrUsageUnavailable
	}
	if days != 1 && days != 7 && days != 30 {
		return report, errors.New("invalid range")
	}
	start, end := now.AddDate(0, 0, 1-days).Format(time.DateOnly), now.Format(time.DateOnly)
	source := db
	if stats != nil && stats.ownerDB == db && stats.reportDB != nil {
		source = stats.reportDB
	}
	tx, err := source.Begin()
	if err != nil {
		return report, err
	}
	defer tx.Rollback()
	if err = report.readPrices(tx, start, end); err != nil {
		return report, err
	}
	if err = report.readCalendar(tx, now); err != nil {
		return report, err
	}
	if err = report.readAttempts(tx, start, end); err != nil {
		return report, err
	}
	if err = tx.Commit(); err != nil {
		return report, err
	}
	report.Summary.finish()
	for i := range report.Targets {
		report.Targets[i].finish()
	}
	sort.SliceStable(report.Targets, func(i, j int) bool { return report.Targets[i].Attempts > report.Targets[j].Attempts })
	return report, nil
}

func (r *Insights) readPrices(tx *sql.Tx, start, end string) error {
	rows, err := tx.Query(`SELECT id,provider_id,model,effective_ms,currency,input,output,cache_read,cache_write FROM price_versions ORDER BY effective_ms DESC,id DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p Price
		if err = rows.Scan(&p.ID, &p.ProviderID, &p.Model, &p.EffectiveMS, &p.Currency, &p.Input, &p.Output, &p.CacheRead, &p.CacheWrite); err != nil {
			return err
		}
		r.Prices = append(r.Prices, p)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query("SELECT id,provider_id,day,currency,amount FROM plan_payments WHERE day BETWEEN ? AND ? ORDER BY day DESC,id DESC", start, end)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p Payment
		if err = rows.Scan(&p.ID, &p.ProviderID, &p.Day, &p.Currency, &p.Amount); err != nil {
			return err
		}
		r.Payments = append(r.Payments, p)
	}
	return rows.Err()
}

func (r *Insights) readCalendar(tx *sql.Tx, now time.Time) error {
	idx := make(map[string]int)
	for i := 119; i >= 0; i-- {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		idx[day] = len(r.Calendar)
		r.Calendar = append(r.Calendar, CalendarDay{Day: day})
	}
	rows, err := tx.Query(`SELECT date,SUM(request_count),SUM(total_tokens) FROM (
    SELECT date,request_count,total_tokens FROM model_hourly_stats WHERE date BETWEEN ? AND ?
    UNION ALL SELECT day,0,0 FROM observed_days
 ) GROUP BY date`, r.Calendar[0].Day, r.Calendar[119].Day)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		d := CalendarDay{Known: true}
		if err = rows.Scan(&d.Day, &d.Requests, &d.Tokens); err != nil {
			return err
		}
		if i, ok := idx[d.Day]; ok {
			r.Calendar[i] = d
		}
	}
	return rows.Err()
}

func (r *Insights) readAttempts(tx *sql.Tx, start, end string) error {
	prices := make(map[int64]Price)
	for _, p := range r.Prices {
		prices[p.ID] = p
	}
	targets := map[[2]string]int{}
	type key struct {
		id, model string
		price     int64
	}
	bills := map[key]int{}
	rows, err := tx.Query(`SELECT seq,provider_id,provider,model,accepted,final_status,counting,first_ms,duration_ms,
 input,output,cache_read,cache_write,COALESCE(price_id,0) FROM insight_attempts WHERE day BETWEEN ? AND ?`, start, end)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq, status int
		var success, count bool
		var providerID, provider, model string
		var first, duration, pid int64
		var t Tokens
		if err = rows.Scan(&seq, &providerID, &provider, &model, &success, &status, &count, &first, &duration, &t.Input, &t.Output, &t.CacheRead, &t.CacheWrite, &pid); err != nil {
			return err
		}
		r.Summary.add(seq, status, success, count, first, duration, t.Output)
		if seq == 0 || count {
			continue
		}
		target := [2]string{providerID, model}
		i, ok := targets[target]
		if !ok {
			i = len(r.Targets)
			targets[target] = i
			r.Targets = append(r.Targets, TargetPerformance{ProviderID: providerID, Provider: provider, Model: model})
		}
		r.Targets[i].add(seq, status, success, count, first, duration, t.Output)
		if t == (Tokens{}) {
			continue
		}
		k := key{providerID, model, pid}
		b, ok := bills[k]
		if !ok {
			b = len(r.Bills)
			bills[k] = b
			price := prices[pid]
			price.ProviderID = providerID
			price.Model = model
			r.Bills = append(r.Bills, Bill{Price: price, Provider: provider})
		}
		bill := &r.Bills[b]
		bill.Tokens.Input += t.Input
		bill.Tokens.Output += t.Output
		bill.Tokens.CacheRead += t.CacheRead
		bill.Tokens.CacheWrite += t.CacheWrite
		if bill.ID == 0 {
			bill.Unpriced++
		} else {
			bill.Priced++
			if bill.Input+bill.Output+bill.CacheRead+bill.CacheWrite == 0 {
				bill.Free++
			}
		}
	}
	for i := range r.Bills {
		b := &r.Bills[i]
		t := b.Tokens
		b.Amount = (b.Input*float64(t.Input) + b.Output*float64(t.Output) + b.CacheRead*float64(t.CacheRead) + b.CacheWrite*float64(t.CacheWrite)) / 1e6
	}
	return rows.Err()
}
