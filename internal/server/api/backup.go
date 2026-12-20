package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/backup"
)

// Backups (docs/backup.md): POST /api/v1/admin/backup streams a backup
// archive. It takes an admin session (with Content-Type application/json,
// like every cookie-authenticated write) or a backup token for automation
// (nexctl backup).

func (a *API) registerBackup(mux *http.ServeMux) {
	mux.Handle("POST /api/v1/admin/backup", a.requireBackup(http.HandlerFunc(a.backup)))
}

// requireBackup admits backup tokens and admin sessions. Other valid tokens
// get 403, unknown ones 401.
func (a *API) requireBackup(next http.Handler) http.Handler {
	admin := a.requireAdmin(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			admin.ServeHTTP(w, r)
			return
		}
		if id, _, err := a.Auth.VerifyToken(r.Context(), tok, auth.KindBackup); err == nil {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, Principal{TokenID: id})))
			return
		}
		if _, err := a.Auth.Verify(r.Context(), tok, ""); err == nil {
			writeErr(w, http.StatusForbidden, "a backup token or an admin session is required")
			return
		}
		writeErr(w, http.StatusUnauthorized, "a valid backup token or an admin session is required")
	})
}

type backupRequest struct {
	MetaOnly bool   `json:"meta_only"`
	Since    string `json:"since"`
	Until    string `json:"until"`
}

// POST /api/v1/admin/backup {"meta_only", "since", "until"} (body optional
// for token callers). since/until take RFC 3339, YYYY-MM-DD or a duration
// ago ("7d").
func (a *API) backup(w http.ResponseWriter, r *http.Request) {
	if a.Backups == nil {
		writeErr(w, http.StatusNotImplemented, "the storage backend does not support backups")
		return
	}
	var req backupRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	now := time.Now()
	since, err := backup.ParseTime(req.Since, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "since: "+err.Error())
		return
	}
	until, err := backup.ParseTime(req.Until, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "until: "+err.Error())
		return
	}
	if !since.IsZero() && !until.IsZero() && !since.Before(until) {
		writeErr(w, http.StatusBadRequest, "since must be before until")
		return
	}

	out := &lazyHeaders{w: w, name: backup.FileName(now, req.MetaOnly)}
	start := time.Now()
	m, err := a.Backups.Write(r.Context(), out, backup.Options{MetaOnly: req.MetaOnly, Since: since, Until: until})
	ae := a.auditEntry(r, audit.ActionBackup)
	ae.Details = map[string]any{"meta_only": req.MetaOnly, "since": req.Since, "until": req.Until, "bytes": out.n}
	if err != nil {
		ae.Outcome = audit.OutcomeFailure
		ae.Details["error"] = err.Error()
	} else {
		ae.Details["files"] = len(m.Files)
	}
	a.record(r, ae)
	switch {
	case errors.Is(err, backup.ErrBusy):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case err != nil && !out.started:
		a.internal(w, err)
		return
	case err != nil:
		// The archive is partly sent: abort the response so the client sees
		// a truncated download rather than a short "successful" one.
		a.Log.Error("backup download failed", "err", err, "bytes_sent", out.n)
		panic(http.ErrAbortHandler)
	}
	p, _ := r.Context().Value(principalKey{}).(Principal)
	by := "token"
	if p.User != nil {
		by = p.User.Email
	}
	a.Log.Info("backup downloaded", "by", by, "token_id", p.TokenID, "files", len(m.Files),
		"bytes", out.n, "duration", time.Since(start).Round(time.Millisecond).String())
}

// lazyHeaders sets the download headers on the first write, so errors before
// any data is produced still get a JSON error response.
type lazyHeaders struct {
	w       http.ResponseWriter
	name    string
	n       int64
	started bool
}

func (l *lazyHeaders) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		h := l.w.Header()
		h.Set("Content-Type", "application/gzip")
		h.Set("Content-Disposition", `attachment; filename="`+l.name+`"`)
		h.Set("Cache-Control", "no-store")
		l.w.WriteHeader(http.StatusOK)
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}
