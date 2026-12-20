package query

import "testing"

func TestCompareDeploy(t *testing.T) {
	base := REDWindow{Calls: 1000, Errors: 5, ErrorRate: 0.005, P95: 100}
	cases := []struct {
		name     string
		before   REDWindow
		after    REDWindow
		complete bool
		want     string
		reasons  int
	}{
		{"steady", base, base, true, VerdictOK, 0},
		{"error spike", base, REDWindow{Calls: 1000, ErrorRate: 0.05, P95: 100}, true, VerdictRegression, 1},
		{"small error rise", base, REDWindow{Calls: 1000, ErrorRate: 0.008, P95: 100}, true, VerdictOK, 0},
		{"latency", base, REDWindow{Calls: 1000, ErrorRate: 0.005, P95: 200}, true, VerdictRegression, 1},
		{"tiny latency rise", REDWindow{Calls: 1000, P95: 4}, REDWindow{Calls: 1000, P95: 9}, true, VerdictOK, 0},
		{"both", base, REDWindow{Calls: 1000, ErrorRate: 0.2, P95: 900}, true, VerdictRegression, 2},
		{"pending", base, REDWindow{Calls: 10}, false, VerdictPending, 0},
		{"early regression", base, REDWindow{Calls: 50, ErrorRate: 0.5, P95: 100}, false, VerdictRegression, 1},
		{"no traffic before", REDWindow{Calls: 3}, base, true, VerdictNoData, 0},
	}
	for _, c := range cases {
		v, r := CompareDeploy(c.before, c.after, c.complete)
		if v != c.want || len(r) != c.reasons {
			t.Errorf("%s: %s %v, want %s with %d reasons", c.name, v, r, c.want, c.reasons)
		}
	}
}
