package query

import (
	"context"
	"encoding/hex"
	"sort"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// Browser monitoring (docs/browser.md): page views are root INTERNAL spans
// of a browser service named after their route, fetches are CLIENT spans
// under them, JavaScript errors are ERROR logs and Core Web Vitals are
// gauge points named browser.web_vital.* with a route label.

// browserSDK is the telemetry.sdk.name of browser resources.
const browserSDK = "nex-rum"

// vitalNames maps metric names to the short names used in results.
var vitalNames = map[string]string{
	"browser.web_vital.lcp":  "lcp",
	"browser.web_vital.inp":  "inp",
	"browser.web_vital.cls":  "cls",
	"browser.web_vital.fcp":  "fcp",
	"browser.web_vital.ttfb": "ttfb",
}

// VitalStat is the 75th percentile of one vital and its sample count.
type VitalStat struct {
	P75   float64 `json:"p75"`
	Count uint64  `json:"count"`
}

// RouteVitals are a route's vitals ("" route: all pages).
type RouteVitals struct {
	Route  string               `json:"route"`
	Vitals map[string]VitalStat `json:"vitals"`
}

// PageStat summarizes the page loads of one route.
type PageStat struct {
	Route     string  `json:"route"`
	Loads     uint64  `json:"loads"`
	Errors    uint64  `json:"errors"`
	ErrorRate float64 `json:"error_rate"`
	P50       float64 `json:"p50_ms"`
	P75       float64 `json:"p75_ms"`
	P95       float64 `json:"p95_ms"`
}

// Breakdown is a count per value (browser, OS, device type).
type Breakdown struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// PageView is one page load, linked to its trace.
type PageView struct {
	TraceID    string    `json:"trace_id"`
	Route      string    `json:"route"`
	Start      time.Time `json:"start"`
	DurationMs float64   `json:"duration_ms"`
	Browser    string    `json:"browser"`
	// Linked is true when backend spans joined the page's trace (the script
	// sent traceparent on its fetch calls).
	Linked bool `json:"linked"`
}

// BrowserResult is the browser monitoring overview of one service.
type BrowserResult struct {
	Services []string      `json:"services"` // all browser services
	Service  string        `json:"service"`
	Loads    []REDPoint    `json:"loads"` // page loads over time
	Totals   PageStat      `json:"totals"`
	Pages    []PageStat    `json:"pages"`  // slowest routes first (by p75)
	Vitals   []RouteVitals `json:"vitals"` // overall first, then busiest routes
	Browsers []Breakdown   `json:"browsers"`
	OS       []Breakdown   `json:"os"`
	Devices  []Breakdown   `json:"devices"`
	Slowest  []PageView    `json:"slowest"`
}

// BrowserServices lists services that received browser monitoring data.
func (e *Engine) BrowserServices(ctx context.Context) ([]string, error) {
	return e.s.ServicesWithResourceAttr(ctx, "telemetry.sdk.name", browserSDK)
}

// Browser returns the browser overview for service (the first browser
// service when empty) over [from, to).
func (e *Engine) Browser(ctx context.Context, service string, from, to time.Time) (BrowserResult, error) {
	res := BrowserResult{Pages: []PageStat{}, Vitals: []RouteVitals{}, Browsers: []Breakdown{}, OS: []Breakdown{}, Devices: []Breakdown{}, Slowest: []PageView{}}
	var err error
	if res.Services, err = e.BrowserServices(ctx); err != nil {
		return res, err
	}
	if service == "" && len(res.Services) > 0 {
		service = res.Services[0]
	}
	res.Service = service
	if service == "" {
		res.Loads = []REDPoint{}
		return res, nil
	}
	if res.Loads, err = e.RED(ctx, service, "", from, to, 0); err != nil {
		return res, err
	}
	if err := e.browserPages(ctx, service, from, to, &res); err != nil {
		return res, err
	}
	if res.Vitals, err = e.browserVitals(ctx, service, from, to); err != nil {
		return res, err
	}
	if err := e.browserSpans(ctx, service, from, to, &res); err != nil {
		return res, err
	}
	return res, nil
}

// browserPages fills Totals and Pages from the RED rollups (page views are
// the browser service's entry spans, named by route).
func (e *Engine) browserPages(ctx context.Context, service string, from, to time.Time, res *BrowserResult) error {
	type acc struct {
		calls, errs uint64
		sk          *sketch.Sketch
	}
	byRoute := map[string]*acc{}
	all := &acc{sk: sketch.New()}
	err := e.redRows(ctx, store.REDServices, redFilter{a: &service}, from, to, normalizeStep(from, to, 0),
		func(_ int64, _, op string, calls, errs uint64, sk *sketch.Sketch) {
			a := byRoute[op]
			if a == nil {
				a = &acc{sk: sketch.New()}
				byRoute[op] = a
			}
			a.calls += calls
			a.errs += errs
			a.sk.Merge(sk)
			all.calls += calls
			all.errs += errs
			all.sk.Merge(sk)
		})
	if err != nil {
		return err
	}
	stat := func(route string, a *acc) PageStat {
		p := PageStat{
			Route: route, Loads: a.calls, Errors: a.errs,
			P50: a.sk.Quantile(0.5), P75: a.sk.Quantile(0.75), P95: a.sk.Quantile(0.95),
		}
		if a.calls > 0 {
			p.ErrorRate = float64(a.errs) / float64(a.calls)
		}
		return p
	}
	res.Totals = stat("", all)
	for r, a := range byRoute {
		res.Pages = append(res.Pages, stat(r, a))
	}
	sort.Slice(res.Pages, func(i, j int) bool {
		if res.Pages[i].P75 != res.Pages[j].P75 {
			return res.Pages[i].P75 > res.Pages[j].P75
		}
		return res.Pages[i].Route < res.Pages[j].Route
	})
	res.Pages = res.Pages[:min(len(res.Pages), 50)]
	return nil
}

// browserVitals computes p75 per vital and route from raw metric points.
func (e *Engine) browserVitals(ctx context.Context, service string, from, to time.Time) ([]RouteVitals, error) {
	type seriesRef struct{ vital, route string }
	names := make([]string, 0, len(vitalNames))
	for n := range vitalNames {
		names = append(names, n)
	}
	sort.Strings(names)
	found, err := e.s.FindSeries(ctx, store.SeriesFilter{Names: names, Service: service})
	if err != nil {
		return nil, err
	}
	refs := map[int64]seriesRef{}
	for _, si := range found {
		refs[si.ID] = seriesRef{vitalNames[si.Name], si.Labels["route"]}
	}
	out := []RouteVitals{}
	if len(refs) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	type key struct{ route, vital string }
	sk := map[key]*sketch.Sketch{}
	add := func(k key, v float64) {
		s := sk[k]
		if s == nil {
			s = sketch.New()
			sk[k] = s
		}
		s.Add(v)
	}
	err = e.s.ScanPoints(ctx, store.PointQuery{SeriesIDs: ids, From: from.UnixMilli(), To: to.UnixMilli()}, func(p store.PointRow) error {
		ref := refs[p.SeriesID]
		add(key{ref.route, ref.vital}, p.Value)
		add(key{"", ref.vital}, p.Value)
		return nil
	})
	if err != nil {
		return nil, err
	}
	byRoute := map[string]*RouteVitals{}
	samples := map[string]uint64{}
	for k, s := range sk {
		rv := byRoute[k.route]
		if rv == nil {
			rv = &RouteVitals{Route: k.route, Vitals: map[string]VitalStat{}}
			byRoute[k.route] = rv
		}
		rv.Vitals[k.vital] = VitalStat{P75: s.Quantile(0.75), Count: s.Count()}
		samples[k.route] += s.Count()
	}
	for _, rv := range byRoute {
		out = append(out, *rv)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Route == "") != (out[j].Route == "") {
			return out[i].Route == ""
		}
		if samples[out[i].Route] != samples[out[j].Route] {
			return samples[out[i].Route] > samples[out[j].Route]
		}
		return out[i].Route < out[j].Route
	})
	return out[:min(len(out), 51)], nil
}

// browserSpans fills the browser/OS/device breakdowns and the slowest page
// views from the raw page view spans.
func (e *Engine) browserSpans(ctx context.Context, service string, from, to time.Time, res *BrowserResult) error {
	counts := [3]map[string]int64{{}, {}, {}}
	const limit = 20
	q := store.SpanQuery{Service: service, Kind: 1, From: from, To: to, Keys: []string{"browser.name", "os.name", "device.type"}, AttrKey: "browser.name", Limit: limit}
	err := e.s.SpanAttrCounts(ctx, q, func(v []string, n int64) {
		counts[0][v[0]] += n
		counts[1][v[1]] += n
		counts[2][v[2]] += n
	})
	if err != nil {
		return err
	}
	rows, err := e.s.SlowestSpans(ctx, q)
	if err != nil {
		return err
	}
	var slow []PageView
	for _, r := range rows {
		slow = append(slow, PageView{
			TraceID: hex.EncodeToString(r.TraceID), Route: r.Name, Start: time.Unix(0, r.Start).UTC(), DurationMs: float64(r.Dur) / 1e6,
			Browser: r.Attr, Linked: r.Linked,
		})
	}
	sort.Slice(slow, func(i, j int) bool { return slow[i].DurationMs > slow[j].DurationMs })
	res.Slowest = slow[:min(len(slow), limit)]
	res.Browsers, res.OS, res.Devices = breakdown(counts[0]), breakdown(counts[1]), breakdown(counts[2])
	return nil
}

func breakdown(m map[string]int64) []Breakdown {
	merged := map[string]int64{}
	for k, n := range m {
		if k = strings.TrimSpace(k); k == "" {
			k = "Other"
		}
		merged[k] += n
	}
	out := make([]Breakdown, 0, len(merged))
	for k, n := range merged {
		out = append(out, Breakdown{Name: k, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out
}
