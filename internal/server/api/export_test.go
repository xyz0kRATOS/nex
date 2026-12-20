package api

import (
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/query"
)

func TestCSVSafe(t *testing.T) {
	cases := map[string]string{
		"":              "",
		"hello":         "hello",
		"=1+2":          "'=1+2",
		"+cmd":          "'+cmd",
		"-2":            "'-2",
		"@SUM(A1)":      "'@SUM(A1)",
		"\t=x":          "'\t=x",
		"\r=x":          "'\r=x",
		"a=b":           "a=b",
		"payment -fail": "payment -fail",
	}
	for in, want := range cases {
		if got := csvSafe(in); got != want {
			t.Errorf("csvSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCSVWritersEscapeTextOnly(t *testing.T) {
	w := httptest.NewRecorder()
	writeMetricCSV(w, query.MetricResult{Name: "=evil", Series: []query.SeriesResult{
		{Labels: map[string]string{"b": "2", "a": "-1"}, Points: [][2]float64{{60, -1.5}}},
	}})
	rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"1970-01-01T00:01:00Z", "'=evil", "a=-1,b=2", "-1.5"}
	if strings.Join(rows[1], "|") != strings.Join(want, "|") {
		t.Errorf("row = %q, want %q", rows[1], want)
	}
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), `attachment; filename="nex-metric-`) {
		t.Errorf("disposition %q", w.Header().Get("Content-Disposition"))
	}

	w = httptest.NewRecorder()
	writeTracesCSV(w, []query.TraceSummary{{TraceID: "ab", Start: time.Unix(0, 0), RootService: "@svc", RootName: "GET /"}})
	if !strings.Contains(w.Body.String(), "'@svc") {
		t.Errorf("traces csv: %s", w.Body.String())
	}
	w = httptest.NewRecorder()
	writeREDCSV(w, "+svc", []query.REDPoint{{Time: time.Unix(60, 0), Calls: 3}})
	if !strings.Contains(w.Body.String(), "'+svc,3,") {
		t.Errorf("red csv: %s", w.Body.String())
	}
}

func TestExportFormat(t *testing.T) {
	for q, ok := range map[string]bool{"": true, "format=csv": true, "format=json": true, "format=xlsx": false} {
		w := httptest.NewRecorder()
		_, got := exportFormat(w, httptest.NewRequest(http.MethodGet, "/x?"+q, nil))
		if got != ok {
			t.Errorf("%q: ok = %v", q, got)
		}
	}
}

func TestRequireUserRejects(t *testing.T) {
	a := &API{}
	h := a.requireUser(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("reached handler") }))
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/dashboards", nil)
	r.Header.Set("Authorization", "Bearer nexr_x") // tokens never write
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d", w.Code)
	}
}
