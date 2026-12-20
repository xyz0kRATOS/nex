// Package auth manages API tokens, users and sessions for nex-server.
//
// Tokens are random 32-character secrets shown once at creation; only their
// SHA-256 is stored. Kinds:
//   - ingest: agents and SDKs sending telemetry (OTLP, deploy events)
//   - read:   scripts and tools reading the query API
//   - browser: the RUM script on a website (public; /v1/rum only, see browser.go)
//   - backup: automation downloading backups (POST /api/v1/admin/backup only)
//
// Users are local accounts (bcrypt) with admin or viewer roles; the
// dashboard uses session cookies.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Token kinds.
const (
	KindIngest = "ingest"
	KindRead   = "read"
	// KindBrowser tokens appear in web page source, so they can only send
	// browser monitoring data to /v1/rum.
	KindBrowser = "browser"
	// KindBackup tokens can only download backups (docs/backup.md). A
	// backup holds everything, password and token hashes included, so treat
	// one like an admin credential.
	KindBackup = "backup"
)

// Roles.
const (
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
)

// Errors.
var (
	ErrInvalid  = errors.New("invalid credentials")
	ErrNotFound = errors.New("not found")
)

// Auth wraps meta.db.
type Auth struct {
	db *sql.DB

	mu    sync.Mutex
	cache map[[32]byte]cached
	// CacheTTL bounds how long a revoked token keeps working.
	CacheTTL time.Duration
	used     map[int64]int64 // token id -> last used, flushed periodically
}

// cached is one verified token row: everything any kind of check needs, so
// kind, rates and browser settings always come from the same lookup and
// are dropped together (on revoke, rate change or expiry).
type cached struct {
	id      int64
	kind    string
	name    string
	rates   TokenRates
	service string   // browser tokens: service their data is recorded as
	origins []string // browser tokens: allowed page origins (empty = any)
	expires time.Time
}

// New returns an Auth backed by meta.db.
func New(db *sql.DB) *Auth {
	return &Auth{db: db, cache: map[[32]byte]cached{}, CacheTTL: 30 * time.Second, used: map[int64]int64{}}
}

const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randomString(n int) (string, error) {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphabet)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b[i] = alphabet[v.Int64()]
	}
	return string(b), nil
}

func tokenPrefix(kind string) string {
	switch kind {
	case KindIngest:
		return "nexi_"
	case KindBrowser:
		return "nexb_"
	case KindBackup:
		return "nexk_"
	}
	return "nexr_"
}

// Token describes a stored API token (never the secret).
type Token struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt time.Time  `json:"last_used_at"`
	Revoked    bool       `json:"revoked"`
	Rates      TokenRates `json:"rates"`
	// Browser tokens only: the service their data is recorded as and the
	// page origins allowed to use them (empty = any).
	Service string   `json:"service,omitempty"`
	Origins []string `json:"origins,omitempty"`
}

// TokenRates are an ingest token's per-second limits (records per signal,
// uncompressed bytes). 0 uses the server.limits default; negative means
// unlimited. Browser tokens don't use them: /v1/rum has its own per-token
// and per-IP limits (server.rum).
type TokenRates struct {
	Logs   int64 `json:"logs"`
	Spans  int64 `json:"spans"`
	Points int64 `json:"points"`
	Bytes  int64 `json:"bytes"`
}

// TokenInfo is a verified token.
type TokenInfo struct {
	ID    int64
	Kind  string
	Name  string
	Rates TokenRates
}

// CreateToken stores a new token and returns its secret (shown once).
func (a *Auth) CreateToken(ctx context.Context, name, kind string) (string, Token, error) {
	if kind != KindIngest && kind != KindRead && kind != KindBrowser && kind != KindBackup {
		return "", Token{}, fmt.Errorf("token kind must be %q, %q, %q or %q", KindIngest, KindRead, KindBrowser, KindBackup)
	}
	if strings.TrimSpace(name) == "" {
		return "", Token{}, errors.New("token name required")
	}
	rnd, err := randomString(32)
	if err != nil {
		return "", Token{}, err
	}
	secret := tokenPrefix(kind) + rnd
	h := sha256.Sum256([]byte(secret))
	now := time.Now()
	t := Token{Name: name, Kind: kind, Prefix: secret[:9], CreatedAt: now}
	res, err := a.db.ExecContext(ctx, `INSERT INTO api_tokens (name, kind, prefix, token_hash, created_at) VALUES (?,?,?,?,?)`,
		name, kind, t.Prefix, h[:], now.UnixNano())
	if err != nil {
		return "", Token{}, err
	}
	t.ID, _ = res.LastInsertId()
	return secret, t, nil
}

// ListTokens returns all tokens, newest first.
func (a *Auth) ListTokens(ctx context.Context) ([]Token, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT id, name, kind, prefix, created_at, last_used_at, revoked_at,
		rate_logs, rate_spans, rate_points, rate_bytes, allowed_origins, browser_service FROM api_tokens ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		var created, used, revoked int64
		var origins string
		if err := rows.Scan(&t.ID, &t.Name, &t.Kind, &t.Prefix, &created, &used, &revoked,
			&t.Rates.Logs, &t.Rates.Spans, &t.Rates.Points, &t.Rates.Bytes, &origins, &t.Service); err != nil {
			return nil, err
		}
		if origins != "" {
			if err := json.Unmarshal([]byte(origins), &t.Origins); err != nil {
				return nil, fmt.Errorf("token %d allowed_origins: %w", t.ID, err)
			}
		}
		t.CreatedAt = time.Unix(0, created)
		if used > 0 {
			t.LastUsedAt = time.Unix(0, used)
		}
		t.Revoked = revoked > 0
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken revokes by id or by the shown prefix. Cached verifications
// expire within CacheTTL.
func (a *Auth) RevokeToken(ctx context.Context, idOrPrefix string) error {
	res, err := a.db.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE revoked_at = 0 AND (CAST(id AS TEXT) = ? OR prefix = ?)`,
		time.Now().UnixNano(), idOrPrefix, idOrPrefix)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	a.mu.Lock()
	a.cache = map[[32]byte]cached{}
	a.mu.Unlock()
	return nil
}

// SetTokenRates changes a token's ingest rate overrides, by id or prefix.
// Running servers apply it within CacheTTL.
func (a *Auth) SetTokenRates(ctx context.Context, idOrPrefix string, r TokenRates) error {
	res, err := a.db.ExecContext(ctx, `UPDATE api_tokens SET rate_logs = ?, rate_spans = ?, rate_points = ?, rate_bytes = ?
		WHERE revoked_at = 0 AND (CAST(id AS TEXT) = ? OR prefix = ?)`, r.Logs, r.Spans, r.Points, r.Bytes, idOrPrefix, idOrPrefix)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	a.mu.Lock()
	a.cache = map[[32]byte]cached{}
	a.mu.Unlock()
	return nil
}

// VerifyToken checks secret and returns the token id and kind. See Verify
// for how wantKind is matched.
func (a *Auth) VerifyToken(ctx context.Context, secret, wantKind string) (int64, string, error) {
	t, err := a.Verify(ctx, secret, wantKind)
	return t.ID, t.Kind, err
}

// Verify checks secret and returns the token. wantKind "" accepts ingest
// and read tokens; browser tokens are public (they sit in page source) and
// only verify when KindBrowser is asked for explicitly (VerifyBrowserToken),
// and backup tokens only when KindBackup is.
func (a *Auth) Verify(ctx context.Context, secret, wantKind string) (TokenInfo, error) {
	c, err := a.verify(ctx, secret, wantKind)
	if err != nil {
		return TokenInfo{}, err
	}
	return TokenInfo{ID: c.id, Kind: c.kind, Name: c.name, Rates: c.rates}, nil
}

func (a *Auth) verify(ctx context.Context, secret, wantKind string) (cached, error) {
	secret = strings.TrimSpace(secret)
	if !strings.HasPrefix(secret, "nexi_") && !strings.HasPrefix(secret, "nexr_") && !strings.HasPrefix(secret, "nexb_") && !strings.HasPrefix(secret, "nexk_") {
		return cached{}, ErrInvalid
	}
	h := sha256.Sum256([]byte(secret))
	now := time.Now()
	a.mu.Lock()
	c, ok := a.cache[h]
	a.mu.Unlock()
	if !ok || now.After(c.expires) {
		c = cached{}
		var stored []byte
		var origins string
		err := a.db.QueryRowContext(ctx, `SELECT id, kind, name, rate_logs, rate_spans, rate_points, rate_bytes,
			allowed_origins, browser_service, token_hash
			FROM api_tokens WHERE token_hash = ? AND revoked_at = 0`, h[:]).
			Scan(&c.id, &c.kind, &c.name, &c.rates.Logs, &c.rates.Spans, &c.rates.Points, &c.rates.Bytes,
				&origins, &c.service, &stored)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && subtle.ConstantTimeCompare(stored, h[:]) != 1) {
			return cached{}, ErrInvalid
		}
		if err != nil {
			return cached{}, err
		}
		if origins != "" {
			if err := json.Unmarshal([]byte(origins), &c.origins); err != nil {
				return cached{}, fmt.Errorf("token %d allowed_origins: %w", c.id, err)
			}
		}
		c.expires = now.Add(a.CacheTTL)
		a.mu.Lock()
		a.cache[h] = c
		a.mu.Unlock()
	}
	switch {
	case wantKind == "" && (c.kind == KindBrowser || c.kind == KindBackup):
		return cached{}, ErrInvalid
	case wantKind != "" && c.kind != wantKind:
		return cached{}, ErrInvalid
	}
	a.mu.Lock()
	a.used[c.id] = now.UnixNano()
	a.mu.Unlock()
	return c, nil
}

// FlushUsage persists last-used timestamps.
func (a *Auth) FlushUsage(ctx context.Context) error {
	a.mu.Lock()
	used := a.used
	a.used = map[int64]int64{}
	a.mu.Unlock()
	for id, ts := range used {
		if _, err := a.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, ts, id); err != nil {
			return err
		}
	}
	return nil
}

// ------------------------------------------------------------------ users ---

// User is a dashboard account.
type User struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

// UserCount returns the number of users.
func (a *Auth) UserCount(ctx context.Context) (int, error) {
	var n int
	err := a.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

// ListUsers returns every user (id, email, role), ordered by email.
func (a *Auth) ListUsers(ctx context.Context) ([]User, error) {
	rs, err := a.db.QueryContext(ctx, `SELECT id, email, role FROM users ORDER BY email LIMIT 1000`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []User{}
	for rs.Next() {
		var u User
		if err := rs.Scan(&u.ID, &u.Email, &u.Role); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rs.Err()
}

// ErrNoUser is returned by GetUser for an unknown id.
var ErrNoUser = errors.New("user not found")

// GetUser returns one user.
func (a *Auth) GetUser(ctx context.Context, id int64) (User, error) {
	var u User
	err := a.db.QueryRowContext(ctx, `SELECT id, email, role FROM users WHERE id = ?`, id).Scan(&u.ID, &u.Email, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNoUser
	}
	return u, err
}

// CreateUser adds a user. Passwords must be at least 10 characters.
func (a *Auth) CreateUser(ctx context.Context, email, password, role string) (User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return User{}, errors.New("email required")
	}
	if len(password) < 10 {
		return User{}, errors.New("password must be at least 10 characters")
	}
	if role != RoleAdmin && role != RoleViewer {
		return User{}, fmt.Errorf("role must be %q or %q", RoleAdmin, RoleViewer)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, err
	}
	res, err := a.db.ExecContext(ctx, `INSERT INTO users (email, password_hash, role, created_at) VALUES (?,?,?,?)`,
		email, string(hash), role, time.Now().UnixNano())
	if err != nil {
		return User{}, err
	}
	id, _ := res.LastInsertId()
	return User{ID: id, Email: email, Role: role}, nil
}

// SetPassword changes a user's password and signs out all of their sessions,
// so a session obtained with the old password (or stolen) stops working.
func (a *Auth) SetPassword(ctx context.Context, email, password string) error {
	if len(password) < 10 {
		return errors.New("password must be at least 10 characters")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	email = strings.ToLower(strings.TrimSpace(email))
	res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE email = ?`, string(hash), email)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = (SELECT id FROM users WHERE email = ?)`, email); err != nil {
		return err
	}
	return tx.Commit()
}

// Login checks credentials and returns the user.
func (a *Auth) Login(ctx context.Context, email, password string) (User, error) {
	var u User
	var hash string
	err := a.db.QueryRowContext(ctx, `SELECT id, email, role, password_hash FROM users WHERE email = ?`, strings.ToLower(strings.TrimSpace(email))).
		Scan(&u.ID, &u.Email, &u.Role, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Spend comparable time so response timing doesn't reveal which emails exist.
		_ = bcrypt.CompareHashAndPassword(dummyHash(), []byte(password))
		return User{}, ErrInvalid
	}
	if err != nil {
		return User{}, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return User{}, ErrInvalid
	}
	return u, nil
}

// CreateSession returns a new session secret for the user.
func (a *Auth) CreateSession(ctx context.Context, userID int64, ttl time.Duration) (string, time.Time, error) {
	secret, err := randomString(40)
	if err != nil {
		return "", time.Time{}, err
	}
	h := sha256.Sum256([]byte(secret))
	now := time.Now()
	exp := now.Add(ttl)
	_, err = a.db.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES (?,?,?,?)`,
		h[:], userID, now.UnixNano(), exp.UnixNano())
	return secret, exp, err
}

// SessionUser resolves a session secret.
func (a *Auth) SessionUser(ctx context.Context, secret string) (User, error) {
	h := sha256.Sum256([]byte(secret))
	var u User
	err := a.db.QueryRowContext(ctx, `SELECT u.id, u.email, u.role FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ?`, h[:], time.Now().UnixNano()).Scan(&u.ID, &u.Email, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrInvalid
	}
	return u, err
}

// DeleteSession logs a session out.
func (a *Auth) DeleteSession(ctx context.Context, secret string) error {
	h := sha256.Sum256([]byte(secret))
	_, err := a.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, h[:])
	return err
}

// PruneSessions deletes expired sessions.
func (a *Auth) PruneSessions(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, time.Now().UnixNano())
	return err
}

var (
	dummyOnce sync.Once
	dummy     []byte
)

// dummyHash is a real bcrypt hash compared against for unknown emails.
func dummyHash() []byte {
	dummyOnce.Do(func() { dummy, _ = bcrypt.GenerateFromPassword([]byte("not-a-real-password"), bcrypt.DefaultCost) })
	return dummy
}

// GeneratePassword returns a random password for bootstrap.
func GeneratePassword() (string, error) { return randomString(20) }
