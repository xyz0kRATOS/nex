package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

const testPW = "correct horse battery"

func mustUser(t *testing.T, a *Auth, email, role string) User {
	t.Helper()
	u, err := a.CreateUser(context.Background(), email, testPW, role)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func adminCount(t *testing.T, a *Auth) int {
	t.Helper()
	us, err := a.ListUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, u := range us {
		if u.Role == RoleAdmin {
			n++
		}
	}
	return n
}

func TestLastAdminGuard(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	root := mustUser(t, a, "root@x.io", RoleAdmin)
	vic := mustUser(t, a, "vic@x.io", RoleViewer)

	if err := a.SetRole(ctx, root.ID, RoleViewer); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("demote last admin: %v", err)
	}
	if err := a.DeleteUser(ctx, root.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("delete last admin: %v", err)
	}
	if err := a.SetRole(ctx, root.ID, RoleAdmin); err != nil {
		t.Fatalf("no-op role change on last admin: %v", err)
	}
	if err := a.SetRole(ctx, 999, RoleViewer); !errors.Is(err, ErrNoUser) {
		t.Fatalf("unknown user: %v", err)
	}
	if err := a.DeleteUser(ctx, 999); !errors.Is(err, ErrNoUser) {
		t.Fatalf("delete unknown user: %v", err)
	}
	if err := a.SetRole(ctx, vic.ID, "owner"); err == nil {
		t.Fatal("bad role accepted")
	}

	// With a second admin, the first can be demoted, then not the second.
	if err := a.SetRole(ctx, vic.ID, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRole(ctx, root.ID, RoleViewer); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteUser(ctx, vic.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("delete remaining admin: %v", err)
	}
	if err := a.DeleteUser(ctx, root.ID); err != nil { // a viewer now
		t.Fatal(err)
	}
	if _, err := a.GetUser(ctx, root.ID); !errors.Is(err, ErrNoUser) {
		t.Fatalf("deleted user still there: %v", err)
	}
	if n := adminCount(t, a); n != 1 {
		t.Fatalf("%d admins", n)
	}
}

// Two admins demoting each other at the same time must leave one admin.
func TestLastAdminGuardConcurrent(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	for round := range 5 {
		x := mustUser(t, a, "x"+string(rune('a'+round))+"@x.io", RoleAdmin)
		y := mustUser(t, a, "y"+string(rune('a'+round))+"@x.io", RoleAdmin)
		// Everyone else is demoted first so x and y are the only admins.
		us, _ := a.ListUsers(ctx)
		for _, u := range us {
			if u.ID != x.ID && u.ID != y.ID && u.Role == RoleAdmin {
				if err := a.SetRole(ctx, u.ID, RoleViewer); err != nil {
					t.Fatal(err)
				}
			}
		}
		var wg sync.WaitGroup
		wg.Go(func() { _ = a.SetRole(ctx, x.ID, RoleViewer) })
		wg.Go(func() { _ = a.DeleteUser(ctx, y.ID) })
		wg.Wait()
		if n := adminCount(t, a); n < 1 {
			t.Fatalf("round %d: no admin left", round)
		}
	}
}

func TestSessionsAdmin(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	root := mustUser(t, a, "root@x.io", RoleAdmin)
	vic := mustUser(t, a, "vic@x.io", RoleViewer)
	var vicSessions []string
	for range 3 {
		s, _, err := a.CreateSession(ctx, vic.ID, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		vicSessions = append(vicSessions, s)
	}
	rootSession, _, err := a.CreateSession(ctx, root.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CreateSession(ctx, root.ID, -time.Hour); err != nil { // expired: not counted
		t.Fatal(err)
	}

	counts, err := a.SessionCounts(ctx)
	if err != nil || counts[vic.ID] != 3 || counts[root.ID] != 1 {
		t.Fatalf("counts %v %v", counts, err)
	}
	details, err := a.ListUserDetails(ctx)
	if err != nil || len(details) != 2 {
		t.Fatalf("details %v %v", details, err)
	}
	for _, d := range details {
		if d.CreatedAt.IsZero() || time.Since(d.CreatedAt) > time.Minute {
			t.Errorf("%s created_at %v", d.Email, d.CreatedAt)
		}
		if d.Email == "vic@x.io" && (d.Sessions != 3 || d.Role != RoleViewer) {
			t.Errorf("vic: %+v", d)
		}
	}

	n, err := a.RevokeUserSessions(ctx, vic.ID)
	if err != nil || n != 3 {
		t.Fatalf("revoked %d %v", n, err)
	}
	for _, s := range vicSessions {
		if _, err := a.SessionUser(ctx, s); !errors.Is(err, ErrInvalid) {
			t.Fatal("revoked session still valid")
		}
	}
	if _, err := a.SessionUser(ctx, rootSession); err != nil {
		t.Fatal("other user's session revoked")
	}
	if _, err := a.RevokeUserSessions(ctx, 999); !errors.Is(err, ErrNoUser) {
		t.Fatalf("unknown user: %v", err)
	}

	// Deleting a user ends their sessions.
	s, _, _ := a.CreateSession(ctx, vic.ID, time.Hour)
	if err := a.DeleteUser(ctx, vic.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SessionUser(ctx, s); !errors.Is(err, ErrInvalid) {
		t.Fatal("deleted user's session still valid")
	}
}

func TestResetPassword(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	vic := mustUser(t, a, "vic@x.io", RoleViewer)
	s, _, _ := a.CreateSession(ctx, vic.ID, time.Hour)
	pw, err := a.ResetPassword(ctx, vic.ID)
	if err != nil || len(pw) != 20 {
		t.Fatalf("reset: %q %v", pw, err)
	}
	if _, err := a.Login(ctx, "vic@x.io", testPW); !errors.Is(err, ErrInvalid) {
		t.Fatal("old password still works")
	}
	if _, err := a.Login(ctx, "vic@x.io", pw); err != nil {
		t.Fatal("new password rejected")
	}
	if _, err := a.SessionUser(ctx, s); !errors.Is(err, ErrInvalid) {
		t.Fatal("session survived a reset")
	}
	if _, err := a.ResetPassword(ctx, 999); !errors.Is(err, ErrNoUser) {
		t.Fatalf("unknown user: %v", err)
	}
}

func TestGetToken(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	_, tok, err := a.CreateToken(ctx, "ci", KindRead)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"1", tok.Prefix} {
		got, err := a.GetToken(ctx, key)
		if err != nil || got.ID != tok.ID || got.Name != "ci" {
			t.Errorf("GetToken(%q) = %+v %v", key, got, err)
		}
	}
	if _, err := a.GetToken(ctx, "42"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown token: %v", err)
	}
}
