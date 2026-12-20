package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Account sources (users.auth_source).
const (
	SourceLocal = "local"
	SourceOIDC  = "oidc"
)

// Errors from OIDCUser. Callers show users a generic message; these are for
// the server log.
var (
	// ErrNoAccount: no linked account and auto-create is off.
	ErrNoAccount = errors.New("no account is linked to this identity and auto_create is off")
	// ErrEmailTaken: a local account already uses the identity's email and
	// linking by email is off (or the email is unverified, or that account is
	// linked to another identity).
	ErrEmailTaken = errors.New("a local account already uses this email and cannot be linked")
)

// OIDCIdentity is a verified identity from the OIDC provider, with the
// sign-in policy (role, provisioning) already applied.
type OIDCIdentity struct {
	// Subject identifies the user at the provider: "<issuer> <sub>".
	Subject       string
	Email         string
	EmailVerified bool
	// Role is assigned to new accounts, and to existing ones when SyncRole.
	Role     string
	SyncRole bool
	// AutoCreate provisions an account on first login.
	AutoCreate bool
	// LinkByEmail links an unlinked local account with the same verified email.
	LinkByEmail bool
}

// OIDCSubject builds the stored subject for an issuer and sub claim. Issuer
// URLs contain no spaces, so the pair can't be ambiguous.
func OIDCSubject(issuer, sub string) string { return issuer + " " + sub }

// OIDCUser finds or creates the account for a verified OIDC identity: by
// linked subject first, then (only if allowed) by verified email, then by
// creating one. Roles are re-synced when id.SyncRole.
func (a *Auth) OIDCUser(ctx context.Context, id OIDCIdentity) (User, error) {
	if id.Subject == "" || !strings.Contains(id.Subject, " ") {
		return User{}, errors.New("oidc: empty subject")
	}
	if id.Role != RoleAdmin && id.Role != RoleViewer {
		return User{}, fmt.Errorf("oidc: bad role %q", id.Role)
	}
	email := strings.ToLower(strings.TrimSpace(id.Email))
	for attempt := 0; ; attempt++ {
		u, err := a.oidcUser(ctx, id, email)
		// Two first logins of the same identity at once: the loser of the
		// insert finds the winner's row on retry.
		if err != nil && attempt == 0 && isUniqueViolation(err) {
			continue
		}
		return u, err
	}
}

func (a *Auth) oidcUser(ctx context.Context, id OIDCIdentity, email string) (User, error) {
	var u User
	err := a.db.QueryRowContext(ctx, `SELECT id, email, role FROM users WHERE oidc_subject = ?`, id.Subject).
		Scan(&u.ID, &u.Email, &u.Role)
	switch {
	case err == nil:
		return a.syncRole(ctx, u, id)
	case !errors.Is(err, sql.ErrNoRows):
		return User{}, err
	}

	if email == "" {
		return User{}, errors.New("oidc: identity has no email")
	}
	var linked string
	err = a.db.QueryRowContext(ctx, `SELECT id, email, role, oidc_subject FROM users WHERE email = ?`, email).
		Scan(&u.ID, &u.Email, &u.Role, &linked)
	switch {
	case err == nil && linked == id.Subject:
		// Created by a concurrent first login of the same identity.
		return a.syncRole(ctx, u, id)
	case err == nil:
		if !id.LinkByEmail || !id.EmailVerified || linked != "" {
			return User{}, ErrEmailTaken
		}
		res, err := a.db.ExecContext(ctx, `UPDATE users SET oidc_subject = ? WHERE id = ? AND oidc_subject = ''`, id.Subject, u.ID)
		if err != nil {
			return User{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return User{}, ErrEmailTaken // linked concurrently
		}
		return a.syncRole(ctx, u, id)
	case !errors.Is(err, sql.ErrNoRows):
		return User{}, err
	}

	if !id.AutoCreate {
		return User{}, ErrNoAccount
	}
	// No password: SSO-only accounts can't use password login (an empty hash
	// never matches), unless an admin sets one with nexctl.
	res, err := a.db.ExecContext(ctx, `INSERT INTO users (email, password_hash, role, created_at, auth_source, oidc_subject)
		VALUES (?, '', ?, ?, ?, ?)`, email, id.Role, time.Now().UnixNano(), SourceOIDC, id.Subject)
	if err != nil {
		return User{}, err
	}
	uid, _ := res.LastInsertId()
	return User{ID: uid, Email: email, Role: id.Role}, nil
}

func (a *Auth) syncRole(ctx context.Context, u User, id OIDCIdentity) (User, error) {
	if !id.SyncRole || u.Role == id.Role {
		return u, nil
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ?`, id.Role, u.ID); err != nil {
		return User{}, err
	}
	u.Role = id.Role
	return u, nil
}

// UserAuthSource returns how an account was created (SourceLocal or
// SourceOIDC) and whether it is linked to an OIDC identity.
func (a *Auth) UserAuthSource(ctx context.Context, userID int64) (source string, linked bool, err error) {
	var subject string
	err = a.db.QueryRowContext(ctx, `SELECT auth_source, oidc_subject FROM users WHERE id = ?`, userID).Scan(&source, &subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrNoUser
	}
	return source, subject != "", err
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
