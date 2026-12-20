package prom

import (
	"errors"
	"strconv"
	"strings"

	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// FormatStubStatus is the scrape format for nginx's stub_status page:
//
//	Active connections: 291
//	server accepts handled requests
//	 16630948 16630948 31070465
//	Reading: 6 Writing: 179 Waiting: 106
const FormatStubStatus = "nginx_stub_status"

// parseStubStatus converts a stub_status page into the metric names used by
// the OpenTelemetry nginx receiver. startFor returns the counters' start
// time given the request count (which only resets when nginx restarts).
func parseStubStatus(body string, ts uint64, startFor func(requests float64) uint64) ([]*metricspb.Metric, int, error) {
	lines := strings.Split(strings.ReplaceAll(body, "\r", ""), "\n")
	var active, accepts, handled, requests, reading, writing, waiting int64
	found := 0
	for i, l := range lines {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "Active connections:"):
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(l, "Active connections:")), 10, 64)
			if err != nil {
				return nil, 0, errors.New("stub_status: bad active connections")
			}
			active = v
			found++
		case strings.HasPrefix(l, "server accepts handled requests") && i+1 < len(lines):
			f := strings.Fields(lines[i+1])
			if len(f) < 3 {
				return nil, 0, errors.New("stub_status: bad counters line")
			}
			var err error
			vals := make([]int64, 3)
			for j := range vals {
				if vals[j], err = strconv.ParseInt(f[j], 10, 64); err != nil {
					return nil, 0, errors.New("stub_status: bad counters line")
				}
			}
			accepts, handled, requests = vals[0], vals[1], vals[2]
			found++
		case strings.HasPrefix(l, "Reading:"):
			f := strings.Fields(l)
			if len(f) < 6 {
				return nil, 0, errors.New("stub_status: bad state line")
			}
			var err1, err2, err3 error
			reading, err1 = strconv.ParseInt(f[1], 10, 64)
			writing, err2 = strconv.ParseInt(f[3], 10, 64)
			waiting, err3 = strconv.ParseInt(f[5], 10, 64)
			if err := errors.Join(err1, err2, err3); err != nil {
				return nil, 0, errors.New("stub_status: bad state line")
			}
			found++
		}
	}
	if found < 3 {
		return nil, 0, errors.New("not an nginx stub_status page")
	}
	start := startFor(float64(requests))
	state := func(s string, v int64) otlpx.Point { return otlpx.I(v, otlpx.Str("state", s)) }
	ms := []*metricspb.Metric{
		otlpx.Counter("nginx.connections_accepted", "{connection}", ts, start, otlpx.I(accepts)),
		otlpx.Counter("nginx.connections_handled", "{connection}", ts, start, otlpx.I(handled)),
		otlpx.Counter("nginx.requests", "{request}", ts, start, otlpx.I(requests)),
		otlpx.UpDown("nginx.connections_current", "{connection}", ts,
			state("active", active), state("reading", reading), state("writing", writing), state("waiting", waiting)),
	}
	return ms, 7, nil
}
