package uptime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/alerts"
)

// repo stores checks and results in meta.db.
type repo struct{ db *sql.DB }

const checkColumns = `id, spec, enabled, status, status_since, failures, last_check, last_error, cert_expiry, cert_alert, created_at, updated_at`

func unixOrZero(s int64) time.Time {
	if s == 0 {
		return time.Time{}
	}
	return time.Unix(s, 0).UTC()
}

func toUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func scanCheck(row interface{ Scan(...any) error }) (Check, error) {
	var c Check
	var spec string
	var since, last, cert, created, updated int64
	if err := row.Scan(&c.ID, &spec, &c.Enabled, &c.Status, &since, &c.Failures, &last, &c.LastError, &cert, &c.CertAlert, &created, &updated); err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(spec), &c.CheckSpec); err != nil {
		return c, err
	}
	c.StatusSince, c.LastCheck, c.CertExpiry = unixOrZero(since), unixOrZero(last), unixOrZero(cert)
	c.CreatedAt, c.UpdatedAt = unixOrZero(created), unixOrZero(updated)
	return c, nil
}

func (r *repo) checks(ctx context.Context) ([]Check, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT `+checkColumns+` FROM uptime_checks ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Check{}
	for rs.Next() {
		c, err := scanCheck(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rs.Err()
}

func (r *repo) check(ctx context.Context, id int64) (Check, error) {
	c, err := scanCheck(r.db.QueryRowContext(ctx, `SELECT `+checkColumns+` FROM uptime_checks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, alerts.ErrNotFound
	}
	return c, err
}

// save inserts (ID 0) or updates a check's spec and enabled flag.
func (r *repo) save(ctx context.Context, c *Check, now time.Time) error {
	spec, err := json.Marshal(c.CheckSpec)
	if err != nil {
		return err
	}
	now = now.UTC().Truncate(time.Second)
	c.UpdatedAt = now
	if c.ID == 0 {
		c.CreatedAt, c.Status = now, StatusPending
		res, err := r.db.ExecContext(ctx, `INSERT INTO uptime_checks (name, spec, enabled, created_at, updated_at) VALUES (?,?,?,?,?)`,
			c.Name, string(spec), c.Enabled, now.Unix(), now.Unix())
		if err != nil {
			return mapUnique(err)
		}
		c.ID, err = res.LastInsertId()
		return err
	}
	res, err := r.db.ExecContext(ctx, `UPDATE uptime_checks SET name=?, spec=?, enabled=?, updated_at=? WHERE id=?`,
		c.Name, string(spec), c.Enabled, now.Unix(), c.ID)
	if err != nil {
		return mapUnique(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return alerts.ErrNotFound
	}
	return nil
}

func mapUnique(err error) error {
	if strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return alerts.ErrConflict
	}
	return err
}

// saveStatus stores the check's status fields and the probe result.
func (r *repo) saveStatus(ctx context.Context, c *Check, res Result) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE uptime_checks SET status=?, status_since=?, failures=?, last_check=?, last_error=?,
		cert_expiry=?, cert_alert=? WHERE id=?`, c.Status, toUnix(c.StatusSince), c.Failures, toUnix(c.LastCheck), c.LastError,
		toUnix(c.CertExpiry), c.CertAlert, c.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO uptime_results (check_id, ts, ok, latency_ms, status, error) VALUES (?,?,?,?,?,?)`,
		c.ID, res.Time.UnixMilli(), res.OK, res.LatencyMs, res.Status, res.Error); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *repo) delete(ctx context.Context, id int64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_results WHERE check_id = ?`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM uptime_checks WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return alerts.ErrNotFound
	}
	return tx.Commit()
}

// summary is a check's results since a time.
type summary struct {
	n, up     int64
	latencyMs float64 // mean of successful probes
}

func (r *repo) summary(ctx context.Context, id int64, since time.Time) (summary, error) {
	var s summary
	var lat sql.NullFloat64
	err := r.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(ok), 0), avg(CASE WHEN ok THEN latency_ms END)
		FROM uptime_results WHERE check_id = ? AND ts >= ?`, id, since.UnixMilli()).Scan(&s.n, &s.up, &lat)
	s.latencyMs = lat.Float64
	return s, err
}

func (r *repo) results(ctx context.Context, id int64, from, to time.Time) ([]Result, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT ts, ok, latency_ms, status, error FROM uptime_results
		WHERE check_id = ? AND ts >= ? AND ts < ? ORDER BY ts`, id, from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Result
	for rs.Next() {
		var res Result
		var ts int64
		if err := rs.Scan(&ts, &res.OK, &res.LatencyMs, &res.Status, &res.Error); err != nil {
			return nil, err
		}
		res.Time = time.UnixMilli(ts).UTC()
		out = append(out, res)
	}
	return out, rs.Err()
}

func (r *repo) prune(ctx context.Context, before time.Time) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM uptime_results WHERE ts < ?`, before.UnixMilli())
	return err
}
