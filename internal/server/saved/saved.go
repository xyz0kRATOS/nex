// Package saved stores user-owned dashboard objects in meta.db: saved log
// searches and custom dashboards.
//
// Visibility: an object is visible to its owner and, when shared, to
// everyone (including read tokens). Any signed-in user may create private
// objects; only admins may create or edit shared ones. Owners may delete
// their own objects; admins may delete any.
package saved

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrNotFound is returned for unknown or invisible objects.
var ErrNotFound = errors.New("not found")

// ErrForbidden is returned when the caller may not change an object.
var ErrForbidden = errors.New("forbidden")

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

// Caller identifies who is acting. UserID 0 means a token (read only,
// shared objects only).
type Caller struct {
	UserID int64
	Admin  bool
}

// Repo reads and writes saved searches and dashboards.
type Repo struct{ db *sql.DB }

// New returns a Repo over meta.db.
func New(db *sql.DB) *Repo { return &Repo{db: db} }

// Limits on stored objects.
const (
	MaxName       = 200
	MaxQuery      = 4000
	MaxPanels     = 50
	MaxSpecBytes  = 64 << 10
	MaxPerOwner   = 500
	maxPanelField = 1000
)

// ------------------------------------------------------- saved searches ---

// Search is a saved log search.
type Search struct {
	ID        int64     `json:"id"`
	OwnerID   int64     `json:"owner_id"`
	Name      string    `json:"name"`
	Query     string    `json:"query"`
	Range     string    `json:"range,omitempty"` // relative, e.g. "1h"
	From      int64     `json:"from,omitempty"`  // absolute, unix ms
	To        int64     `json:"to,omitempty"`
	Shared    bool      `json:"shared"`
	Mine      bool      `json:"mine"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

var relRange = regexp.MustCompile(`^[0-9]{1,4}[smhd]$`)

func (s *Search) validate() error {
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" || utf8.RuneCountInString(s.Name) > MaxName {
		return fmt.Errorf("name is required (at most %d characters)", MaxName)
	}
	if len(s.Query) > MaxQuery {
		return fmt.Errorf("query is too long (at most %d bytes)", MaxQuery)
	}
	if s.Range != "" && !relRange.MatchString(s.Range) {
		return errors.New(`range must look like "15m", "1h" or "7d"`)
	}
	if (s.From != 0 || s.To != 0) && (s.From <= 0 || s.To <= s.From) {
		return errors.New("from must be before to")
	}
	return nil
}

func canWrite(c Caller, owner int64, shared bool) bool {
	if c.UserID == 0 {
		return false
	}
	if shared {
		return c.Admin
	}
	return owner == c.UserID
}

// Searches lists the caller's own and shared searches, by name.
func (r *Repo) Searches(ctx context.Context, c Caller) ([]Search, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT id, owner_id, name, query, range_rel, from_ms, to_ms, shared, created_at, updated_at
		FROM saved_searches WHERE shared = 1 OR owner_id = ? ORDER BY name COLLATE NOCASE, id`, c.UserID)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Search{}
	for rs.Next() {
		var s Search
		var created, updated int64
		if err := rs.Scan(&s.ID, &s.OwnerID, &s.Name, &s.Query, &s.Range, &s.From, &s.To, &s.Shared, &created, &updated); err != nil {
			return nil, err
		}
		s.CreatedAt, s.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
		s.Mine = c.UserID != 0 && s.OwnerID == c.UserID
		out = append(out, s)
	}
	return out, rs.Err()
}

func (r *Repo) countOwned(ctx context.Context, table string, owner int64) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE owner_id = ?", owner).Scan(&n)
	return n, err
}

// CreateSearch stores a new search owned by the caller.
func (r *Repo) CreateSearch(ctx context.Context, c Caller, s Search) (Search, error) {
	if err := s.validate(); err != nil {
		return Search{}, bad(err)
	}
	if !canWrite(c, c.UserID, s.Shared) {
		return Search{}, ErrForbidden
	}
	if n, err := r.countOwned(ctx, "saved_searches", c.UserID); err != nil {
		return Search{}, err
	} else if n >= MaxPerOwner {
		return Search{}, bad(fmt.Errorf("at most %d saved searches per user", MaxPerOwner))
	}
	now := time.Now()
	res, err := r.db.ExecContext(ctx, `INSERT INTO saved_searches (owner_id, name, query, range_rel, from_ms, to_ms, shared, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)`, c.UserID, s.Name, s.Query, s.Range, s.From, s.To, s.Shared, now.UnixNano(), now.UnixNano())
	if err != nil {
		return Search{}, err
	}
	s.ID, _ = res.LastInsertId()
	s.OwnerID, s.Mine = c.UserID, true
	s.CreatedAt, s.UpdatedAt = now.UTC(), now.UTC()
	return s, nil
}

func (r *Repo) owner(ctx context.Context, table string, id int64) (owner int64, shared bool, err error) {
	err = r.db.QueryRowContext(ctx, "SELECT owner_id, shared FROM "+table+" WHERE id = ?", id).Scan(&owner, &shared)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, ErrNotFound
	}
	return owner, shared, err
}

// authorize checks the caller may change (or delete) an existing object.
func (r *Repo) authorize(ctx context.Context, c Caller, table string, id int64, deleting bool) error {
	owner, shared, err := r.owner(ctx, table, id)
	if err != nil {
		return err
	}
	if !shared && owner != c.UserID {
		return ErrNotFound // private objects of others are invisible
	}
	if c.UserID == 0 {
		return ErrForbidden
	}
	if owner == c.UserID && (!shared || c.Admin || deleting) || c.Admin && shared {
		return nil
	}
	return ErrForbidden
}

// UpdateSearch replaces a search's fields.
func (r *Repo) UpdateSearch(ctx context.Context, c Caller, s Search) (Search, error) {
	if err := s.validate(); err != nil {
		return Search{}, bad(err)
	}
	if err := r.authorize(ctx, c, "saved_searches", s.ID, false); err != nil {
		return Search{}, err
	}
	if s.Shared && !c.Admin {
		return Search{}, ErrForbidden
	}
	now := time.Now()
	if _, err := r.db.ExecContext(ctx, `UPDATE saved_searches SET name = ?, query = ?, range_rel = ?, from_ms = ?, to_ms = ?, shared = ?, updated_at = ? WHERE id = ?`,
		s.Name, s.Query, s.Range, s.From, s.To, s.Shared, now.UnixNano(), s.ID); err != nil {
		return Search{}, err
	}
	all, err := r.Searches(ctx, c)
	if err != nil {
		return Search{}, err
	}
	for _, x := range all {
		if x.ID == s.ID {
			return x, nil
		}
	}
	return Search{}, ErrNotFound
}

// DeleteSearch removes a search.
func (r *Repo) DeleteSearch(ctx context.Context, c Caller, id int64) error {
	if err := r.authorize(ctx, c, "saved_searches", id, true); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, "DELETE FROM saved_searches WHERE id = ?", id)
	return err
}

// ----------------------------------------------------------- dashboards ---

// Panel is one dashboard tile. Exactly one source block matches Type:
// "metric" (a /metrics/query), "red" (a service's rate, errors or
// latency), "logs" (log search count over time); "stat" shows a single
// reduced number from the block named by Stat.Source.
type Panel struct {
	ID     string       `json:"id"`
	Title  string       `json:"title"`
	Type   string       `json:"type"`
	W      int          `json:"w"` // grid columns, 1-12
	H      int          `json:"h"` // grid rows, 1-6
	Metric *MetricPanel `json:"metric,omitempty"`
	RED    *REDPanel    `json:"red,omitempty"`
	Logs   *LogsPanel   `json:"logs,omitempty"`
	Stat   *StatPanel   `json:"stat,omitempty"`
}

// MetricPanel mirrors /metrics/query parameters.
type MetricPanel struct {
	Name    string            `json:"name"`
	Service string            `json:"service,omitempty"`
	Agg     string            `json:"agg,omitempty"`
	GroupBy string            `json:"group_by,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
}

// REDPanel shows one service's request rate, error rate or latency.
type REDPanel struct {
	Service   string `json:"service"`
	Operation string `json:"operation,omitempty"`
	Show      string `json:"show"` // rate, errors, latency
}

// LogsPanel counts log records matching a search over time.
type LogsPanel struct {
	Query string `json:"q"`
}

// StatPanel reduces a source series to one number.
type StatPanel struct {
	Source string `json:"source"` // metric, red, logs
	Reduce string `json:"reduce"` // last, avg, sum, min, max
}

// Spec is a dashboard's content.
type Spec struct {
	Panels []Panel `json:"panels"`
	// Range is an optional default time range, e.g. "6h".
	Range string `json:"range,omitempty"`
}

// Dashboard is a stored dashboard.
type Dashboard struct {
	ID        int64     `json:"id"`
	OwnerID   int64     `json:"owner_id"`
	Name      string    `json:"name"`
	Shared    bool      `json:"shared"`
	Mine      bool      `json:"mine"`
	Spec      Spec      `json:"spec"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

var (
	panelTypes = map[string]bool{"metric": true, "red": true, "logs": true, "stat": true}
	redShows   = map[string]bool{"rate": true, "errors": true, "latency": true}
	reducers   = map[string]bool{"last": true, "avg": true, "sum": true, "min": true, "max": true}
	aggs       = map[string]bool{"": true, "avg": true, "min": true, "max": true, "sum": true, "last": true, "rate": true}
	panelID    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
)

func long(ss ...string) bool {
	for _, s := range ss {
		if len(s) > maxPanelField {
			return true
		}
	}
	return false
}

// Validate checks a dashboard spec and clamps panel sizes.
func (s *Spec) Validate() error {
	if len(s.Panels) > MaxPanels {
		return fmt.Errorf("at most %d panels", MaxPanels)
	}
	if s.Range != "" && !relRange.MatchString(s.Range) {
		return errors.New(`range must look like "15m", "1h" or "7d"`)
	}
	seen := map[string]bool{}
	for i := range s.Panels {
		p := &s.Panels[i]
		where := fmt.Sprintf("panel %d", i+1)
		if !panelID.MatchString(p.ID) || seen[p.ID] {
			return fmt.Errorf("%s: id must be unique, 1-40 letters, digits, _ or -", where)
		}
		seen[p.ID] = true
		if !panelTypes[p.Type] {
			return fmt.Errorf("%s: type must be metric, red, logs or stat", where)
		}
		if utf8.RuneCountInString(p.Title) > MaxName {
			return fmt.Errorf("%s: title is too long", where)
		}
		p.W, p.H = min(max(p.W, 1), 12), min(max(p.H, 1), 6)
		source := p.Type
		if p.Type == "stat" {
			if p.Stat == nil || !reducers[p.Stat.Reduce] || p.Stat.Source == "stat" || !panelTypes[p.Stat.Source] {
				return fmt.Errorf("%s: stat needs source (metric, red or logs) and reduce (last, avg, sum, min, max)", where)
			}
			source = p.Stat.Source
		}
		switch source {
		case "metric":
			if p.Metric == nil || p.Metric.Name == "" || !aggs[p.Metric.Agg] || len(p.Metric.Labels) > 20 ||
				long(p.Metric.Name, p.Metric.Service, p.Metric.GroupBy) {
				return fmt.Errorf("%s: metric needs a name and a valid agg", where)
			}
			for k, v := range p.Metric.Labels {
				if long(k, v) {
					return fmt.Errorf("%s: label too long", where)
				}
			}
		case "red":
			if p.RED == nil || p.RED.Service == "" || !redShows[p.RED.Show] || long(p.RED.Service, p.RED.Operation) {
				return fmt.Errorf("%s: red needs a service and show (rate, errors or latency)", where)
			}
		case "logs":
			if p.Logs == nil || len(p.Logs.Query) > MaxQuery {
				return fmt.Errorf("%s: logs needs a query", where)
			}
		}
	}
	if s.Panels == nil {
		s.Panels = []Panel{}
	}
	return nil
}

func validateDashboard(d *Dashboard) ([]byte, error) {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" || utf8.RuneCountInString(d.Name) > MaxName {
		return nil, fmt.Errorf("name is required (at most %d characters)", MaxName)
	}
	if err := d.Spec.Validate(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(d.Spec)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxSpecBytes {
		return nil, fmt.Errorf("dashboard is too large (at most %d KiB)", MaxSpecBytes>>10)
	}
	return b, nil
}

func scanDashboard(sc interface{ Scan(...any) error }, c Caller) (Dashboard, error) {
	var d Dashboard
	var spec string
	var created, updated int64
	if err := sc.Scan(&d.ID, &d.OwnerID, &d.Name, &d.Shared, &spec, &created, &updated); err != nil {
		return d, err
	}
	_ = json.Unmarshal([]byte(spec), &d.Spec)
	if d.Spec.Panels == nil {
		d.Spec.Panels = []Panel{}
	}
	d.CreatedAt, d.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	d.Mine = c.UserID != 0 && d.OwnerID == c.UserID
	return d, nil
}

const dashCols = "id, owner_id, name, shared, spec, created_at, updated_at"

// Dashboards lists the caller's own and shared dashboards, by name.
func (r *Repo) Dashboards(ctx context.Context, c Caller) ([]Dashboard, error) {
	rs, err := r.db.QueryContext(ctx, "SELECT "+dashCols+" FROM dashboards WHERE shared = 1 OR owner_id = ? ORDER BY name COLLATE NOCASE, id", c.UserID)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Dashboard{}
	for rs.Next() {
		d, err := scanDashboard(rs, c)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rs.Err()
}

// Dashboard returns one visible dashboard.
func (r *Repo) Dashboard(ctx context.Context, c Caller, id int64) (Dashboard, error) {
	d, err := scanDashboard(r.db.QueryRowContext(ctx, "SELECT "+dashCols+" FROM dashboards WHERE id = ? AND (shared = 1 OR owner_id = ?)", id, c.UserID), c)
	if errors.Is(err, sql.ErrNoRows) {
		return Dashboard{}, ErrNotFound
	}
	return d, err
}

// CreateDashboard stores a new dashboard owned by the caller.
func (r *Repo) CreateDashboard(ctx context.Context, c Caller, d Dashboard) (Dashboard, error) {
	spec, err := validateDashboard(&d)
	if err != nil {
		return Dashboard{}, bad(err)
	}
	if !canWrite(c, c.UserID, d.Shared) {
		return Dashboard{}, ErrForbidden
	}
	if n, err := r.countOwned(ctx, "dashboards", c.UserID); err != nil {
		return Dashboard{}, err
	} else if n >= MaxPerOwner {
		return Dashboard{}, bad(fmt.Errorf("at most %d dashboards per user", MaxPerOwner))
	}
	now := time.Now().UnixNano()
	res, err := r.db.ExecContext(ctx, "INSERT INTO dashboards (owner_id, name, shared, spec, created_at, updated_at) VALUES (?,?,?,?,?,?)",
		c.UserID, d.Name, d.Shared, string(spec), now, now)
	if err != nil {
		return Dashboard{}, err
	}
	id, _ := res.LastInsertId()
	return r.Dashboard(ctx, c, id)
}

// UpdateDashboard replaces a dashboard's name, sharing and content.
func (r *Repo) UpdateDashboard(ctx context.Context, c Caller, d Dashboard) (Dashboard, error) {
	spec, err := validateDashboard(&d)
	if err != nil {
		return Dashboard{}, bad(err)
	}
	if err := r.authorize(ctx, c, "dashboards", d.ID, false); err != nil {
		return Dashboard{}, err
	}
	if d.Shared && !c.Admin {
		return Dashboard{}, ErrForbidden
	}
	if _, err := r.db.ExecContext(ctx, "UPDATE dashboards SET name = ?, shared = ?, spec = ?, updated_at = ? WHERE id = ?",
		d.Name, d.Shared, string(spec), time.Now().UnixNano(), d.ID); err != nil {
		return Dashboard{}, err
	}
	return r.Dashboard(ctx, c, d.ID)
}

// DeleteDashboard removes a dashboard.
func (r *Repo) DeleteDashboard(ctx context.Context, c Caller, id int64) error {
	if err := r.authorize(ctx, c, "dashboards", id, true); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, "DELETE FROM dashboards WHERE id = ?", id)
	return err
}
