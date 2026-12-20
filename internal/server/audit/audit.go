// Package audit records who did what to a nex-server installation: sign-ins,
// user and token changes, and every change an admin makes through the API.
// Entries live in meta.db (table audit_log) and are pruned after
// server.audit.retention. See docs/admin.md.
//
// Details are free-form JSON objects, but they never hold secrets: Record
// masks values under secret-looking keys (password, token, secret, ...) and
// any nex token secret found in a value, whatever the caller passed.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Actor kinds.
const (
	ActorUser      = "user"      // a dashboard session
	ActorToken     = "token"     // an API token
	ActorCLI       = "cli"       // nexctl on the server host
	ActorAnonymous = "anonymous" // unauthenticated (failed sign-ins)
	ActorSystem    = "system"    // the server itself
)

// Outcomes.
const (
	OutcomeSuccess = "success"
	OutcomeFailure = "failure"
	OutcomeDenied  = "denied"
)

// Actions recorded by nex. Admin API requests without a specific action are
// recorded as ActionAdminRequest with the method and route in the details.
const (
	ActionLogin              = "auth.login"
	ActionLogout             = "auth.logout"
	ActionUserCreate         = "user.create"
	ActionUserDelete         = "user.delete"
	ActionUserRole           = "user.role"
	ActionUserPasswordReset  = "user.password_reset"
	ActionUserSessionsRevoke = "user.sessions_revoke"
	ActionTokenCreate        = "token.create"
	ActionTokenRevoke        = "token.revoke"
	ActionTokenRates         = "token.rates"
	ActionBackup             = "backup.download"
	ActionAdminRequest       = "admin.request"
)

// Redacted replaces secret values in details.
const Redacted = "<redacted>"

// Entry is one audit record.
type Entry struct {
	ID int64     `json:"id"`
	TS time.Time `json:"ts"`
	// ActorKind is one of the Actor* constants; Actor names it (an email, a
	// token prefix, "nexctl") and ActorID is the user or token id, if any.
	ActorKind string `json:"actor_kind"`
	ActorID   int64  `json:"actor_id,omitempty"`
	Actor     string `json:"actor"`
	// IP is the client address (X-Forwarded-For only from trusted proxies).
	IP         string         `json:"ip,omitempty"`
	Action     string         `json:"action"`
	TargetType string         `json:"target_type,omitempty"`
	TargetID   string         `json:"target_id,omitempty"`
	Details    map[string]any `json:"details,omitempty"`
	Outcome    string         `json:"outcome"`
}

// Log stores audit entries in meta.db. A nil *Log records nothing, so
// components can run without one (tests, tools).
type Log struct {
	db  *sql.DB
	now func() time.Time
}

// New returns a Log backed by meta.db.
func New(db *sql.DB) *Log { return &Log{db: db, now: time.Now} }

// maxField bounds free-text columns so a hostile request (e.g. a huge
// email on a failed sign-in) can't bloat the log.
const maxField = 256

func clip(s string) string {
	if len(s) <= maxField {
		return s
	}
	// Cut on a rune boundary.
	cut := maxField
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// Record stores e. A zero TS is set to now; a missing outcome means success.
func (l *Log) Record(ctx context.Context, e Entry) error {
	if l == nil {
		return nil
	}
	if e.Action == "" || e.ActorKind == "" {
		return errors.New("audit: action and actor kind are required")
	}
	if e.TS.IsZero() {
		e.TS = l.now()
	}
	if e.Outcome == "" {
		e.Outcome = OutcomeSuccess
	}
	details := ""
	if len(e.Details) > 0 {
		b, err := json.Marshal(Sanitize(e.Details))
		if err != nil {
			return err
		}
		details = string(b)
	}
	_, err := l.db.ExecContext(ctx, `INSERT INTO audit_log
		(ts, actor_kind, actor_id, actor, ip, action, target_type, target_id, details, outcome)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		e.TS.UnixNano(), e.ActorKind, e.ActorID, clip(scrubString(e.Actor)), clip(e.IP), clip(e.Action),
		clip(e.TargetType), clip(scrubString(e.TargetID)), details, clip(e.Outcome))
	return err
}

// secretKeyParts mark detail keys whose values are never stored.
var secretKeyParts = []string{
	"password", "passwd", "secret", "token", "apikey", "api_key", "authorization",
	"cookie", "credential", "session", "routing_key", "private",
}

// IsSecretKey reports whether a details key names a secret.
func IsSecretKey(k string) bool {
	k = strings.ToLower(k)
	for _, p := range secretKeyParts {
		if strings.Contains(k, p) {
			return true
		}
	}
	return false
}

// tokenSecret matches a full nex token secret (prefix + 32 characters).
var tokenSecret = regexp.MustCompile(`nex[irb]_[A-Za-z0-9]{32}`)

func scrubString(s string) string { return tokenSecret.ReplaceAllString(s, Redacted) }

// Sanitize returns a copy of details with secret values masked: values under
// secret-looking keys (at any depth) and token secrets inside strings.
func Sanitize(details map[string]any) map[string]any {
	out := make(map[string]any, len(details))
	for k, v := range details {
		if IsSecretKey(k) {
			out[k] = Redacted
			continue
		}
		out[k] = sanitizeValue(v)
	}
	return out
}

func sanitizeValue(v any) any {
	switch x := v.(type) {
	case string:
		return clip(scrubString(x))
	case map[string]any:
		return Sanitize(x)
	case map[string]string:
		m := make(map[string]any, len(x))
		for k, s := range x {
			m[k] = s
		}
		return Sanitize(m)
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = sanitizeValue(x[i])
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i := range x {
			out[i] = clip(scrubString(x[i]))
		}
		return out
	case nil, bool, int, int32, int64, uint, uint32, uint64, float32, float64, json.Number:
		return x
	default:
		// Structs and other types: round-trip through JSON so their fields
		// are checked like a map's.
		b, err := json.Marshal(x)
		if err != nil {
			return nil
		}
		var g any
		if json.Unmarshal(b, &g) != nil {
			return nil
		}
		return sanitizeValue(g)
	}
}

// Filter selects entries for List. Zero values match everything.
type Filter struct {
	// Actor matches entries whose actor contains this text (case-insensitive).
	Actor string
	// Action matches the action exactly or as a dotted prefix: "user"
	// matches user.create and user.delete.
	Action string
	// Outcome matches exactly.
	Outcome      string
	Since, Until time.Time
	// Limit caps the entries returned (default 100, at most 1000).
	Limit int
	// Cursor continues a listing: entries with an id below it.
	Cursor int64
}

// Page is one page of entries, newest first. NextCursor is 0 on the last page.
type Page struct {
	Entries    []Entry `json:"entries"`
	NextCursor int64   `json:"next_cursor,omitempty"`
}

// MaxLimit caps one page.
const MaxLimit = 1000

// List returns entries matching f, newest first.
func (l *Log) List(ctx context.Context, f Filter) (Page, error) {
	if l == nil {
		return Page{Entries: []Entry{}}, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, MaxLimit)
	var where []string
	var args []any
	if f.Actor != "" {
		where = append(where, "instr(lower(actor), ?) > 0")
		args = append(args, strings.ToLower(f.Actor))
	}
	if f.Action != "" {
		where = append(where, "(action = ? OR substr(action, 1, ?) = ?)")
		args = append(args, f.Action, len(f.Action)+1, f.Action+".")
	}
	if f.Outcome != "" {
		where = append(where, "outcome = ?")
		args = append(args, f.Outcome)
	}
	if !f.Since.IsZero() {
		where = append(where, "ts >= ?")
		args = append(args, f.Since.UnixNano())
	}
	if !f.Until.IsZero() {
		where = append(where, "ts < ?")
		args = append(args, f.Until.UnixNano())
	}
	if f.Cursor > 0 {
		where = append(where, "id < ?")
		args = append(args, f.Cursor)
	}
	q := `SELECT id, ts, actor_kind, actor_id, actor, ip, action, target_type, target_id, details, outcome FROM audit_log`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	p := Page{Entries: []Entry{}}
	for rows.Next() {
		var e Entry
		var ts int64
		var details string
		if err := rows.Scan(&e.ID, &ts, &e.ActorKind, &e.ActorID, &e.Actor, &e.IP, &e.Action,
			&e.TargetType, &e.TargetID, &details, &e.Outcome); err != nil {
			return Page{}, err
		}
		e.TS = time.Unix(0, ts).UTC()
		if details != "" {
			if err := json.Unmarshal([]byte(details), &e.Details); err != nil {
				e.Details = map[string]any{"unparsed": details}
			}
		}
		p.Entries = append(p.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	if len(p.Entries) > limit {
		p.Entries = p.Entries[:limit]
		p.NextCursor = p.Entries[limit-1].ID
	}
	return p, nil
}

// Prune deletes entries older than before and returns how many were removed.
func (l *Log) Prune(ctx context.Context, before time.Time) (int64, error) {
	if l == nil {
		return 0, nil
	}
	res, err := l.db.ExecContext(ctx, `DELETE FROM audit_log WHERE ts < ?`, before.UnixNano())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
