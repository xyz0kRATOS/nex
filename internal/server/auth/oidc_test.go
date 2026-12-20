package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestOIDCUserConcurrentFirstLogin(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	id := OIDCIdentity{
		Subject: OIDCSubject("https://idp.example", "u1"), Email: "Ann@Example.com", EmailVerified: true,
		Role: RoleViewer, AutoCreate: true,
	}
	const n = 8
	ids := make([]int64, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			u, err := a.OIDCUser(ctx, id)
			ids[i], errs[i] = u.ID, err
		})
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("login %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("concurrent first logins made different accounts: %v", ids)
		}
	}
	if c, _ := a.UserCount(ctx); c != 1 {
		t.Fatalf("%d users", c)
	}
	u, _ := a.GetUser(ctx, ids[0])
	if u.Email != "ann@example.com" {
		t.Fatalf("email %q not normalized", u.Email)
	}
}

func TestOIDCUserRejectsBadInput(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	if _, err := a.OIDCUser(ctx, OIDCIdentity{Subject: "", Email: "a@b.c", Role: RoleViewer, AutoCreate: true}); err == nil {
		t.Fatal("empty subject accepted")
	}
	if _, err := a.OIDCUser(ctx, OIDCIdentity{Subject: OIDCSubject("i", "s"), Email: "a@b.c", Role: "root", AutoCreate: true}); err == nil {
		t.Fatal("bad role accepted")
	}
	if _, err := a.OIDCUser(ctx, OIDCIdentity{Subject: OIDCSubject("i", "s"), Email: "a@b.c", Role: RoleViewer}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("auto_create off: %v", err)
	}
}
