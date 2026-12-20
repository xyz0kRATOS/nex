package promapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

type fixture struct {
	srv     *httptest.Server
	h       *Handler
	read    string // read token
	ingest  string // ingest token
	session string // session cookie value
	t0      time.Time
}

func exec(t *testing.T, p *sqlite.Partitions, ts time.Time, q string, args ...any) {
	t.Helper()
	h, err := p.Acquire(context.Background(), p.KeyFor(ts), true)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if _, err := h.DB.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// newFixture stores ten minutes of data before t0 (a minute boundary):
//   - system.cpu.utilization: gauge, 0.5 every 10s
//   - http.requests: cumulative counter, +10 every 10s (1/s)
//   - jobs.done: delta counter, 2 every 10s (0.2/s)
//   - http.server.duration: cumulative histogram, 10 observations per 10s
//   - log.errors: rollup-only delta counter, 30 per minute
//   - RED: shop GET /cart, 60 calls (6 errors) per minute; edge shop -> db
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	t0 := time.Now().Truncate(time.Minute)
	start := t0.Add(-10 * time.Minute)

	rid, err := st.ResourceID(ctx, store.Resource{Service: "shop", Host: "h1", ContainerName: "c1", Attrs: map[string]string{"service.name": "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	sid := func(name string, typ, temp int, mono bool, labels map[string]string) int64 {
		id, err := st.SeriesID(ctx, store.Series{Name: name, Type: typ, Temporality: temp, Monotonic: mono, ResourceID: rid, Service: "shop", Labels: labels})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	gauge := sid("system.cpu.utilization", store.MetricGauge, 0, false, map[string]string{"cpu.state": "user"})
	counter := sid("http.requests", store.MetricSum, 2, true, map[string]string{"http.method": "GET"})
	delta := sid("jobs.done", store.MetricSum, 1, true, nil)
	hist := sid("http.server.duration", store.MetricHistogram, 2, false, nil)
	logm, err := st.SeriesID(ctx, store.Series{Name: "log.errors", Type: store.MetricSum, Temporality: 1, Monotonic: true, Service: "shop", Labels: map[string]string{"service": "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		ts := start.Add(time.Duration(i) * 10 * time.Second)
		ms := ts.UnixMilli()
		exec(t, st.Metrics, ts, "INSERT INTO points (series_id, ts, value) VALUES (?,?,?),(?,?,?),(?,?,?)",
			gauge, ms, 0.5, counter, ms, float64(10*i), delta, ms, 2.0)
		n := int64(i)
		exec(t, st.Metrics, ts, "INSERT INTO hist_points (series_id, ts, count, sum, bounds, counts) VALUES (?,?,?,?,?,?)",
			hist, ms, 10*n, float64(n), "[0.1,0.5,1]", fmt.Sprintf("[%d,%d,%d,%d]", 5*n, 3*n, n, n))
	}
	for m := range 10 {
		ts := start.Add(time.Duration(m) * time.Minute)
		exec(t, st.Roll1m, ts, "INSERT INTO metric_rollup (series_id, ts, min, max, sum, count, last) VALUES (?,?,?,?,?,?,?)",
			logm, ts.Unix(), 1, 1, 30, 30, 1)
		sk := sketch.New()
		sk.AddN(100, 54)
		sk.AddN(1000, 6)
		blob, _ := sk.MarshalBinary()
		exec(t, st.Roll1m, ts, "INSERT INTO service_red (ts, service, operation, calls, errors, dur_sum, sketch) VALUES (?,?,?,?,?,?,?)",
			ts.Unix(), "shop", "GET /cart", 60, 6, 54*100+6*1000, blob)
		exec(t, st.Roll1m, ts, "INSERT INTO service_edges (ts, parent, child, calls, errors, dur_sum, sketch) VALUES (?,?,?,?,?,?,?)",
			ts.Unix(), "shop", "postgresql:shop", 120, 0, 120*5, blob)
	}

	au := auth.New(st.Meta)
	read, _, err := au.CreateToken(ctx, "grafana", auth.KindRead)
	if err != nil {
		t.Fatal(err)
	}
	ingest, _, err := au.CreateToken(ctx, "agent", auth.KindIngest)
	if err != nil {
		t.Fatal(err)
	}
	u, err := au.CreateUser(ctx, "viewer@example.com", "correct horse battery", auth.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	sess, _, err := au.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	h := New(st, au, Retention{Raw: 7 * 24 * time.Hour, OneMinute: 30 * 24 * time.Hour}, Limits{}, nil)
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &fixture{srv: srv, h: h, read: read, ingest: ingest, session: sess, t0: t0}
}

type promResp struct {
	Status    string          `json:"status"`
	Data      json.RawMessage `json:"data"`
	ErrorType string          `json:"errorType"`
	Error     string          `json:"error"`
	Warnings  []string        `json:"warnings"`
}

type matrixData struct {
	ResultType string `json:"resultType"`
	Result     []struct {
		Metric map[string]string `json:"metric"`
		Values [][2]any          `json:"values"`
		Value  [2]any            `json:"value"`
	} `json:"result"`
}

func (f *fixture) get(t *testing.T, path string, params url.Values) (int, promResp) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+Prefix+"/api/v1/"+path+"?"+params.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+f.read)
	return do(t, req)
}

func (f *fixture) post(t *testing.T, path string, params url.Values) (int, promResp) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+Prefix+"/api/v1/"+path, strings.NewReader(params.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+f.read)
	return do(t, req)
}

func do(t *testing.T, req *http.Request) (int, promResp) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s: content type %q", req.URL.Path, ct)
	}
	var r promResp
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("%s: bad JSON %q: %v", req.URL.Path, body, err)
	}
	return resp.StatusCode, r
}

func (f *fixture) rangeQuery(t *testing.T, q string, from, to time.Time, step string) matrixData {
	t.Helper()
	code, r := f.post(t, "query_range", url.Values{"query": {q}, "start": {unix(from)}, "end": {unix(to)}, "step": {step}})
	if code != 200 || r.Status != "success" {
		t.Fatalf("%s: %d %s %s", q, code, r.ErrorType, r.Error)
	}
	var m matrixData
	if err := json.Unmarshal(r.Data, &m); err != nil {
		t.Fatal(err)
	}
	if m.ResultType != "matrix" {
		t.Fatalf("%s: resultType %s", q, m.ResultType)
	}
	return m
}

func (f *fixture) instant(t *testing.T, q string, at time.Time) matrixData {
	t.Helper()
	code, r := f.get(t, "query", url.Values{"query": {q}, "time": {unix(at)}})
	if code != 200 || r.Status != "success" {
		t.Fatalf("%s: %d %s %s", q, code, r.ErrorType, r.Error)
	}
	var m matrixData
	if err := json.Unmarshal(r.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func unix(t time.Time) string { return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64) }

// value reads a [ts, "value"] pair, checking the Prometheus encoding.
func value(t *testing.T, p [2]any) (float64, float64) {
	t.Helper()
	ts, ok := p[0].(float64)
	if !ok {
		t.Fatalf("timestamp %v is not a number", p[0])
	}
	s, ok := p[1].(string)
	if !ok {
		t.Fatalf("value %v is not a string", p[1])
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatal(err)
	}
	return ts, v
}

func approx(v, want, tol float64) bool { return v >= want-tol && v <= want+tol }

func TestQueryRangeStoredMetrics(t *testing.T) {
	f := newFixture(t)
	from, to := f.t0.Add(-5*time.Minute), f.t0.Add(-time.Minute)

	m := f.rangeQuery(t, `rate(http_requests{http_method="GET"}[1m])`, from, to, "15")
	if len(m.Result) != 1 {
		t.Fatalf("series: %+v", m.Result)
	}
	r := m.Result[0]
	want := map[string]string{"http_method": "GET", "service": "shop", "host": "h1", "container": "c1"}
	for k, v := range want {
		if r.Metric[k] != v {
			t.Errorf("label %s = %q, want %q (%v)", k, r.Metric[k], v, r.Metric)
		}
	}
	if _, ok := r.Metric[nameLabel]; ok {
		t.Error("rate() must drop __name__")
	}
	if len(r.Values) != 17 {
		t.Errorf("points = %d, want 17", len(r.Values))
	}
	prev := 0.0
	for i, p := range r.Values {
		ts, v := value(t, p)
		if i > 0 && ts-prev != 15 {
			t.Errorf("step %v", ts-prev)
		}
		prev = ts
		if !approx(v, 1, 1e-9) {
			t.Errorf("rate = %v, want 1", v)
		}
	}

	// Dotted names work quoted, and a gauge comes back as stored.
	m = f.rangeQuery(t, `{"system.cpu.utilization", cpu_state="user"}`, from, to, "15s")
	if len(m.Result) != 1 || m.Result[0].Metric[nameLabel] != "system_cpu_utilization" {
		t.Fatalf("gauge: %+v", m.Result)
	}
	if _, v := value(t, m.Result[0].Values[0]); v != 0.5 {
		t.Errorf("gauge = %v", v)
	}

	// Delta counters are exposed as cumulative: increase() works.
	m = f.rangeQuery(t, `increase(jobs_done[1m])`, from, to, "1m")
	if _, v := value(t, m.Result[0].Values[0]); !approx(v, 12, 1e-9) {
		t.Errorf("increase(delta counter) = %v, want 12", v)
	}

	// Histogram buckets.
	m = f.rangeQuery(t, `histogram_quantile(0.75, rate(http_server_duration_bucket[1m]))`, from, to, "1m")
	if len(m.Result) != 1 {
		t.Fatalf("histogram_quantile: %+v", m.Result)
	}
	if _, v := value(t, m.Result[0].Values[0]); !approx(v, 0.1+0.4*2.5/3, 1e-9) {
		t.Errorf("p75 = %v", v)
	}
	m = f.rangeQuery(t, `http_server_duration_bucket{le="+Inf"}`, from, to, "1m")
	if len(m.Result) != 1 || m.Result[0].Metric["le"] != "+Inf" {
		t.Fatalf("le matcher: %+v", m.Result)
	}
	m = f.rangeQuery(t, `rate(http_server_duration_count[1m]) / rate(http_server_duration_sum[1m])`, from, to, "1m")
	if _, v := value(t, m.Result[0].Values[0]); !approx(v, 10, 1e-9) {
		t.Errorf("count/sum = %v", v)
	}

	// Log-based metric: rollup-only, read from 1-minute rows.
	m = f.rangeQuery(t, `sum(rate(log_errors[5m]))`, from, to, "1m")
	if len(m.Result) != 1 {
		t.Fatalf("log metric: %+v", m.Result)
	}
	if _, v := value(t, m.Result[0].Values[len(m.Result[0].Values)-1]); !approx(v, 0.5, 0.05) {
		t.Errorf("log metric rate = %v, want 0.5", v)
	}
}

func TestQueryRED(t *testing.T) {
	f := newFixture(t)
	from, to := f.t0.Add(-5*time.Minute), f.t0
	m := f.rangeQuery(t, `sum by (service) (rate(nex_requests_total{service="shop"}[5m]))`, from, to, "60")
	if len(m.Result) != 1 || m.Result[0].Metric["service"] != "shop" {
		t.Fatalf("RED: %+v", m.Result)
	}
	if _, v := value(t, m.Result[0].Values[len(m.Result[0].Values)-1]); !approx(v, 1, 0.05) {
		t.Errorf("request rate = %v, want 1", v)
	}
	m = f.rangeQuery(t, `sum(rate(nex_errors_total[5m])) / sum(rate(nex_requests_total[5m]))`, from, to, "60")
	if _, v := value(t, m.Result[0].Values[0]); !approx(v, 0.1, 1e-6) {
		t.Errorf("error ratio = %v", v)
	}
	m = f.rangeQuery(t, `nex_request_duration_seconds{operation="GET /cart", quantile="0.99"}`, from, to, "60")
	if len(m.Result) != 1 {
		t.Fatalf("quantile series: %+v", m.Result)
	}
	if _, v := value(t, m.Result[0].Values[0]); !approx(v, 1, 0.03) {
		t.Errorf("p99 = %v, want ~1s", v)
	}
	m = f.rangeQuery(t, `histogram_quantile(0.5, sum by (le) (rate(nex_request_duration_seconds_bucket{service="shop"}[5m])))`, from, to, "60")
	if _, v := value(t, m.Result[0].Values[0]); v <= 0.05 || v > 0.1 {
		t.Errorf("bucket p50 = %v, want in (0.05, 0.1]", v)
	}
	m = f.rangeQuery(t, `rate(nex_request_duration_seconds_sum[5m]) / rate(nex_request_duration_seconds_count[5m])`, from, to, "60")
	if _, v := value(t, m.Result[0].Values[0]); !approx(v, 0.19, 1e-6) {
		t.Errorf("mean latency = %v", v)
	}
	m = f.rangeQuery(t, `rate(nex_edge_requests_total{child=~"postgresql:.*"}[5m])`, from, to, "60")
	if len(m.Result) != 1 || m.Result[0].Metric["parent"] != "shop" {
		t.Fatalf("edge: %+v", m.Result)
	}
	if _, v := value(t, m.Result[0].Values[0]); !approx(v, 2, 0.1) {
		t.Errorf("edge rate = %v", v)
	}
}

func TestInstantQueryShapes(t *testing.T) {
	f := newFixture(t)
	at := f.t0.Add(-time.Minute)

	m := f.instant(t, `system_cpu_utilization`, at)
	if m.ResultType != "vector" || len(m.Result) != 1 || m.Result[0].Metric[nameLabel] != "system_cpu_utilization" {
		t.Fatalf("vector: %+v", m)
	}
	if ts, v := value(t, m.Result[0].Value); v != 0.5 || ts != float64(at.Unix()) {
		t.Errorf("value = %v at %v", v, ts)
	}

	_, r := f.get(t, "query", url.Values{"query": {"1 + 2"}, "time": {"1700000000.5"}})
	if string(r.Data) != `{"resultType":"scalar","result":[1700000000.5,"3"]}` {
		t.Errorf("scalar: %s", r.Data)
	}
	_, r = f.get(t, "query", url.Values{"query": {`"hi"`}, "time": {"1700000000"}})
	if string(r.Data) != `{"resultType":"string","result":[1700000000,"hi"]}` {
		t.Errorf("string: %s", r.Data)
	}
	m = f.instant(t, `system_cpu_utilization[30s]`, at)
	if m.ResultType != "matrix" || len(m.Result) != 1 || len(m.Result[0].Values) != 3 {
		t.Fatalf("matrix: %+v", m)
	}
	m = f.instant(t, `nonexistent_metric`, at)
	if m.ResultType != "vector" || len(m.Result) != 0 {
		t.Fatalf("empty: %+v", m)
	}
	_, r = f.get(t, "query", url.Values{"query": {"vector(1) / 0"}, "time": {"1700000000"}})
	if !strings.Contains(string(r.Data), `"+Inf"`) {
		t.Errorf("inf: %s", r.Data)
	}
	// Scalar result in a range query is a matrix with one unlabelled series.
	mm := f.rangeQuery(t, `time()`, at.Add(-time.Minute), at, "30s")
	if len(mm.Result) != 1 || len(mm.Result[0].Metric) != 0 || len(mm.Result[0].Values) != 3 {
		t.Fatalf("scalar range: %+v", mm)
	}
}

func TestQueryErrors(t *testing.T) {
	f := newFixture(t)
	now := unix(f.t0)
	cases := []struct {
		path   string
		params url.Values
		code   int
		typ    string
		msg    string
	}{
		{"query", url.Values{"query": {"sum("}}, 400, "bad_data", "unexpected end"},
		{"query", url.Values{"query": {"label_replace(x, 'a', 'b', 'c', 'd')"}}, 400, "bad_data", "nex supports"},
		{"query", url.Values{}, 400, "bad_data", "empty query"},
		{"query", url.Values{"query": {strings.Repeat("x+", maxQueryLength)}}, 400, "bad_data", "too long"},
		{"query", url.Values{"query": {"x"}, "time": {"yesterday"}}, 400, "bad_data", "cannot parse"},
		{"query_range", url.Values{"query": {"x"}, "start": {now}, "end": {now}}, 400, "bad_data", "\"step\": missing"},
		{"query_range", url.Values{"query": {"x"}, "start": {now}, "end": {now}, "step": {"0"}}, 400, "bad_data", "zero or negative"},
		{"query_range", url.Values{"query": {"x"}, "start": {"0"}, "end": {now}, "step": {"1"}}, 400, "bad_data", "maximum resolution"},
		{"query_range", url.Values{"query": {"x"}, "start": {now}, "end": {"0"}, "step": {"1"}}, 400, "bad_data", "before start"},
		{"query_range", url.Values{"query": {"x[5m]"}, "start": {now}, "end": {now}, "step": {"1"}}, 400, "bad_data", "range query"},
		{"series", url.Values{}, 400, "bad_data", "no match[]"},
		{"series", url.Values{"match[]": {"rate(x[5m])"}}, 400, "bad_data", "series selector"},
	}
	for _, c := range cases {
		code, r := f.get(t, c.path, c.params)
		if code != c.code || r.Status != "error" || r.ErrorType != c.typ || !strings.Contains(r.Error, c.msg) {
			t.Errorf("%s %v: got %d %s %q", c.path, c.params, code, r.ErrorType, r.Error)
		}
	}
	// Execution limits.
	f.h.Limits.MaxSeries = 1
	code, r := f.get(t, "query", url.Values{"query": {`{__name__=~"http_server_duration_bucket"}`}})
	if code != 422 || r.ErrorType != "execution" {
		t.Errorf("series limit: %d %s %s", code, r.ErrorType, r.Error)
	}
	f.h.Limits.MaxSeries = 500
	f.h.Limits.MaxSamples = 10
	code, r = f.get(t, "query_range", url.Values{"query": {"system_cpu_utilization"}, "start": {unix(f.t0.Add(-5 * time.Minute))}, "end": {now}, "step": {"10"}})
	if code != 422 || r.ErrorType != "execution" {
		t.Errorf("sample limit: %d %s %s", code, r.ErrorType, r.Error)
	}
	f.h.Limits.MaxSamples = 5_000_000
	// All evaluation slots busy: the query waits, then times out.
	f.h.Limits.Timeout = 50 * time.Millisecond
	for range cap(f.h.sem) {
		f.h.sem <- struct{}{}
	}
	code, r = f.get(t, "query", url.Values{"query": {"system_cpu_utilization"}})
	if code != 503 || r.ErrorType != "timeout" {
		t.Errorf("timeout: %d %s %s", code, r.ErrorType, r.Error)
	}
	for range cap(f.h.sem) {
		<-f.h.sem
	}
}

func TestMetadataEndpoints(t *testing.T) {
	f := newFixture(t)
	params := url.Values{"start": {unix(f.t0.Add(-time.Hour))}, "end": {unix(f.t0)}}
	var names []string

	_, r := f.get(t, "label/__name__/values", params)
	_ = json.Unmarshal(r.Data, &names)
	for _, want := range []string{"http_requests", "http_server_duration_bucket", "http_server_duration_count", "log_errors", "nex_requests_total", "nex_edge_request_duration_seconds_bucket", "system_cpu_utilization"} {
		if !contains(names, want) {
			t.Errorf("__name__ values missing %s: %v", want, names)
		}
	}

	_, r = f.get(t, "labels", params)
	_ = json.Unmarshal(r.Data, &names)
	for _, want := range []string{nameLabel, "service", "host", "container", "http_method", "cpu_state", "le", "operation", "quantile", "parent", "child"} {
		if !contains(names, want) {
			t.Errorf("labels missing %s: %v", want, names)
		}
	}

	p := url.Values{"match[]": {"nex_requests_total"}}
	for k, v := range params {
		p[k] = v
	}
	_, r = f.get(t, "label/operation/values", p)
	_ = json.Unmarshal(r.Data, &names)
	if len(names) != 1 || names[0] != "GET /cart" {
		t.Errorf("operation values: %v", names)
	}

	p.Set("match[]", `http_server_duration_bucket{service="shop"}`)
	_, r = f.post(t, "series", p)
	var series []map[string]string
	_ = json.Unmarshal(r.Data, &series)
	if len(series) != 4 || series[0][nameLabel] != "http_server_duration_bucket" {
		t.Errorf("series: %v", series)
	}
	_, r = f.get(t, "series", url.Values{"match[]": {"nex_request_duration_seconds"}, "limit": {"2"}})
	_ = json.Unmarshal(r.Data, &series)
	if len(series) != 2 || len(r.Warnings) == 0 {
		t.Errorf("limited series: %v %v", series, r.Warnings)
	}

	_, r = f.get(t, "metadata", url.Values{})
	var meta map[string][]metaEntry
	_ = json.Unmarshal(r.Data, &meta)
	if meta["http_requests"][0].Type != "counter" || meta["http_server_duration"][0].Type != "histogram" ||
		meta["system_cpu_utilization"][0].Type != "gauge" || meta["nex_requests_total"][0].Type != "counter" {
		t.Errorf("metadata: %v", meta)
	}

	_, r = f.get(t, "status/buildinfo", nil)
	var bi map[string]string
	_ = json.Unmarshal(r.Data, &bi)
	if bi["version"] != emulatedVersion {
		t.Errorf("buildinfo: %v", bi)
	}
	_, r = f.get(t, "format_query", url.Values{"query": {"sum by(job)(rate(x[5m]))"}})
	if string(r.Data) != `"sum by (job) (rate(x[5m]))"` {
		t.Errorf("format_query: %s", r.Data)
	}
	_, r = f.get(t, "query_exemplars", url.Values{"query": {"x"}})
	if string(r.Data) != "[]" {
		t.Errorf("exemplars: %s", r.Data)
	}
	_, r = f.get(t, "rules", nil)
	if string(r.Data) != `{"groups":[]}` {
		t.Errorf("rules: %s", r.Data)
	}
	code, r := f.get(t, "targets", nil)
	if code != 404 || r.ErrorType != "not_found" {
		t.Errorf("unknown endpoint: %d %v", code, r)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestAuth(t *testing.T) {
	f := newFixture(t)
	u := f.srv.URL + Prefix + "/api/v1/query"
	form := "query=1"
	type tc struct {
		name   string
		method string
		hdr    map[string]string
		cookie bool
		code   int
	}
	for _, c := range []tc{
		{"no credentials", "GET", nil, false, 401},
		{"ingest token", "GET", map[string]string{"Authorization": "Bearer " + f.ingest}, false, 401},
		{"bogus token", "GET", map[string]string{"Authorization": "Bearer nexr_nope"}, false, 401},
		{"read token GET", "GET", map[string]string{"Authorization": "Bearer " + f.read}, false, 200},
		{"read token POST", "POST", map[string]string{"Authorization": "Bearer " + f.read}, false, 200},
		{"session GET", "GET", nil, true, 200},
		{"session POST without origin", "POST", nil, true, 403},
		{"session POST cross-site", "POST", map[string]string{"Sec-Fetch-Site": "cross-site"}, true, 403},
		{"session POST same-site sibling", "POST", map[string]string{"Sec-Fetch-Site": "same-site"}, true, 403},
		{"session POST foreign origin", "POST", map[string]string{"Origin": "https://evil.example"}, true, 403},
		{"session POST same-origin", "POST", map[string]string{"Sec-Fetch-Site": "same-origin"}, true, 200},
		{"session POST matching Origin", "POST", map[string]string{"Origin": f.srv.URL}, true, 200},
	} {
		var req *http.Request
		if c.method == "GET" {
			req, _ = http.NewRequest(http.MethodGet, u+"?"+form, nil)
		} else {
			req, _ = http.NewRequest(http.MethodPost, u, strings.NewReader(form))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		for k, v := range c.hdr {
			req.Header.Set(k, v)
		}
		if c.cookie {
			req.AddCookie(&http.Cookie{Name: SessionCookie, Value: f.session})
		}
		code, r := do(t, req)
		if code != c.code {
			t.Errorf("%s: %d (%s), want %d", c.name, code, r.Error, c.code)
		}
		if code != 200 && r.Status != "error" {
			t.Errorf("%s: error body %+v", c.name, r)
		}
	}
	// Oversized bodies are rejected.
	req, _ := http.NewRequest(http.MethodPost, u, strings.NewReader("query="+strings.Repeat("a", maxBodyBytes+10)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+f.read)
	if code, _ := do(t, req); code != 400 {
		t.Errorf("oversized body: %d", code)
	}
}

func TestResolutionChoice(t *testing.T) {
	now := time.Now()
	q := &storeQuerier{ret: Retention{Raw: 7 * 24 * time.Hour, OneMinute: 30 * 24 * time.Hour}, now: func() time.Time { return now }}
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	at := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	cases := []struct {
		name       string
		p          selectParams
		rollupOnly bool
		want       resolution
	}{
		{"fine step, recent", selectParams{from: at(time.Hour), to: at(0), step: ms(15 * time.Second)}, false, resRaw},
		{"rollup-only metric", selectParams{from: at(time.Hour), to: at(0), step: ms(15 * time.Second)}, true, res1m},
		{"short range, coarse step", selectParams{from: at(6 * time.Hour), to: at(0), step: ms(5 * time.Minute), rng: ms(time.Minute)}, false, resRaw},
		{"older than raw retention", selectParams{from: at(10 * 24 * time.Hour), to: at(0), step: ms(15 * time.Second)}, false, res1m},
		{"coarse step", selectParams{from: at(24 * time.Hour), to: at(0), step: ms(5 * time.Minute)}, false, res1m},
		{"hour step", selectParams{from: at(20 * 24 * time.Hour), to: at(0), step: ms(2 * time.Hour)}, false, res1h},
		{"older than 1m retention", selectParams{from: at(60 * 24 * time.Hour), to: at(0), step: ms(time.Minute)}, false, res1h},
	}
	for _, c := range cases {
		if got := q.pickResolution(c.p, c.rollupOnly); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
