// Package incidents turns anomalies into incidents: it runs the detectors
// once a minute over the 1-minute rollups, groups anomalies on connected
// services into one incident, keeps a rule-based root-cause analysis and
// timeline up to date while the incident is open, and resolves it after five
// quiet minutes.
package incidents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/analysis"
)

// Statuses and severities.
const (
	StatusOpen     = "open"
	StatusResolved = "resolved"

	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Incident is a group of related anomalies with its explanation.
type Incident struct {
	ID           int64                     `json:"id"`
	Status       string                    `json:"status"`
	Severity     string                    `json:"severity"`
	Title        string                    `json:"title"`
	StartedAt    time.Time                 `json:"started_at"`
	DetectedAt   time.Time                 `json:"detected_at"`
	LastActivity time.Time                 `json:"last_activity"`
	ResolvedAt   *time.Time                `json:"resolved_at,omitempty"`
	Services     []string                  `json:"services"`
	Signals      []Signal                  `json:"signals"`
	Analysis     analysis.IncidentAnalysis `json:"analysis"`
	UpdatedAt    time.Time                 `json:"updated_at"`

	// Workflow state. Only people change it (see actions.go); detection's
	// Save never writes these columns.
	AckAt         *time.Time `json:"acknowledged_at,omitempty"`
	AckBy         string     `json:"acknowledged_by,omitempty"`
	Assignee      *Assignee  `json:"assignee,omitempty"`
	PostmortemURL string     `json:"postmortem_url,omitempty"`
	// ResolvedBy is who resolved it by hand; empty when it resolved itself.
	ResolvedBy string `json:"resolved_by,omitempty"`
	// HeldOpen marks an incident reopened by hand: it is not auto-resolved.
	HeldOpen bool `json:"held_open,omitempty"`
	// AI is the optional model-written summary (docs/ai.md).
	AI *AISummary `json:"ai_summary,omitempty"`
}

// Assignee is the user an incident is assigned to.
type Assignee struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
}

// AISummary is a model-written summary. Error is set when the last attempt
// failed; Text keeps the previous summary then.
type AISummary struct {
	Text  string    `json:"text,omitempty"`
	Model string    `json:"model,omitempty"`
	At    time.Time `json:"generated_at"`
	Error string    `json:"error,omitempty"`
}

// Signal is an anomaly attached to an incident.
type Signal struct {
	analysis.Signal
	LastSeen int64   `json:"last_seen"` // unix seconds of the last minute it was active
	Peak     float64 `json:"peak"`      // worst value seen (lowest for throughput drops)
}

func (s *Signal) key() string {
	return fmt.Sprintf("%s/%s/%d", s.Service, s.Kind, s.Fingerprint)
}

// Summarizer optionally writes a natural-language summary of an incident,
// for example with an LLM. It is an extension point: nex ships none, never
// needs one, and calls it only when one is configured. The rule-based
// analysis is always computed and stored first; the summary is added to it.
type Summarizer interface {
	Summarize(ctx context.Context, inc Incident) (string, error)
}

// ErrNotFound is returned by Get for an unknown id.
var ErrNotFound = errors.New("incident not found")

// Repo stores incidents in meta.db.
type Repo struct{ db *sql.DB }

// NewRepo wraps the meta database.
func NewRepo(db *sql.DB) *Repo { return &Repo{db: db} }

const columns = "id, status, severity, title, started_at, detected_at, last_activity, resolved_at, services, signals, analysis, updated_at, " +
	"ack_at, ack_by, assignee_id, assignee, postmortem_url, resolved_by, hold_open, ai_summary, ai_model, ai_summary_at, ai_error"

func scan(row interface{ Scan(...any) error }) (Incident, error) {
	var inc Incident
	var started, detected, last, resolved, updated, ackAt, assigneeID, aiAt int64
	var services, signals, an, assignee, aiText, aiModel, aiErr string
	var hold int
	if err := row.Scan(&inc.ID, &inc.Status, &inc.Severity, &inc.Title, &started, &detected, &last, &resolved,
		&services, &signals, &an, &updated,
		&ackAt, &inc.AckBy, &assigneeID, &assignee, &inc.PostmortemURL, &inc.ResolvedBy, &hold,
		&aiText, &aiModel, &aiAt, &aiErr); err != nil {
		return inc, err
	}
	if ackAt > 0 {
		t := unix(ackAt)
		inc.AckAt = &t
	}
	if assigneeID > 0 {
		inc.Assignee = &Assignee{ID: assigneeID, Email: assignee}
	}
	inc.HeldOpen = hold != 0
	if aiAt > 0 {
		inc.AI = &AISummary{Text: aiText, Model: aiModel, At: unix(aiAt), Error: aiErr}
	}
	inc.StartedAt, inc.DetectedAt, inc.LastActivity = unix(started), unix(detected), unix(last)
	inc.UpdatedAt = unix(updated)
	if resolved > 0 {
		t := unix(resolved)
		inc.ResolvedAt = &t
	}
	if err := errors.Join(
		json.Unmarshal([]byte(services), &inc.Services),
		json.Unmarshal([]byte(signals), &inc.Signals),
		json.Unmarshal([]byte(an), &inc.Analysis),
	); err != nil {
		return inc, fmt.Errorf("incident %d: %w", inc.ID, err)
	}
	return inc, nil
}

func unix(s int64) time.Time { return time.Unix(s, 0).UTC() }

// Save inserts (ID 0) or updates an incident.
func (r *Repo) Save(ctx context.Context, inc *Incident) error {
	services, _ := json.Marshal(inc.Services)
	signals, _ := json.Marshal(inc.Signals)
	an, _ := json.Marshal(inc.Analysis)
	var resolved int64
	if inc.ResolvedAt != nil {
		resolved = inc.ResolvedAt.Unix()
	}
	args := []any{
		inc.Status, inc.Severity, inc.Title, inc.StartedAt.Unix(), inc.DetectedAt.Unix(), inc.LastActivity.Unix(),
		resolved, string(services), string(signals), string(an), inc.UpdatedAt.Unix(),
	}
	if inc.ID == 0 {
		res, err := r.db.ExecContext(ctx, `INSERT INTO incidents (status, severity, title, started_at, detected_at, last_activity,
			resolved_at, services, signals, analysis, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, args...)
		if err != nil {
			return err
		}
		inc.ID, err = res.LastInsertId()
		return err
	}
	_, err := r.db.ExecContext(ctx, `UPDATE incidents SET status=?, severity=?, title=?, started_at=?, detected_at=?,
		last_activity=?, resolved_at=?, services=?, signals=?, analysis=?, updated_at=? WHERE id=?`, append(args, inc.ID)...)
	return err
}

// Get loads one incident.
func (r *Repo) Get(ctx context.Context, id int64) (Incident, error) {
	inc, err := scan(r.db.QueryRowContext(ctx, "SELECT "+columns+" FROM incidents WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return inc, ErrNotFound
	}
	return inc, err
}

// Filter selects incidents for List.
type Filter struct {
	Status   string // open, resolved or "" for both
	From, To time.Time
	Limit    int
}

// List returns incidents overlapping [From, To], newest first. Open
// incidents always overlap a window that ends after they started.
func (r *Repo) List(ctx context.Context, f Filter) ([]Incident, error) {
	var where []string
	var args []any
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	if !f.To.IsZero() {
		where = append(where, "started_at <= ?")
		args = append(args, f.To.Unix())
	}
	if !f.From.IsZero() {
		where = append(where, "(status = 'open' OR resolved_at >= ?)")
		args = append(args, f.From.Unix())
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	q := "SELECT " + columns + " FROM incidents"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY started_at DESC, id DESC LIMIT ?"
	rs, err := r.db.QueryContext(ctx, q, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Incident{}
	for rs.Next() {
		inc, err := scan(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, inc)
	}
	return out, rs.Err()
}

// open returns the open incidents.
func (r *Repo) open(ctx context.Context) ([]*Incident, error) {
	list, err := r.List(ctx, Filter{Status: StatusOpen, Limit: 500})
	if err != nil {
		return nil, err
	}
	out := make([]*Incident, len(list))
	for i := range list {
		out[i] = &list[i]
	}
	return out, nil
}
