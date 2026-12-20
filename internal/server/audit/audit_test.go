package audit

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func newLog(t *testing.T) *Log {
	t.Helper()
	s, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return New(s.Meta)
}

func TestRecordAndList(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	entries := []Entry{
		{TS: base, ActorKind: ActorUser, ActorID: 1, Actor: "root@x.io", IP: "192.0.2.1", Action: ActionLogin},
		{TS: base.Add(time.Minute), ActorKind: ActorAnonymous, Actor: "eve@x.io", Action: ActionLogin, Outcome: OutcomeFailure},
		{
			TS: base.Add(2 * time.Minute), ActorKind: ActorUser, ActorID: 1, Actor: "root@x.io", Action: ActionUserCreate,
			TargetType: "user", TargetID: "2", Details: map[string]any{"email": "vic@x.io", "role": "viewer"},
		},
		{TS: base.Add(3 * time.Minute), ActorKind: ActorCLI, Actor: "nexctl", Action: ActionTokenCreate, TargetType: "token", TargetID: "1"},
		{TS: base.Add(4 * time.Minute), ActorKind: ActorUser, ActorID: 1, Actor: "root@x.io", Action: "username.odd"},
	}
	for _, e := range entries {
		if err := l.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Record(ctx, Entry{Action: "x"}); err == nil {
		t.Error("entry without actor kind accepted")
	}

	all, err := l.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Entries) != 5 || all.Entries[0].Action != "username.odd" || all.NextCursor != 0 {
		t.Fatalf("list: %+v", all)
	}
	if all.Entries[4].Outcome != OutcomeSuccess || all.Entries[3].Outcome != OutcomeFailure {
		t.Errorf("outcomes: %+v", all.Entries)
	}
	if got := all.Entries[2].Details["email"]; got != "vic@x.io" {
		t.Errorf("details round trip: %v", all.Entries[2].Details)
	}

	for _, c := range []struct {
		name string
		f    Filter
		want int
	}{
		{"actor substring, case-insensitive", Filter{Actor: "ROOT@"}, 3},
		{"action exact", Filter{Action: ActionLogin}, 2},
		{"action prefix is dotted", Filter{Action: "user"}, 1}, // not username.odd
		{"outcome", Filter{Outcome: OutcomeFailure}, 1},
		{"since", Filter{Since: base.Add(3 * time.Minute)}, 2},
		{"until is exclusive", Filter{Until: base.Add(time.Minute)}, 1},
	} {
		p, err := l.List(ctx, c.f)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Entries) != c.want {
			t.Errorf("%s: got %d entries, want %d", c.name, len(p.Entries), c.want)
		}
	}

	// Paging with the cursor visits everything once.
	seen := map[int64]bool{}
	f := Filter{Limit: 2}
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("cursor loops")
		}
		p, err := l.List(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range p.Entries {
			if seen[e.ID] {
				t.Fatalf("entry %d seen twice", e.ID)
			}
			seen[e.ID] = true
		}
		if p.NextCursor == 0 {
			break
		}
		f.Cursor = p.NextCursor
	}
	if len(seen) != 5 {
		t.Errorf("paged %d entries, want 5", len(seen))
	}
}

func TestSecretsNeverStored(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	const tok = "nexr_abcdefghijklmnopqrstuvwxyzABCDEF"
	err := l.Record(ctx, Entry{
		ActorKind: ActorUser, Actor: "root@x.io", Action: ActionAdminRequest, TargetID: tok,
		Details: map[string]any{
			"password":     "hunter2hunter2",
			"Secret":       "s3cr3t",
			"api_key":      "sk-ant-xyz",
			"nested":       map[string]any{"client_secret": "abc", "ok": "fine", "list": []any{"see " + tok}},
			"header":       map[string]string{"Authorization": "Bearer xyz"},
			"note":         "the token is " + tok,
			"strings":      []string{tok},
			"struct":       struct{ Password, Name string }{"pw-in-struct", "n"},
			"routing_key":  "pd-key",
			"session_hash": "deadbeef",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := l.db.QueryRow(`SELECT actor || target_id || details FROM audit_log`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"hunter2", "s3cr3t", "sk-ant", `"abc"`, "Bearer xyz", tok, "pw-in-struct", "pd-key", "deadbeef"} {
		if strings.Contains(raw, s) {
			t.Errorf("secret %q stored: %s", s, raw)
		}
	}
	for _, s := range []string{`"ok":"fine"`, `"Name":"n"`} {
		if !strings.Contains(raw, s) {
			t.Errorf("harmless value %s lost: %s", s, raw)
		}
	}
}

func TestLongFieldsClipped(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	long := strings.Repeat("é", 1000)
	if err := l.Record(ctx, Entry{ActorKind: ActorAnonymous, Actor: long, Action: ActionLogin}); err != nil {
		t.Fatal(err)
	}
	p, err := l.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if a := p.Entries[0].Actor; len(a) > maxField+len("…") || !strings.HasSuffix(a, "…") || !strings.HasPrefix(a, "éé") {
		t.Errorf("actor not clipped on a rune boundary: %d bytes", len(a))
	}
}

func TestPrune(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	now := time.Now()
	for _, age := range []time.Duration{400 * 24 * time.Hour, 366 * 24 * time.Hour, 10 * 24 * time.Hour, 0} {
		if err := l.Record(ctx, Entry{TS: now.Add(-age), ActorKind: ActorSystem, Action: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := l.Prune(ctx, now.Add(-365*24*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("pruned %d (%v), want 2", n, err)
	}
	p, _ := l.List(ctx, Filter{})
	if len(p.Entries) != 2 {
		t.Errorf("%d entries left, want 2", len(p.Entries))
	}
}

func TestNilLog(t *testing.T) {
	var l *Log
	ctx := context.Background()
	if err := l.Record(ctx, Entry{ActorKind: ActorSystem, Action: "x"}); err != nil {
		t.Error(err)
	}
	if p, err := l.List(ctx, Filter{}); err != nil || len(p.Entries) != 0 {
		t.Error(p, err)
	}
	if n, err := l.Prune(ctx, time.Now()); err != nil || n != 0 {
		t.Error(n, err)
	}
}

func TestConcurrentRecord(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for range 40 {
		wg.Go(func() {
			errs <- l.Record(ctx, Entry{ActorKind: ActorSystem, Action: "x"})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	p, _ := l.List(ctx, Filter{})
	if len(p.Entries) != 40 {
		t.Errorf("%d entries, want 40", len(p.Entries))
	}
}
