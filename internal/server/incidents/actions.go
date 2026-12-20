package incidents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// People act on incidents: acknowledge, assign, add notes, resolve or reopen
// by hand, and link a postmortem. Each action is logged in incident_actions
// and shown in the incident's timeline.
//
// Manual state and detection:
//
//   - A manually resolved incident stays resolved. Its signals are muted
//     until they recover: an anomaly with the same service, kind and log
//     signature whose current run began before the manual resolution is
//     ignored. Only a new detection (the signal clears and fires again)
//     opens a new incident.
//   - A manually reopened incident is held open: detection keeps adding
//     anomalies to it but never auto-resolves it. Resolve it by hand.

// Action kinds.
const (
	ActionAck        = "ack"
	ActionAssign     = "assign"
	ActionUnassign   = "unassign"
	ActionNote       = "note"
	ActionResolve    = "resolve"
	ActionReopen     = "reopen"
	ActionPostmortem = "postmortem"
)

// Limits on user input.
const (
	MaxNoteLen = 4000
	MaxURLLen  = 2048
)

// Action is one entry of an incident's action log.
type Action struct {
	ID         int64     `json:"id"`
	IncidentID int64     `json:"incident_id"`
	TS         time.Time `json:"ts"`
	Actor      string    `json:"actor"`
	Kind       string    `json:"kind"`
	Body       string    `json:"body,omitempty"`
}

// ConflictError is returned when an action doesn't apply to the incident's
// current state (e.g. resolving a resolved incident).
type ConflictError struct{ Msg string }

func (e *ConflictError) Error() string { return e.Msg }

// InputError is returned for invalid action input.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

func conflict(format string, a ...any) error { return &ConflictError{Msg: fmt.Sprintf(format, a...)} }

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func get(ctx context.Context, q querier, id int64) (Incident, error) {
	inc, err := scan(q.QueryRowContext(ctx, "SELECT "+columns+" FROM incidents WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return inc, ErrNotFound
	}
	return inc, err
}

func logAction(ctx context.Context, q querier, id int64, now time.Time, actor, kind, body string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO incident_actions (incident_id, ts, actor, kind, body) VALUES (?,?,?,?,?)`,
		id, now.UnixMilli(), actor, kind, body)
	return err
}

// update runs fn on the incident inside a transaction. fn returns the SQL
// update (or "" for no change) with its arguments, and the action to log.
func (r *Repo) update(ctx context.Context, id int64, now time.Time, actor string,
	fn func(inc *Incident) (set string, args []any, kind, body string, err error),
) (Incident, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Incident{}, err
	}
	defer func() { _ = tx.Rollback() }()
	inc, err := get(ctx, tx, id)
	if err != nil {
		return inc, err
	}
	set, args, kind, body, err := fn(&inc)
	if err != nil {
		return inc, err
	}
	if set != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE incidents SET "+set+" WHERE id = ?", append(args, id)...); err != nil {
			return inc, err
		}
	}
	if kind != "" {
		if err := logAction(ctx, tx, id, now, actor, kind, body); err != nil {
			return inc, err
		}
	}
	if err := tx.Commit(); err != nil {
		return inc, err
	}
	return r.Get(ctx, id)
}

// Acknowledge records that actor is looking at an open incident.
func (r *Repo) Acknowledge(ctx context.Context, id int64, actor string, now time.Time) (Incident, error) {
	return r.update(ctx, id, now, actor, func(inc *Incident) (string, []any, string, string, error) {
		if inc.Status != StatusOpen {
			return "", nil, "", "", conflict("only open incidents can be acknowledged")
		}
		if inc.AckAt != nil {
			return "", nil, "", "", conflict("already acknowledged by %s", inc.AckBy)
		}
		return "ack_at = ?, ack_by = ?", []any{now.Unix(), actor}, ActionAck, "", nil
	})
}

// Assign sets (or with a nil user, clears) the incident's assignee.
func (r *Repo) Assign(ctx context.Context, id int64, user *Assignee, actor string, now time.Time) (Incident, error) {
	return r.update(ctx, id, now, actor, func(inc *Incident) (string, []any, string, string, error) {
		switch {
		case user == nil && inc.Assignee == nil,
			user != nil && inc.Assignee != nil && inc.Assignee.ID == user.ID:
			return "", nil, "", "", nil // no change
		case user == nil:
			return "assignee_id = 0, assignee = ''", nil, ActionUnassign, inc.Assignee.Email, nil
		}
		return "assignee_id = ?, assignee = ?", []any{user.ID, user.Email}, ActionAssign, user.Email, nil
	})
}

// CleanNote validates and normalizes a note's text.
func CleanNote(text string) (string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	switch {
	case text == "":
		return "", &InputError{"note: text is required"}
	case !utf8.ValidString(text):
		return "", &InputError{"note: must be valid UTF-8"}
	case utf8.RuneCountInString(text) > MaxNoteLen:
		return "", &InputError{fmt.Sprintf("note: at most %d characters", MaxNoteLen)}
	case strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 && r != '\n' && r != '\t' }):
		return "", &InputError{"note: contains control characters"}
	}
	return text, nil
}

// AddNote appends a note to the incident's timeline.
func (r *Repo) AddNote(ctx context.Context, id int64, actor, text string, now time.Time) (Incident, error) {
	text, err := CleanNote(text)
	if err != nil {
		return Incident{}, err
	}
	return r.update(ctx, id, now, actor, func(*Incident) (string, []any, string, string, error) {
		return "", nil, ActionNote, text, nil
	})
}

// CleanURL validates a postmortem link: absolute http or https only, so a
// stored link can never become javascript: or data: in the dashboard.
func CleanURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > MaxURLLen {
		return "", &InputError{fmt.Sprintf("url: at most %d characters", MaxURLLen)}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", &InputError{"url: expected an absolute http:// or https:// link"}
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return r <= 0x20 || r == 0x7f }) {
		return "", &InputError{"url: must not contain spaces or control characters"}
	}
	return u.String(), nil
}

// SetPostmortem links (or with an empty url, unlinks) a postmortem document.
func (r *Repo) SetPostmortem(ctx context.Context, id int64, actor, link string, now time.Time) (Incident, error) {
	link, err := CleanURL(link)
	if err != nil {
		return Incident{}, err
	}
	return r.update(ctx, id, now, actor, func(inc *Incident) (string, []any, string, string, error) {
		if inc.PostmortemURL == link {
			return "", nil, "", "", nil
		}
		return "postmortem_url = ?", []any{link}, ActionPostmortem, link, nil
	})
}

// resolveManually closes an open incident on a person's word.
func (r *Repo) resolveManually(ctx context.Context, id int64, actor, note string, now time.Time) (Incident, error) {
	if note != "" {
		var err error
		if note, err = CleanNote(note); err != nil {
			return Incident{}, err
		}
	}
	return r.update(ctx, id, now, actor, func(inc *Incident) (string, []any, string, string, error) {
		if inc.Status != StatusOpen {
			return "", nil, "", "", conflict("the incident is already resolved")
		}
		return "status = ?, resolved_at = ?, resolved_by = ?, hold_open = 0, updated_at = ?",
			[]any{StatusResolved, now.Unix(), actor, now.Unix()}, ActionResolve, note, nil
	})
}

// reopen opens a resolved incident again and holds it open.
func (r *Repo) reopen(ctx context.Context, id int64, actor string, now time.Time) (Incident, error) {
	return r.update(ctx, id, now, actor, func(inc *Incident) (string, []any, string, string, error) {
		if inc.Status != StatusResolved {
			return "", nil, "", "", conflict("the incident is already open")
		}
		return "status = ?, resolved_at = 0, resolved_by = '', hold_open = 1, last_activity = ?, updated_at = ?",
			[]any{StatusOpen, now.Unix(), now.Unix()}, ActionReopen, "", nil
	})
}

// Actions returns an incident's action log, oldest first.
func (r *Repo) Actions(ctx context.Context, id int64) ([]Action, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT id, incident_id, ts, actor, kind, body FROM incident_actions
		WHERE incident_id = ? ORDER BY id LIMIT 1000`, id)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Action{}
	for rs.Next() {
		var a Action
		var ts int64
		if err := rs.Scan(&a.ID, &a.IncidentID, &ts, &a.Actor, &a.Kind, &a.Body); err != nil {
			return nil, err
		}
		a.TS = time.UnixMilli(ts).UTC()
		out = append(out, a)
	}
	return out, rs.Err()
}

// SetAISummary stores a model-written summary, or with errMsg set, records
// a failed attempt and keeps the previous summary.
func (r *Repo) SetAISummary(ctx context.Context, id int64, text, model, errMsg string, at time.Time) error {
	if errMsg != "" {
		_, err := r.db.ExecContext(ctx, `UPDATE incidents SET ai_error = ?, ai_summary_at = ? WHERE id = ?`,
			truncate(errMsg, 500), at.Unix(), id)
		return err
	}
	_, err := r.db.ExecContext(ctx, `UPDATE incidents SET ai_summary = ?, ai_model = ?, ai_summary_at = ?, ai_error = '' WHERE id = ?`,
		text, model, at.Unix(), id)
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// mutedSignals returns, for incidents resolved by hand since `since`, each
// signal key with the (latest) manual resolution time.
func (r *Repo) mutedSignals(ctx context.Context, since int64) (map[string]int64, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT signals, resolved_at FROM incidents
		WHERE status = ? AND resolved_by <> '' AND resolved_at >= ? LIMIT 500`, StatusResolved, since)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := map[string]int64{}
	for rs.Next() {
		var raw string
		var at int64
		if err := rs.Scan(&raw, &at); err != nil {
			return nil, err
		}
		var sigs []Signal
		if err := json.Unmarshal([]byte(raw), &sigs); err != nil {
			continue
		}
		for i := range sigs {
			if k := sigs[i].key(); at > out[k] {
				out[k] = at
			}
		}
	}
	return out, rs.Err()
}
