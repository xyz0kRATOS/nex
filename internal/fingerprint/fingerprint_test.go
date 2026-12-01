package fingerprint

import "testing"

func TestSameErrorSameFingerprint(t *testing.T) {
	groups := [][]string{
		{
			"user 42 not found",
			"user 97 not found",
		},
		{
			`2026-12-01T10:00:00Z ERROR charge failed for order=1234 amount=12.50 trace_id=4bf92f3577b34da6a3ce929d0e0e4736`,
			`2026-12-01T10:05:13.221Z ERROR charge failed for order=99 amount=7 trace_id=0af7651916cd43dd8448eb211c80319c`,
		},
		{
			`dial tcp 10.0.3.7:5432: connect: connection refused`,
			`dial tcp 172.18.0.2:5432: connect: connection refused`,
		},
		{
			`timeout after 3000ms calling "payments" (attempt 2)`,
			`timeout after 812ms calling "inventory" (attempt 1)`,
		},
		{
			`GET /api/orders/123?page=2 500`,
			`GET /api/orders/456?page=9&x=1 500`,
		},
		{
			"panic: runtime error: index out of range [5] with length 3\n\ngoroutine 1 [running]:",
			"panic: runtime error: index out of range [7] with length 2\n\ngoroutine 9 [running]:",
		},
	}
	seen := map[int64]string{}
	for _, g := range groups {
		t0, h0 := Of(g[0])
		for _, m := range g[1:] {
			if tm, h := Of(m); h != h0 {
				t.Errorf("different fingerprints:\n  %q -> %q\n  %q -> %q", g[0], t0, m, tm)
			}
		}
		if prev, dup := seen[h0]; dup {
			t.Errorf("unrelated messages collide: %q and %q", prev, t0)
		}
		seen[h0] = t0
	}
}

func TestTemplateReadable(t *testing.T) {
	got := Template("user 42 logged in from 10.0.0.1 at 12:30:01")
	if got != "user <*> logged in from <*> at <*>" {
		t.Fatalf("got %q", got)
	}
	if Template("connection refused") != "connection refused" {
		t.Fatal("text without variables must be unchanged")
	}
	// Words that merely contain hex letters are not masked.
	if got := Template("cache added to database"); got != "cache added to database" {
		t.Fatalf("got %q", got)
	}
}
