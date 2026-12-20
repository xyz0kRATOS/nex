package alerts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Repo stores alerting objects in meta.db.
type Repo struct{ db *sql.DB }

// NewRepo wraps the meta database.
func NewRepo(db *sql.DB) *Repo { return &Repo{db: db} }

func unix(s int64) time.Time { return time.Unix(s, 0).UTC() }

func unixOrZero(s int64) time.Time {
	if s == 0 {
		return time.Time{}
	}
	return unix(s)
}

func toUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// --------------------------------------------------------------- channels ---

func scanChannel(row interface{ Scan(...any) error }) (Channel, error) {
	var c Channel
	var settings string
	var enabled bool
	var updated int64
	if err := row.Scan(&c.ID, &c.Name, &settings, &enabled, &updated); err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(settings), &c.ChannelConfig); err != nil {
		return c, err
	}
	c.Enabled, c.UpdatedAt, c.Source = enabled, unix(updated), SourceAPI
	return c, nil
}

// Channels lists the channels stored via the API.
func (r *Repo) Channels(ctx context.Context) ([]Channel, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT id, name, settings, enabled, updated_at FROM alert_channels ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Channel
	for rs.Next() {
		c, err := scanChannel(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rs.Err()
}

// Channel loads one stored channel by name.
func (r *Repo) Channel(ctx context.Context, name string) (Channel, error) {
	c, err := scanChannel(r.db.QueryRowContext(ctx, `SELECT id, name, settings, enabled, updated_at FROM alert_channels WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// SaveChannel inserts (ID 0) or updates a channel.
func (r *Repo) SaveChannel(ctx context.Context, c *Channel, now time.Time) error {
	// Secrets are stored as entered: delivery needs them in clear text.
	settings, err := json.Marshal(c.ChannelConfig) //nolint:gosec // G117: channel secrets must be persisted to deliver
	if err != nil {
		return err
	}
	c.UpdatedAt = now.UTC().Truncate(time.Second)
	if c.ID == 0 {
		res, err := r.db.ExecContext(ctx, `INSERT INTO alert_channels (name, type, settings, incidents, enabled, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?)`, c.Name, c.Type, string(settings), c.Incidents, c.Enabled, now.Unix(), now.Unix())
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		c.ID, err = res.LastInsertId()
		return err
	}
	res, err := r.db.ExecContext(ctx, `UPDATE alert_channels SET type=?, settings=?, incidents=?, enabled=?, updated_at=? WHERE id=?`,
		c.Type, string(settings), c.Incidents, c.Enabled, now.Unix(), c.ID)
	return affected(res, err)
}

// DeleteChannel removes a stored channel.
func (r *Repo) DeleteChannel(ctx context.Context, name string) error {
	return affected(r.db.ExecContext(ctx, `DELETE FROM alert_channels WHERE name = ?`, name))
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ------------------------------------------------------------------ rules ---

func scanRule(row interface{ Scan(...any) error }) (Rule, error) {
	var r Rule
	var spec string
	var created, updated int64
	if err := row.Scan(&r.ID, &spec, &r.Enabled, &created, &updated); err != nil {
		return r, err
	}
	if err := json.Unmarshal([]byte(spec), &r.RuleSpec); err != nil {
		return r, err
	}
	r.CreatedAt, r.UpdatedAt = unix(created), unix(updated)
	return r, nil
}

// Rules lists all rules by name.
func (r *Repo) Rules(ctx context.Context) ([]Rule, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT id, spec, enabled, created_at, updated_at FROM alert_rules ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Rule{}
	for rs.Next() {
		rule, err := scanRule(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, rs.Err()
}

// Rule loads one rule.
func (r *Repo) Rule(ctx context.Context, id int64) (Rule, error) {
	rule, err := scanRule(r.db.QueryRowContext(ctx, `SELECT id, spec, enabled, created_at, updated_at FROM alert_rules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return rule, ErrNotFound
	}
	return rule, err
}

// SaveRule inserts (ID 0) or updates a rule.
func (r *Repo) SaveRule(ctx context.Context, rule *Rule, now time.Time) error {
	spec, err := json.Marshal(rule.RuleSpec)
	if err != nil {
		return err
	}
	now = now.UTC().Truncate(time.Second)
	rule.UpdatedAt = now
	if rule.ID == 0 {
		rule.CreatedAt = now
		res, err := r.db.ExecContext(ctx, `INSERT INTO alert_rules (name, spec, enabled, created_at, updated_at) VALUES (?,?,?,?,?)`,
			rule.Name, string(spec), rule.Enabled, now.Unix(), now.Unix())
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		rule.ID, err = res.LastInsertId()
		return err
	}
	res, err := r.db.ExecContext(ctx, `UPDATE alert_rules SET name=?, spec=?, enabled=?, updated_at=? WHERE id=?`,
		rule.Name, string(spec), rule.Enabled, now.Unix(), rule.ID)
	if isUnique(err) {
		return ErrConflict
	}
	return affected(res, err)
}

// DeleteRule removes a rule and its state.
func (r *Repo) DeleteRule(ctx context.Context, id int64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM alert_rule_state WHERE rule_id = ?`, id); err != nil {
		return err
	}
	if err := affected(tx.ExecContext(ctx, `DELETE FROM alert_rules WHERE id = ?`, id)); err != nil {
		return err
	}
	return tx.Commit()
}

// States loads every pending or firing series, by rule.
func (r *Repo) States(ctx context.Context) (map[int64]map[string]RuleState, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT rule_id, key, labels, state, since, value, fired_at, updated_at FROM alert_rule_state`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := map[int64]map[string]RuleState{}
	for rs.Next() {
		var st RuleState
		var since, fired, updated int64
		var labels string
		if err := rs.Scan(&st.RuleID, &st.Key, &labels, &st.State, &since, &st.Value, &fired, &updated); err != nil {
			return nil, err
		}
		st.Since, st.FiredAt, st.UpdatedAt = unix(since), unixOrZero(fired), unix(updated)
		if err := json.Unmarshal([]byte(labels), &st.Labels); err != nil {
			return nil, err
		}
		if out[st.RuleID] == nil {
			out[st.RuleID] = map[string]RuleState{}
		}
		out[st.RuleID][st.Key] = st
	}
	return out, rs.Err()
}

// SaveStates replaces a rule's stored series.
func (r *Repo) SaveStates(ctx context.Context, ruleID int64, states map[string]RuleState) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM alert_rule_state WHERE rule_id = ?`, ruleID); err != nil {
		return err
	}
	for _, st := range states {
		labels, _ := json.Marshal(st.Labels)
		if _, err := tx.ExecContext(ctx, `INSERT INTO alert_rule_state (rule_id, key, labels, state, since, value, fired_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?)`, ruleID, st.Key, string(labels), st.State, st.Since.Unix(), st.Value, toUnix(st.FiredAt), st.UpdatedAt.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --------------------------------------------------------------- silences ---

// Silences lists silences, newest first. Without expired, silences that
// ended before now are left out.
func (r *Repo) Silences(ctx context.Context, now time.Time, expired bool) ([]Silence, error) {
	q := `SELECT id, spec, starts_at, ends_at, created_by, created_at FROM alert_silences`
	var args []any
	if !expired {
		q += ` WHERE ends_at = 0 OR ends_at > ?`
		args = append(args, now.Unix())
	}
	q += ` ORDER BY starts_at DESC, id DESC LIMIT 1000`
	rs, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Silence{}
	for rs.Next() {
		var s Silence
		var spec string
		var starts, ends, created int64
		if err := rs.Scan(&s.ID, &spec, &starts, &ends, &s.CreatedBy, &created); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(spec), &s.SilenceSpec); err != nil {
			return nil, err
		}
		s.StartsAt, s.EndsAt, s.CreatedAt = unix(starts), unixOrZero(ends), unix(created)
		if s.Weekly != nil {
			_ = s.Weekly.compile() // validated when stored
		}
		out = append(out, s)
	}
	return out, rs.Err()
}

// CountSilences counts silences that have not ended.
func (r *Repo) CountSilences(ctx context.Context, now time.Time) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM alert_silences WHERE ends_at = 0 OR ends_at > ?`, now.Unix()).Scan(&n)
	return n, err
}

// SaveSilence inserts (ID 0) or updates a silence.
func (r *Repo) SaveSilence(ctx context.Context, s *Silence, now time.Time) error {
	spec, err := json.Marshal(s.SilenceSpec)
	if err != nil {
		return err
	}
	if s.ID == 0 {
		s.CreatedAt = now.UTC().Truncate(time.Second)
		res, err := r.db.ExecContext(ctx, `INSERT INTO alert_silences (spec, starts_at, ends_at, created_by, created_at) VALUES (?,?,?,?,?)`,
			string(spec), s.StartsAt.Unix(), toUnix(s.EndsAt), s.CreatedBy, now.Unix())
		if err != nil {
			return err
		}
		s.ID, err = res.LastInsertId()
		return err
	}
	return affected(r.db.ExecContext(ctx, `UPDATE alert_silences SET spec=?, starts_at=?, ends_at=? WHERE id=?`,
		string(spec), s.StartsAt.Unix(), toUnix(s.EndsAt), s.ID))
}

// DeleteSilence removes a silence.
func (r *Repo) DeleteSilence(ctx context.Context, id int64) error {
	return affected(r.db.ExecContext(ctx, `DELETE FROM alert_silences WHERE id = ?`, id))
}

// ------------------------------------------------------- notification log ---

// AddNotification appends to the notification log.
func (r *Repo) AddNotification(ctx context.Context, n Notification) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO alert_notifications (ts, channel, kind, key, state, title, status, error)
		VALUES (?,?,?,?,?,?,?,?)`, n.Time.Unix(), n.Channel, n.Kind, n.Key, n.State, n.Title, n.Status, n.Error)
	return err
}

// Notifications lists the most recent log entries.
func (r *Repo) Notifications(ctx context.Context, limit int) ([]Notification, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rs, err := r.db.QueryContext(ctx, `SELECT id, ts, channel, kind, key, state, title, status, error
		FROM alert_notifications ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Notification{}
	for rs.Next() {
		var n Notification
		var ts int64
		if err := rs.Scan(&n.ID, &ts, &n.Channel, &n.Kind, &n.Key, &n.State, &n.Title, &n.Status, &n.Error); err != nil {
			return nil, err
		}
		n.Time = unix(ts)
		out = append(out, n)
	}
	return out, rs.Err()
}

// Prune deletes log entries and silences that ended before cutoff.
func (r *Repo) Prune(ctx context.Context, cutoff time.Time) error {
	if _, err := r.db.ExecContext(ctx, `DELETE FROM alert_notifications WHERE ts < ?`, cutoff.Unix()); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, `DELETE FROM alert_silences WHERE ends_at > 0 AND ends_at < ?`, cutoff.Unix())
	return err
}
