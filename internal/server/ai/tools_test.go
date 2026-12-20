package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func testTools(t *testing.T) (DataTools, int64) {
	t.Helper()
	ctx := context.Background()
	s, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().Truncate(time.Minute)
	agg := ingest.NewAggregator(s)
	for m := range 10 {
		ts := now.Add(time.Duration(m-10) * time.Minute)
		agg.Span(&store.SpanRow{
			Service: "api", Name: "GET /", Kind: 2, Start: ts.UnixNano(), Dur: 15e6,
			SpanID: []byte{byte(m), 0, 0, 0, 0, 0, 0, 1},
		}, m%2 == 0)
	}
	if err := agg.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}
	s.TouchService("api", "", now.UnixNano())
	repo := incidents.NewRepo(s.Meta)
	inc := &incidents.Incident{
		Status: incidents.StatusOpen, Severity: "warning", Title: "api slowed down",
		StartedAt: now.Add(-5 * time.Minute), DetectedAt: now, LastActivity: now, UpdatedAt: now,
		Services: []string{"api"}, Signals: []incidents.Signal{},
	}
	if err := repo.Save(ctx, inc); err != nil {
		t.Fatal(err)
	}
	return DataTools{
		Q: query.NewEngine(s), Incidents: repo, Now: func() time.Time { return now.Add(time.Minute) },
		Retention: query.Retention{Raw: 24 * time.Hour, OneMinute: 24 * time.Hour},
	}, inc.ID
}

func TestDataTools(t *testing.T) {
	tools, incID := testTools(t)
	ctx := context.Background()
	ok := map[string]string{
		"list_services":     `{"from":"now-1h"}`,
		"service_red":       `{"service":"api","step":"1m"}`,
		"list_dependencies": `{}`,
		"search_logs":       `{"query":"level:>=warn","limit":500}`,
		"top_errors":        `{"service":"api"}`,
		"search_traces":     `{"service":"api","errors_only":true,"slowest":true}`,
		"list_metrics":      `{}`,
		"list_events":       `{"from":"2020-01-01T00:00:00Z"}`,
		"list_incidents":    `{"status":"open"}`,
		"get_incident":      `{"id":` + jsonInt(incID) + `}`,
	}
	for name, input := range ok {
		res, _, err := tools.Call(ctx, name, json.RawMessage(input))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !json.Valid([]byte(res)) || len(res) > MaxToolResult+4 {
			t.Errorf("%s: bad result %q", name, res)
		}
	}
	res, links, err := tools.Call(ctx, "list_services", nil)
	if err != nil || !strings.Contains(res, `"name":"api"`) || links != nil {
		t.Fatalf("list_services: %v %s", err, res)
	}
	res, links, err = tools.Call(ctx, "service_red", json.RawMessage(`{"service":"api"}`))
	if err != nil || !strings.Contains(res, `"calls"`) || len(links) != 1 || links[0].Type != "service" {
		t.Fatalf("service_red: %v %s %+v", err, res, links)
	}
	if _, links, _ := tools.Call(ctx, "get_incident", json.RawMessage(`{"id":`+jsonInt(incID)+`}`)); len(links) != 1 || links[0].Type != "incident" {
		t.Fatalf("incident links: %+v", links)
	}

	bad := map[string]string{
		"nope":           `{}`,
		"service_red":    `{}`,
		"query_metric":   `{"name":"x","agg":"median"}`,
		"get_trace":      `{"trace_id":"xyz"}`,
		"get_incident":   `{"id":999}`,
		"list_incidents": `{"status":"maybe"}`,
		"search_logs":    `{"query":"level:loud"}`,
		"list_services":  `{"from":"yesterday"}`,
		"top_errors":     `{"from":"now","to":"now-1h"}`,
		"list_events":    `{"to":"soon"}`,
	}
	for name, input := range bad {
		_, _, err := tools.Call(ctx, name, json.RawMessage(input))
		var ie *InputError
		if !errors.As(err, &ie) {
			t.Errorf("%s %s: want an input error, got %v", name, input, err)
		}
	}
	if _, _, err := tools.Call(ctx, "get_trace", json.RawMessage(`{"trace_id":"0102030405060708090a0b0c0d0e0f10"}`)); err == nil {
		t.Error("unknown trace")
	}
	if _, _, err := tools.Call(ctx, "list_services", json.RawMessage(`[1]`)); err == nil {
		t.Error("non-object input")
	}
	if len(tools.Defs()) != len(toolDefs) {
		t.Error("defs")
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestTimeRangeAndStep(t *testing.T) {
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	from, to, err := timeRange(toolInput{}, now)
	if err != nil || !to.Equal(now) || to.Sub(from) != time.Hour {
		t.Fatalf("default: %v %v %v", from, to, err)
	}
	from, to, err = timeRange(toolInput{From: "now-30d", To: "2030-01-01T00:00:00Z"}, now)
	if err != nil || !to.Equal(now) || to.Sub(from) != maxRange {
		t.Fatalf("clamped: %v %v %v", from, to, err)
	}
	if from, _, err := timeRange(toolInput{From: jsonInt(now.Unix() - 7200)}, now); err != nil || from.Unix() != now.Unix()-7200 {
		t.Fatalf("unix: %v %v", from, err)
	}
	for _, c := range []struct {
		step string
		span time.Duration
		want time.Duration
	}{{"", time.Hour, time.Minute}, {"", 6 * time.Hour, 5 * time.Minute}, {"", 7 * 24 * time.Hour, 6 * time.Hour}, {"", 365 * 24 * time.Hour, 24 * time.Hour}, {"15m", time.Hour, 15 * time.Minute}} {
		if got, err := stepFor(c.step, now.Add(-c.span), now); err != nil || got != c.want {
			t.Errorf("stepFor(%q, %v) = %v %v", c.step, c.span, got, err)
		}
	}
	if _, err := stepFor("10s", now.Add(-time.Hour), now); err == nil {
		t.Error("sub-minute step")
	}
	if clamp(0, 1, 50, 30) != 30 || clamp(500, 1, 50, 30) != 50 || round(1.23456) != 1.235 {
		t.Error("clamp/round")
	}
	if cut("héllo", 2) != "h…" || clean("a\x00b<c>", 100) != "a b‹c›" {
		t.Error("cut/clean")
	}
}
