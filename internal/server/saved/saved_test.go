package saved

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func newRepo(t *testing.T) *Repo {
	t.Helper()
	s, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return New(s.Meta)
}

var (
	alice = Caller{UserID: 1}
	bob   = Caller{UserID: 2}
	admin = Caller{UserID: 3, Admin: true}
	token = Caller{}
)

func TestSearchVisibilityAndPermissions(t *testing.T) {
	r := newRepo(t)
	ctx := context.Background()

	mine, err := r.CreateSearch(ctx, alice, Search{Name: " declined ", Query: `"payment declined"`, Range: "1h"})
	if err != nil {
		t.Fatal(err)
	}
	if mine.Name != "declined" || !mine.Mine || mine.OwnerID != 1 {
		t.Fatalf("created = %+v", mine)
	}
	if _, err := r.CreateSearch(ctx, alice, Search{Name: "x", Shared: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer sharing: %v", err)
	}
	if _, err := r.CreateSearch(ctx, token, Search{Name: "x"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("token create: %v", err)
	}
	shared, err := r.CreateSearch(ctx, admin, Search{Name: "errors", Query: "level:>=error", Shared: true, From: 1000, To: 2000})
	if err != nil {
		t.Fatal(err)
	}

	list := func(c Caller) []string {
		ss, err := r.Searches(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, s := range ss {
			names = append(names, s.Name)
		}
		return names
	}
	if got := strings.Join(list(alice), ","); got != "declined,errors" {
		t.Errorf("alice sees %s", got)
	}
	if got := strings.Join(list(bob), ","); got != "errors" {
		t.Errorf("bob sees %s", got)
	}
	if got := strings.Join(list(token), ","); got != "errors" {
		t.Errorf("token sees %s", got)
	}

	// Bob can neither change nor see alice's private search.
	if err := r.DeleteSearch(ctx, bob, mine.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob delete private: %v", err)
	}
	if err := r.DeleteSearch(ctx, bob, shared.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("bob delete shared: %v", err)
	}
	mine.Query = "timeout"
	up, err := r.UpdateSearch(ctx, alice, mine)
	if err != nil || up.Query != "timeout" {
		t.Fatalf("update: %+v %v", up, err)
	}
	mine.Shared = true
	if _, err := r.UpdateSearch(ctx, alice, mine); !errors.Is(err, ErrForbidden) {
		t.Errorf("viewer making shared: %v", err)
	}
	if err := r.DeleteSearch(ctx, alice, mine.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.DeleteSearch(ctx, admin, shared.ID); err != nil {
		t.Fatal(err)
	}
	if len(list(alice)) != 0 {
		t.Error("not deleted")
	}
}

func TestSearchValidation(t *testing.T) {
	r := newRepo(t)
	ctx := context.Background()
	for _, s := range []Search{
		{Name: ""},
		{Name: "x", Range: "1 hour"},
		{Name: "x", From: 5, To: 1},
		{Name: "x", Query: strings.Repeat("a", MaxQuery+1)},
	} {
		if _, err := r.CreateSearch(ctx, alice, s); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}

func TestDashboards(t *testing.T) {
	r := newRepo(t)
	ctx := context.Background()
	d := Dashboard{Name: "checkout", Spec: Spec{Range: "6h", Panels: []Panel{
		{ID: "a", Type: "metric", W: 40, H: 0, Metric: &MetricPanel{Name: "http.requests", Agg: "rate"}},
		{ID: "b", Type: "red", W: 4, H: 2, RED: &REDPanel{Service: "checkout", Show: "latency"}},
		{ID: "c", Type: "logs", W: 6, H: 2, Logs: &LogsPanel{Query: "level:error"}},
		{ID: "d", Type: "stat", W: 3, H: 1, Stat: &StatPanel{Source: "red", Reduce: "avg"}, RED: &REDPanel{Service: "checkout", Show: "errors"}},
	}}}
	got, err := r.CreateDashboard(ctx, alice, d)
	if err != nil {
		t.Fatal(err)
	}
	if p := got.Spec.Panels[0]; p.W != 12 || p.H != 1 {
		t.Errorf("sizes not clamped: %+v", p)
	}
	if _, err := r.Dashboard(ctx, bob, got.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob sees private dashboard: %v", err)
	}
	got.Name = "checkout v2"
	got.Spec.Panels = got.Spec.Panels[:1]
	up, err := r.UpdateDashboard(ctx, alice, got)
	if err != nil || up.Name != "checkout v2" || len(up.Spec.Panels) != 1 {
		t.Fatalf("update: %+v %v", up, err)
	}
	all, _ := r.Dashboards(ctx, alice)
	if len(all) != 1 || !all[0].Mine {
		t.Fatalf("list: %+v", all)
	}
	if err := r.DeleteDashboard(ctx, alice, got.ID); err != nil {
		t.Fatal(err)
	}

	sh, err := r.CreateDashboard(ctx, admin, Dashboard{Name: "team", Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Dashboard(ctx, token, sh.ID); err != nil {
		t.Errorf("token can't read shared: %v", err)
	}
	if _, err := r.UpdateDashboard(ctx, bob, sh); !errors.Is(err, ErrForbidden) {
		t.Errorf("bob edits shared: %v", err)
	}
}

func TestSpecValidation(t *testing.T) {
	bad := []Spec{
		{Panels: []Panel{{ID: "a", Type: "pie"}}},
		{Panels: []Panel{{ID: "a b", Type: "logs", Logs: &LogsPanel{}}}},
		{Panels: []Panel{{ID: "a", Type: "logs", Logs: &LogsPanel{}}, {ID: "a", Type: "logs", Logs: &LogsPanel{}}}},
		{Panels: []Panel{{ID: "a", Type: "metric"}}},
		{Panels: []Panel{{ID: "a", Type: "metric", Metric: &MetricPanel{Name: "x", Agg: "median"}}}},
		{Panels: []Panel{{ID: "a", Type: "red", RED: &REDPanel{Service: "x", Show: "cpu"}}}},
		{Panels: []Panel{{ID: "a", Type: "stat", Stat: &StatPanel{Source: "stat", Reduce: "avg"}}}},
		{Panels: []Panel{{ID: "a", Type: "stat", Stat: &StatPanel{Source: "logs", Reduce: "p99"}, Logs: &LogsPanel{}}}},
		{Range: "forever"},
	}
	for i, s := range bad {
		if err := s.Validate(); err == nil {
			t.Errorf("spec %d accepted", i)
		}
	}
	many := Spec{}
	for i := range MaxPanels + 1 {
		many.Panels = append(many.Panels, Panel{ID: string(rune('a'+i%26)) + strings.Repeat("x", i/26), Type: "logs", Logs: &LogsPanel{}})
	}
	if err := many.Validate(); err == nil {
		t.Error("too many panels accepted")
	}
}
