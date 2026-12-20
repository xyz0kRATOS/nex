// Package slo stores service level objectives and evaluates them from the
// RED rollups.
//
// An SLO covers one service (optionally one operation) over a rolling
// window of 7, 28 or 30 days:
//
//   - availability: a request is good when it did not fail;
//   - latency: a request is good when it took at most ThresholdMs
//     (estimated from the per-minute latency sketches, ±1%).
//
// The SLI is good/total over the window. The error budget is 1-target: the
// share of requests allowed to be bad. Budget remaining is
// 1 - (bad/total)/(1-target) (negative once overspent). A burn rate is
// (bad/total)/(1-target) over a shorter window: 1 means the budget would
// last exactly the SLO window, 14.4 over 1h means 2% of a 30-day budget
// was spent in that hour.
//
// BurnRates is the entry point for alerting.
package slo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// SLO kinds.
const (
	KindAvailability = "availability"
	KindLatency      = "latency"
)

// SLO states.
const (
	StateOK        = "ok"
	StateWarning   = "warning"   // under 25% budget left, or burning fast
	StateExhausted = "exhausted" // budget spent
	StateNoData    = "no_data"
)

// ErrNotFound is returned for unknown SLOs.
var ErrNotFound = errors.New("not found")

// SLO is a stored objective.
type SLO struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Service     string    `json:"service"`
	Operation   string    `json:"operation,omitempty"`
	Kind        string    `json:"kind"`
	Target      float64   `json:"target"`                 // e.g. 0.999
	ThresholdMs float64   `json:"threshold_ms,omitempty"` // latency SLOs
	WindowDays  int       `json:"window_days"`            // 7, 28 or 30
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Window returns the SLO's rolling window.
func (s SLO) Window() time.Duration { return time.Duration(s.WindowDays) * 24 * time.Hour }

// Validate checks an SLO definition.
func (s *SLO) Validate() error {
	s.Name, s.Service, s.Operation = strings.TrimSpace(s.Name), strings.TrimSpace(s.Service), strings.TrimSpace(s.Operation)
	switch {
	case s.Service == "" || len(s.Service) > 200 || len(s.Operation) > 500:
		return errors.New("service is required")
	case s.Kind != KindAvailability && s.Kind != KindLatency:
		return errors.New(`kind must be "availability" or "latency"`)
	case !(s.Target > 0 && s.Target < 1):
		return errors.New("target must be between 0 and 1 (e.g. 0.999)")
	case s.Kind == KindLatency && !(s.ThresholdMs > 0 && s.ThresholdMs < 3.6e6):
		return errors.New("latency SLOs need threshold_ms > 0")
	case s.WindowDays != 7 && s.WindowDays != 28 && s.WindowDays != 30:
		return errors.New("window_days must be 7, 28 or 30")
	}
	if s.Kind == KindAvailability {
		s.ThresholdMs = 0
	}
	if s.Name == "" {
		s.Name = defaultName(*s)
	}
	if utf8.RuneCountInString(s.Name) > 200 {
		return errors.New("name is too long")
	}
	return nil
}

func defaultName(s SLO) string {
	target := fmt.Sprintf("%g%%", s.Target*100)
	subject := s.Service
	if s.Operation != "" {
		subject += " " + s.Operation
	}
	if s.Kind == KindLatency {
		return fmt.Sprintf("%s: %s of requests under %gms", subject, target, s.ThresholdMs)
	}
	return fmt.Sprintf("%s: %s available", subject, target)
}

// badInput marks errors caused by the request (HTTP 400): the API checks
// for a BadRequest() method.
type badInput struct{ error }

func (badInput) BadRequest() bool { return true }

func bad(err error) error {
	if err == nil {
		return nil
	}
	return badInput{err}
}

// ------------------------------------------------------------------ math ---

// Budget is the allowed bad fraction for a target.
func Budget(target float64) float64 { return 1 - target }

// SLI is good/total, or NaN without requests.
func SLI(good, total float64) float64 {
	if total <= 0 {
		return math.NaN()
	}
	return good / total
}

// BurnRate is how fast the budget is spent: the bad fraction divided by the
// budget. 0 without requests.
func BurnRate(good, total, target float64) float64 {
	if total <= 0 || Budget(target) <= 0 {
		return 0
	}
	return ((total - good) / total) / Budget(target)
}

// BudgetRemaining is the fraction of the error budget left (1 = untouched,
// 0 = spent, negative = overspent). 1 without requests.
func BudgetRemaining(good, total, target float64) float64 {
	return 1 - BurnRate(good, total, target)
}

// BurnWindows are the burn-rate windows reported (and used by alerting).
var BurnWindows = []time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour}

// BurnRates is the burn rate over each of BurnWindows.
type BurnRates struct {
	H1  float64 `json:"1h"`
	H6  float64 `json:"6h"`
	H24 float64 `json:"24h"`
}

// sumSince totals buckets that start at or after t.
func sumSince(bs []query.SLOBucket, t time.Time) (good, total float64) {
	for _, b := range bs {
		if !b.Start.Before(t) {
			good += b.Good
			total += b.Total
		}
	}
	return good, total
}

func burnRates(bs []query.SLOBucket, target float64, now time.Time) BurnRates {
	r := make([]float64, len(BurnWindows))
	for i, w := range BurnWindows {
		g, t := sumSince(bs, now.Add(-w))
		r[i] = BurnRate(g, t, target)
	}
	return BurnRates{H1: r[0], H6: r[1], H24: r[2]}
}

// Burndown returns [unix seconds, budget remaining] after each bucket: the
// window's allowed bad requests (budget × total requests in the window)
// minus the bad requests so far. It ends at the window's BudgetRemaining.
// At most maxPoints points; buckets are merged to fit.
func Burndown(bs []query.SLOBucket, target float64, maxPoints int) [][2]float64 {
	var total float64
	for _, b := range bs {
		total += b.Total
	}
	out := [][2]float64{}
	if total <= 0 || len(bs) == 0 {
		return out
	}
	allowed := Budget(target) * total
	per := max(1, (len(bs)+maxPoints-1)/maxPoints)
	var bad float64
	for i, b := range bs {
		bad += b.Total - b.Good
		if (i+1)%per == 0 || i == len(bs)-1 {
			end := b.Start.Add(b.Dur)
			out = append(out, [2]float64{float64(end.Unix()), 1 - bad/allowed})
		}
	}
	return out
}

// ------------------------------------------------------------ evaluation ---

// Source provides request counts (implemented by *query.Engine).
type Source interface {
	SLOCounts(ctx context.Context, service, operation string, latencyMs float64, from, to time.Time) ([]query.SLOBucket, error)
}

// Status is an SLO's current evaluation.
type Status struct {
	SLI             *float64  `json:"sli"` // null without requests
	Good            float64   `json:"good"`
	Total           float64   `json:"total"`
	ErrorBudget     float64   `json:"error_budget"`
	BudgetRemaining float64   `json:"budget_remaining"`
	BurnRates       BurnRates `json:"burn_rates"`
	State           string    `json:"state"`
	From            time.Time `json:"from"`
	To              time.Time `json:"to"`
}

// Evaluate computes an SLO's status at now; with burndown it also returns
// the budget burn-down series.
func Evaluate(ctx context.Context, src Source, s SLO, now time.Time, burndown bool) (Status, [][2]float64, error) {
	from := now.Add(-s.Window())
	bs, err := src.SLOCounts(ctx, s.Service, s.Operation, s.ThresholdMs, from, now)
	if err != nil {
		return Status{}, nil, err
	}
	st := evaluate(bs, s, from, now)
	var bd [][2]float64
	if burndown {
		bd = Burndown(bs, s.Target, 400)
	}
	return st, bd, nil
}

func evaluate(bs []query.SLOBucket, s SLO, from, now time.Time) Status {
	good, total := sumSince(bs, from)
	st := Status{
		Good: good, Total: total, ErrorBudget: Budget(s.Target),
		BudgetRemaining: BudgetRemaining(good, total, s.Target),
		BurnRates:       burnRates(bs, s.Target, now),
		From:            from.UTC(), To: now.UTC(),
	}
	switch {
	case total <= 0:
		st.State = StateNoData
	case st.BudgetRemaining <= 0:
		st.State = StateExhausted
	case st.BudgetRemaining < 0.25 || st.BurnRates.H1 >= 14.4 || st.BurnRates.H6 >= 6:
		st.State = StateWarning
	default:
		st.State = StateOK
	}
	if total > 0 {
		v := SLI(good, total)
		st.SLI = &v
	}
	return st
}

// --------------------------------------------------------------- storage ---

// Service stores SLOs and evaluates them.
type Service struct {
	db  *sql.DB
	src Source
	now func() time.Time
}

// New returns an SLO service over meta.db and a count source.
func New(db *sql.DB, src Source) *Service { return &Service{db: db, src: src, now: time.Now} }

// MaxSLOs bounds stored objectives.
const MaxSLOs = 500

const cols = "id, name, service, operation, kind, target, threshold_ms, window_days, created_at, updated_at"

func scan(sc interface{ Scan(...any) error }) (SLO, error) {
	var s SLO
	var c, u int64
	err := sc.Scan(&s.ID, &s.Name, &s.Service, &s.Operation, &s.Kind, &s.Target, &s.ThresholdMs, &s.WindowDays, &c, &u)
	s.CreatedAt, s.UpdatedAt = time.Unix(0, c).UTC(), time.Unix(0, u).UTC()
	return s, err
}

// List returns all SLOs, optionally for one service.
func (v *Service) List(ctx context.Context, service string) ([]SLO, error) {
	q, args := "SELECT "+cols+" FROM slos", []any{}
	if service != "" {
		q += " WHERE service = ?"
		args = append(args, service)
	}
	rs, err := v.db.QueryContext(ctx, q+" ORDER BY service, name", args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []SLO{}
	for rs.Next() {
		s, err := scan(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rs.Err()
}

// Get returns one SLO.
func (v *Service) Get(ctx context.Context, id int64) (SLO, error) {
	s, err := scan(v.db.QueryRowContext(ctx, "SELECT "+cols+" FROM slos WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return SLO{}, ErrNotFound
	}
	return s, err
}

// Create stores a new SLO.
func (v *Service) Create(ctx context.Context, s SLO, by int64) (SLO, error) {
	if err := s.Validate(); err != nil {
		return SLO{}, bad(err)
	}
	var n int
	if err := v.db.QueryRowContext(ctx, "SELECT count(*) FROM slos").Scan(&n); err != nil {
		return SLO{}, err
	}
	if n >= MaxSLOs {
		return SLO{}, bad(fmt.Errorf("at most %d SLOs", MaxSLOs))
	}
	now := v.now().UnixNano()
	res, err := v.db.ExecContext(ctx, `INSERT INTO slos (name, service, operation, kind, target, threshold_ms, window_days, created_by, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, s.Name, s.Service, s.Operation, s.Kind, s.Target, s.ThresholdMs, s.WindowDays, by, now, now)
	if err != nil {
		return SLO{}, err
	}
	id, _ := res.LastInsertId()
	return v.Get(ctx, id)
}

// Update replaces an SLO's definition.
func (v *Service) Update(ctx context.Context, s SLO) (SLO, error) {
	if err := s.Validate(); err != nil {
		return SLO{}, bad(err)
	}
	res, err := v.db.ExecContext(ctx, `UPDATE slos SET name = ?, service = ?, operation = ?, kind = ?, target = ?, threshold_ms = ?, window_days = ?, updated_at = ? WHERE id = ?`,
		s.Name, s.Service, s.Operation, s.Kind, s.Target, s.ThresholdMs, s.WindowDays, v.now().UnixNano(), s.ID)
	if err != nil {
		return SLO{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return SLO{}, ErrNotFound
	}
	return v.Get(ctx, s.ID)
}

// Delete removes an SLO.
func (v *Service) Delete(ctx context.Context, id int64) error {
	res, err := v.db.ExecContext(ctx, "DELETE FROM slos WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Evaluate computes one SLO's status (and burn-down when asked).
func (v *Service) Evaluate(ctx context.Context, s SLO, burndown bool) (Status, [][2]float64, error) {
	return Evaluate(ctx, v.src, s, v.now(), burndown)
}

// BurnRates returns the current 1h/6h/24h burn rates of an SLO, for alert
// rules. It reads only the last 24 hours of 1-minute rollups.
func (v *Service) BurnRates(ctx context.Context, id int64) (BurnRates, error) {
	s, err := v.Get(ctx, id)
	if err != nil {
		return BurnRates{}, err
	}
	now := v.now()
	bs, err := v.src.SLOCounts(ctx, s.Service, s.Operation, s.ThresholdMs, now.Add(-BurnWindows[len(BurnWindows)-1]), now)
	if err != nil {
		return BurnRates{}, err
	}
	return burnRates(bs, s.Target, now), nil
}
