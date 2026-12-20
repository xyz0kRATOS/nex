package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

// TestBrowserMonitoring covers browser tokens end to end: what they may and
// may not do, and how beacons show up in the API (traces linked to backend
// spans, JS errors in logs, vitals in the browser overview).
func TestBrowserMonitoring(t *testing.T) {
	ts := startServer(t)
	ctx := context.Background()

	// nexctl works on the data directory of a running server; do the same.
	st, err := sqlite.Open(ctx, ts.cfg.Server.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	browserTok, _, err := auth.New(st.Meta).CreateBrowserToken(ctx, "shop", "shop-web", []string{"https://shop.test"})
	st.Close()
	if err != nil {
		t.Fatal(err)
	}

	send := func(method, path, tok, origin, ctype string, body []byte) (int, http.Header) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.base+path, bytes.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header
	}

	// Browser tokens can't send OTLP, post events or read.
	emptyTraces := mustMarshal(t, &coltracepb.ExportTraceServiceRequest{})
	for _, p := range []string{"/v1/traces", "/v1/logs", "/v1/metrics"} {
		if code, _ := send(http.MethodPost, p, browserTok, "", "application/x-protobuf", emptyTraces); code != http.StatusUnauthorized {
			t.Errorf("browser token on OTLP %s: %d", p, code)
		}
	}
	if code, _ := send(http.MethodPost, "/api/v1/events", browserTok, "", "application/json", []byte(`{"kind":"deploy","service":"x"}`)); code != http.StatusUnauthorized {
		t.Errorf("browser token posting events: %d", code)
	}
	for _, p := range []string{"/api/v1/services", "/api/v1/logs", "/api/v1/browser", "/prometheus/api/v1/query?query=up"} {
		if code, _ := send(http.MethodGet, p, browserTok, "", "", nil); code != http.StatusUnauthorized {
			t.Errorf("browser token reading %s: %d", p, code)
		}
	}

	now := time.Now()
	traceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	pageSpan, fetchSpan := "00f067aa0ba902b7", "a3ce929d0e0e4736"
	beacon := func(key string) []byte {
		b, _ := json.Marshal(map[string]any{
			"key": key, "sent_at": now.UnixMilli(), "session": "0123456789abcdef",
			"events": []map[string]any{
				{"t": "page", "ts": now.Add(-3 * time.Second).UnixMilli(), "trace": traceID, "span": pageSpan, "route": "/checkout/42", "dur": 1800, "ttfb": 210},
				{"t": "fetch", "ts": now.Add(-2 * time.Second).UnixMilli(), "trace": traceID, "span": fetchSpan, "parent": pageSpan, "method": "POST", "url": "/api/orders", "status": 201, "dur": 120},
				{"t": "error", "ts": now.Add(-time.Second).UnixMilli(), "trace": traceID, "span": pageSpan, "route": "/checkout/42", "kind": "TypeError", "msg": "cart is null", "stack": "at pay (app.js:9:1)"},
				{"t": "vitals", "ts": now.UnixMilli(), "route": "/checkout/42", "lcp": 2100, "inp": 150, "cls": 0.05, "fcp": 700},
			},
		})
		return b
	}

	// The ingest token is a secret and must never be used from a page.
	if code, _ := send(http.MethodPost, "/v1/rum", "", "https://shop.test", "text/plain", beacon(ts.ingestToken)); code != http.StatusUnauthorized {
		t.Errorf("ingest token on /v1/rum: %d", code)
	}
	// /v1/rum is routed to the RUM handler, not the OTLP subtree: an ingest
	// token in the Authorization header doesn't help either.
	if code, _ := send(http.MethodPost, "/v1/rum", ts.ingestToken, "https://shop.test", "text/plain", beacon(ts.ingestToken)); code != http.StatusUnauthorized {
		t.Errorf("ingest bearer token on /v1/rum: %d", code)
	}
	if code, _ := send(http.MethodPost, "/v1/rum", "", "https://evil.test", "text/plain", beacon(browserTok)); code != http.StatusForbidden {
		t.Errorf("foreign origin: %d", code)
	}
	code, hdr := send(http.MethodOptions, "/v1/rum", "", "https://shop.test", "", nil)
	if code != http.StatusNoContent || hdr.Get("Access-Control-Allow-Origin") != "https://shop.test" {
		t.Errorf("preflight: %d %v", code, hdr)
	}
	code, hdr = send(http.MethodPost, "/v1/rum", "", "https://shop.test", "text/plain;charset=UTF-8", beacon(browserTok))
	if code != http.StatusAccepted || hdr.Get("Access-Control-Allow-Origin") != "https://shop.test" {
		t.Fatalf("beacon: %d %v", code, hdr)
	}

	// The backend handles the fetch: its server span is the fetch span's child.
	tid, _ := hex.DecodeString(traceID)
	fid, _ := hex.DecodeString(fetchSpan)
	backend := mustMarshal(t, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: rsrc("orders"),
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
			TraceId: tid, SpanId: []byte{1, 2, 3, 4, 5, 6, 7, 8}, ParentSpanId: fid, Name: "POST /api/orders",
			Kind:              tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(now.Add(-1900 * time.Millisecond).UnixNano()),
			EndTimeUnixNano:   uint64(now.Add(-1800 * time.Millisecond).UnixNano()),
		}}}},
	}}})
	if code, _ := send(http.MethodPost, "/v1/traces", ts.ingestToken, "", "application/x-protobuf", backend); code != http.StatusOK {
		t.Fatalf("backend spans: %d", code)
	}

	var trace struct {
		Spans []struct{ Service, Name, Kind string } `json:"spans"`
	}
	waitFor(t, "page trace with backend span", func() bool {
		ts.get(t, "/api/v1/traces/"+traceID, &trace)
		return len(trace.Spans) == 3
	})
	if trace.Spans[0].Service != "shop-web" || trace.Spans[0].Name != "/checkout/:id" {
		t.Errorf("page span %+v", trace.Spans[0])
	}

	var logs struct {
		Logs []struct {
			Body    string            `json:"body"`
			TraceID string            `json:"trace_id"`
			Attrs   map[string]string `json:"attributes"`
		} `json:"logs"`
	}
	waitFor(t, "JS error log", func() bool {
		ts.get(t, "/api/v1/logs?q=service:shop-web", &logs)
		return len(logs.Logs) == 1
	})
	if l := logs.Logs[0]; l.Body != "TypeError: cart is null" || l.TraceID != traceID || l.Attrs["browser.name"] != "Firefox" {
		t.Errorf("error log %+v", l)
	}

	var ov struct {
		Overview struct {
			Services []string `json:"services"`
			Service  string   `json:"service"`
			Totals   struct {
				Loads uint64 `json:"loads"`
			} `json:"totals"`
			Pages  []struct{ Route string } `json:"pages"`
			Vitals []struct {
				Route  string                           `json:"route"`
				Vitals map[string]struct{ P75 float64 } `json:"vitals"`
			} `json:"vitals"`
			Browsers []struct {
				Name  string
				Count int
			} `json:"browsers"`
			Slowest []struct {
				TraceID string `json:"trace_id"`
				Linked  bool   `json:"linked"`
			} `json:"slowest"`
		} `json:"overview"`
		JSErrors int64 `json:"js_errors"`
		Setup    struct {
			Enabled  bool   `json:"enabled"`
			Endpoint string `json:"endpoint"`
		} `json:"setup"`
	}
	waitFor(t, "browser overview", func() bool {
		ts.get(t, "/api/v1/browser?from=now-1h", &ov)
		return ov.Overview.Totals.Loads == 1 && ov.JSErrors == 1 && len(ov.Overview.Vitals) > 0
	})
	o := ov.Overview
	if fmt.Sprint(o.Services) != "[shop-web]" || o.Service != "shop-web" || len(o.Pages) != 1 || o.Pages[0].Route != "/checkout/:id" {
		t.Errorf("overview %+v", o)
	}
	if lcp := o.Vitals[0].Vitals["lcp"].P75; o.Vitals[0].Route != "" || lcp < 2000 || lcp > 2200 {
		t.Errorf("vitals %+v", o.Vitals)
	}
	if len(o.Browsers) != 1 || o.Browsers[0].Name != "Firefox" {
		t.Errorf("browsers %+v", o.Browsers)
	}
	if len(o.Slowest) != 1 || o.Slowest[0].TraceID != traceID || !o.Slowest[0].Linked {
		t.Errorf("slowest %+v", o.Slowest)
	}
	if !ov.Setup.Enabled || ov.Setup.Endpoint != "/v1/rum" {
		t.Errorf("setup %+v", ov.Setup)
	}

	// The browser service calls the backend: an edge appears.
	var edges struct {
		Edges []struct{ Parent, Child string } `json:"edges"`
	}
	waitFor(t, "browser -> backend edge", func() bool {
		ts.get(t, "/api/v1/edges?from=now-1h", &edges)
		for _, e := range edges.Edges {
			if e.Parent == "shop-web" && e.Child == "orders" {
				return true
			}
		}
		return false
	})

	// The script is served for any site (when the dashboard was built into this binary).
	resp, err := http.Get(ts.base + "/rum/nex-rum.js")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		if resp.Header.Get("Cross-Origin-Resource-Policy") != "cross-origin" || resp.Header.Get("Access-Control-Allow-Origin") != "*" ||
			!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") {
			t.Errorf("script headers %v", resp.Header)
		}
	case http.StatusNotFound: // not built
	default:
		t.Errorf("script: %d", resp.StatusCode)
	}

	var status map[string]json.RawMessage
	ts.get(t, "/api/v1/status", &status)
	if !strings.Contains(string(status["rum"]), `"beacons":1`) {
		t.Errorf("status rum %s", status["rum"])
	}
}
