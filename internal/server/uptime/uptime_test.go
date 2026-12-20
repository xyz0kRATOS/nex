package uptime

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/alerts"
	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

var t0 = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)

func TestApplyTransitions(t *testing.T) {
	c := &Check{CheckSpec: CheckSpec{FailureThreshold: 3}, Status: StatusPending}
	ok := Result{Time: t0, OK: true}
	fail := Result{Time: t0, Error: "connection refused"}
	if ch := apply(c, ok); len(ch) != 0 || c.Status != StatusUp {
		t.Fatalf("first ok: %v %+v", ch, c)
	}
	apply(c, fail)
	apply(c, fail)
	if c.Status != StatusUp || c.Failures != 2 || c.LastError != "connection refused" {
		t.Fatalf("below threshold: %+v", c)
	}
	if ch := apply(c, fail); len(ch) != 1 || ch[0] != changeDown || c.Status != StatusDown {
		t.Fatalf("down: %v %+v", ch, c)
	}
	if ch := apply(c, fail); len(ch) != 0 {
		t.Fatalf("repeated down: %v", ch)
	}
	if ch := apply(c, ok); len(ch) != 1 || ch[0] != changeUp || c.Failures != 0 || c.LastError != "" {
		t.Fatalf("recovery: %v %+v", ch, c)
	}

	// Certificate expiry warnings.
	c.CertExpiryDays = 14
	soon := Result{Time: t0, OK: true, CertExpiry: t0.Add(10 * 24 * time.Hour)}
	if ch := apply(c, soon); len(ch) != 1 || ch[0] != changeCert || !c.CertAlert {
		t.Fatalf("cert: %v %+v", ch, c)
	}
	if ch := apply(c, soon); len(ch) != 0 {
		t.Fatalf("repeated cert: %v", ch)
	}
	renewed := Result{Time: t0, OK: true, CertExpiry: t0.Add(90 * 24 * time.Hour)}
	if ch := apply(c, renewed); len(ch) != 1 || ch[0] != changeCertOK || c.CertAlert {
		t.Fatalf("renewed: %v %+v", ch, c)
	}
}

func TestNormalize(t *testing.T) {
	c := CheckSpec{Name: "api", Type: TypeHTTP, Target: "https://example.com/health", Method: "get"}
	if err := c.normalize(); err != nil {
		t.Fatal(err)
	}
	if c.Method != http.MethodGet || c.Interval.Std() != time.Minute || c.Timeout.Std() != 10*time.Second || c.FailureThreshold != 3 || c.Severity != "critical" {
		t.Errorf("defaults: %+v", c)
	}
	tcp := CheckSpec{Name: "db", Type: TypeTCP, Target: "db:5432", BodyContains: "x", CertExpiryDays: 3}
	if err := tcp.normalize(); err != nil || tcp.BodyContains != "" || tcp.CertExpiryDays != 0 {
		t.Errorf("tcp: %+v %v", tcp, err)
	}
	bad := []CheckSpec{
		{Name: "x", Type: TypeHTTP, Target: "ftp://example.com"},
		{Name: "x", Type: TypeHTTP, Target: "https://example.com", Method: "DELETE"},
		{Name: "x", Type: TypeHTTP, Target: "https://example.com", ExpectStatus: 42},
		{Name: "x", Type: TypeTCP, Target: "no-port"},
		{Name: "x", Type: "icmp", Target: "h"},
		{Name: "x", Type: TypeTCP, Target: "h:1", Interval: config.Duration(10 * time.Second)},
		{Name: "x", Type: TypeTCP, Target: "h:1", Interval: config.Duration(30 * time.Second), Timeout: config.Duration(30 * time.Second)},
		{Name: " x", Type: TypeTCP, Target: "h:1"},
	}
	for i, b := range bad {
		var ve *alerts.ValidationError
		if err := b.normalize(); !errors.As(err, &ve) {
			t.Errorf("%d: expected a validation error, got %v", i, err)
		}
	}
}

func spec(target string) *CheckSpec {
	return &CheckSpec{Name: "t", Type: TypeHTTP, Target: target, Method: "GET", Timeout: config.Duration(30 * time.Second)} // generous: -race on a loaded CI runner
}

func TestProbeHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"status":"healthy"}`))
		case "/fail":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/slow":
			time.Sleep(1500 * time.Millisecond)
		}
	}))
	defer srv.Close()
	p := newProber()
	ctx := context.Background()

	s := spec(srv.URL + "/ok")
	s.BodyContains = "healthy"
	if r := p.probe(ctx, s, t0); !r.OK || r.Status != 200 || r.LatencyMs <= 0 {
		t.Errorf("ok: %+v", r)
	}
	s.BodyContains = "nope"
	if r := p.probe(ctx, s, t0); r.OK || !strings.Contains(r.Error, "body") {
		t.Errorf("body mismatch: %+v", r)
	}
	if r := p.probe(ctx, spec(srv.URL+"/fail"), t0); r.OK || r.Status != 503 || r.Error != "HTTP 503" {
		t.Errorf("503: %+v", r)
	}
	s = spec(srv.URL + "/fail")
	s.ExpectStatus = 503
	if r := p.probe(ctx, s, t0); !r.OK {
		t.Errorf("expected 503: %+v", r)
	}
	// Redirects: not followed by default (302 counts as up), followed on request.
	s = spec(srv.URL + "/redirect")
	if r := p.probe(ctx, s, t0); !r.OK || r.Status != 302 {
		t.Errorf("redirect: %+v", r)
	}
	s.FollowRedirects, s.BodyContains = true, "healthy"
	if r := p.probe(ctx, s, t0); !r.OK || r.Status != 200 {
		t.Errorf("followed redirect: %+v", r)
	}
	s = spec(srv.URL + "/slow")
	s.Timeout = config.Duration(200 * time.Millisecond)
	if r := p.probe(ctx, s, t0); r.OK || r.Error != "timed out" {
		t.Errorf("timeout: %+v", r)
	}
}

func TestProbeTLSAndTCP(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	p := newProber()
	p.transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	r := p.probe(context.Background(), spec(srv.URL), t0)
	if !r.OK || r.CertExpiry.IsZero() {
		t.Errorf("tls: %+v", r)
	}
	// An untrusted certificate fails the check.
	if r := newProber().probe(context.Background(), spec(srv.URL), t0); r.OK || !strings.Contains(r.Error, "certificate") {
		t.Errorf("untrusted: %+v", r)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	tcp := &CheckSpec{Name: "t", Type: TypeTCP, Target: addr, Timeout: config.Duration(30 * time.Second)}
	if r := p.probe(context.Background(), tcp, t0); !r.OK {
		t.Errorf("tcp: %+v", r)
	}
	_ = ln.Close()
	if r := p.probe(context.Background(), tcp, t0); r.OK || r.Error == "" {
		t.Errorf("tcp closed: %+v", r)
	}
}

// fakeNotifier records notifications.
type fakeNotifier struct {
	mu     sync.Mutex
	events []notify.Event
}

func (f *fakeNotifier) Notify(_ context.Context, ev notify.Event, _ []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *fakeNotifier) CheckChannels(_ context.Context, names []string) error {
	for _, n := range names {
		if n != "ops" {
			return &alerts.ValidationError{Err: errors.New("unknown channel " + n)}
		}
	}
	return nil
}

func (f *fakeNotifier) Link(p string) string { return "https://nex.example.com" + p }

func (f *fakeNotifier) list() []notify.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]notify.Event(nil), f.events...)
}

func newService(t *testing.T) (*Service, *fakeNotifier) {
	t.Helper()
	st, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	n := &fakeNotifier{}
	s := New(st.Meta, n, 7*24*time.Hour, nil)
	now := t0
	s.now = func() time.Time { return now }
	return s, n
}

func TestServiceLifecycle(t *testing.T) {
	s, n := newService(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, CheckSpec{Name: "api", Type: TypeTCP, Target: "h:1", Channels: []string{"nope"}}, true); err == nil {
		t.Fatal("unknown channel accepted")
	}
	v, err := s.Create(ctx, CheckSpec{Name: "api", Type: TypeTCP, Target: "h:1", FailureThreshold: 2, Channels: []string{"ops"}, Service: "api"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, CheckSpec{Name: "api", Type: TypeTCP, Target: "h:2"}, true); !errors.Is(err, alerts.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	id := v.ID
	for i, ok := range []bool{true, false, false, false, true} {
		s.record(ctx, id, Result{Time: t0.Add(time.Duration(i) * time.Minute), OK: ok, LatencyMs: 10, Error: map[bool]string{false: "refused"}[ok]})
	}
	evs := n.list()
	if len(evs) != 2 || evs[0].State != notify.StateFiring || evs[0].Title != "api is down" || evs[0].Summary != "refused" ||
		evs[1].State != notify.StateResolved || evs[0].Key != evs[1].Key || evs[0].URL != "https://nex.example.com/uptime?check=1" {
		t.Fatalf("events = %+v", evs)
	}

	v, err = s.Check(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if v.Uptime24h == nil || *v.Uptime24h != 0.4 || v.LatencyMs != 10 || v.Status != StatusUp {
		t.Errorf("view = %+v", v)
	}
	pts, fails, err := s.History(ctx, id, t0.Add(-time.Hour), t0.Add(time.Hour), 120)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 5 || pts[1].Up != 0 || pts[1].LatencyMs != nil || *pts[0].LatencyMs != 10 || len(fails) != 3 || !fails[0].Time.Equal(t0.Add(3*time.Minute)) {
		t.Errorf("history = %+v %+v", pts, fails)
	}

	// Disabling a down check sends a recovery; disabled checks ignore results.
	for range 2 {
		s.record(ctx, id, Result{Time: t0.Add(10 * time.Minute), Error: "refused"})
	}
	if down, _ := s.Down(ctx); len(down) != 1 {
		t.Fatalf("down = %+v", down)
	}
	if _, err := s.Update(ctx, id, v.CheckSpec, false); err != nil {
		t.Fatal(err)
	}
	evs = n.list()
	if last := evs[len(evs)-1]; last.State != notify.StateResolved || last.Title != "api is no longer monitored" {
		t.Fatalf("disable: %+v", last)
	}
	before := len(evs)
	s.record(ctx, id, Result{Time: t0.Add(20 * time.Minute), OK: true})
	if len(n.list()) != before {
		t.Error("disabled check recorded a result")
	}
	if err := s.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Check(ctx, id); !errors.Is(err, alerts.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestSchedulerDue(t *testing.T) {
	s, _ := newService(t)
	checks := []Check{
		{ID: 1, Enabled: true, CheckSpec: CheckSpec{Interval: config.Duration(time.Minute)}},
		{ID: 2, Enabled: false, CheckSpec: CheckSpec{Interval: config.Duration(time.Minute)}},
		{ID: 3, Enabled: true, CheckSpec: CheckSpec{Interval: config.Duration(time.Minute)}, LastCheck: t0.Add(-30 * time.Second)},
	}
	if due := s.due(checks, t0); len(due) != 1 || due[0].ID != 1 {
		t.Fatalf("due = %+v", due)
	}
	// Still running: not due again.
	if due := s.due(checks, t0.Add(2*time.Minute)); len(due) != 1 || due[0].ID != 3 {
		t.Fatalf("due = %+v", due)
	}
	delete(s.running, 1)
	if due := s.due(checks, t0.Add(30*time.Second)); len(due) != 0 {
		t.Fatalf("due before interval = %+v", due)
	}
	if due := s.due(checks, t0.Add(time.Minute)); len(due) != 1 || due[0].ID != 1 {
		t.Fatalf("due = %+v", due)
	}
}

func TestRunProbesChecks(t *testing.T) {
	var hits sync.WaitGroup
	hits.Add(1)
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { once.Do(hits.Done) }))
	defer srv.Close()
	s, _ := newService(t)
	s.now = time.Now
	ctx, cancel := context.WithCancel(context.Background())
	v, err := s.Create(ctx, CheckSpec{Name: "web", Type: TypeHTTP, Target: srv.URL}, true)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	hits.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, _ := s.Check(context.Background(), v.ID)
		if c.Status == StatusUp {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("check not recorded: %+v", c)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}
