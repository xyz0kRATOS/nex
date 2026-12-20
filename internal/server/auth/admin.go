package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// ErrLastAdmin is returned when a change would leave no admin account.
var ErrLastAdmin = errors.New("the last admin can't be removed or demoted")

// UserDetail is a user with account metadata for the admin pages.
type UserDetail struct {
	User
	CreatedAt time.Time `json:"created_at"`
	// Sessions is the number of signed-in (unexpired) sessions.
	Sessions int `json:"sessions"`
}

// ListUserDetails returns every user with creation time and active session
// count, ordered like ListUsers.
func (a *Auth) ListUserDetails(ctx context.Context) ([]UserDetail, error) {
	users, err := a.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	created := map[int64]int64{}
	rows, err := a.db.QueryContext(ctx, `SELECT id, created_at FROM users`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, ts int64
		if err := rows.Scan(&id, &ts); err != nil {
			rows.Close()
			return nil, err
		}
		created[id] = ts
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sessions, err := a.SessionCounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]UserDetail, 0, len(users))
	for _, u := range users {
		out = append(out, UserDetail{User: u, CreatedAt: time.Unix(0, created[u.ID]).UTC(), Sessions: sessions[u.ID]})
	}
	return out, nil
}

// SessionCounts returns the number of unexpired sessions per user id.
func (a *Auth) SessionCounts(ctx context.Context) (map[int64]int, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT user_id, count(*) FROM sessions WHERE expires_at > ? GROUP BY user_id`, time.Now().UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// DeleteUser removes a user and signs out their sessions. Deleting the
// last admin returns ErrLastAdmin; an unknown id ErrNoUser. Objects the
// user owned (private saved searches and dashboards) are left in place.
func (a *Auth) DeleteUser(ctx context.Context, id int64) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// One statement, so the admin count can't change between check and delete.
	res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?
		AND (role != ? OR (SELECT count(*) FROM users WHERE role = ?) > 1)`, id, RoleAdmin, RoleAdmin)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return a.whyNot(ctx, tx, id)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetRole changes a user's role. Demoting the last admin returns
// ErrLastAdmin. Sessions pick up the new role on their next request.
func (a *Auth) SetRole(ctx context.Context, id int64, role string) error {
	if role != RoleAdmin && role != RoleViewer {
		return fmt.Errorf("role must be %q or %q", RoleAdmin, RoleViewer)
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ?
		AND (? = ? OR role != ? OR (SELECT count(*) FROM users WHERE role = ?) > 1)`,
		role, id, role, RoleAdmin, RoleAdmin, RoleAdmin)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return a.whyNot(ctx, tx, id)
	}
	return tx.Commit()
}

// whyNot explains a guarded statement that changed no row.
func (a *Auth) whyNot(ctx context.Context, tx *sql.Tx, id int64) error {
	var role string
	err := tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, id).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoUser
	}
	if err != nil {
		return err
	}
	return ErrLastAdmin
}

// RevokeUserSessions signs a user out everywhere and returns how many
// sessions ended.
func (a *Auth) RevokeUserSessions(ctx context.Context, id int64) (int64, error) {
	if _, err := a.GetUser(ctx, id); err != nil {
		return 0, err
	}
	res, err := a.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ResetPassword sets a generated password for a user, signs out their
// sessions and returns the password (shown once).
func (a *Auth) ResetPassword(ctx context.Context, id int64) (string, error) {
	u, err := a.GetUser(ctx, id)
	if err != nil {
		return "", err
	}
	pw, err := GeneratePassword()
	if err != nil {
		return "", err
	}
	if err := a.SetPassword(ctx, u.Email, pw); err != nil {
		return "", err
	}
	return pw, nil
}

// GetToken returns one token by id or prefix.
func (a *Auth) GetToken(ctx context.Context, idOrPrefix string) (Token, error) {
	toks, err := a.ListTokens(ctx)
	if err != nil {
		return Token{}, err
	}
	for _, t := range toks {
		if strconv.FormatInt(t.ID, 10) == idOrPrefix || t.Prefix == idOrPrefix {
			return t, nil
		}
	}
	return Token{}, ErrNotFound
}
