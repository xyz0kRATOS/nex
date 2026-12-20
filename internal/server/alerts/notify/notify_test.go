package notify

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
)

var testTime = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func testEvent() Event {
	return Event{
		Kind: KindRule, State: StateFiring, Key: "rule:1:checkout", Title: "checkout p95 > 500ms",
		Summary: "p95 is 812ms <@here>", Severity: SeverityCritical, Services: []string{"checkout"},
		Source: "slow checkout", URL: "https://nex.example.com/alerts", Time: testTime,
		Fields: []Field{{"Value", "812"}},
	}
}

// capture records the requests an httptest server receives.
type capture struct {
	mu     sync.Mutex
	bodies []map[string]any
	hdrs   []http.Header
	raw    [][]byte
	status int
}

func (c *capture) server(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		c.mu.Lock()
		c.bodies = append(c.bodies, m)
		c.hdrs = append(c.hdrs, r.Header.Clone())
		c.raw = append(c.raw, b)
		st := c.status
		c.mu.Unlock()
		if st == 0 {
			st = http.StatusOK
		}
		w.WriteHeader(st)
	}))
	t.Cleanup(s.Close)
	return s
}

func newTestSender() *Sender {
	s := NewSender()
	s.now = func() time.Time { return testTime }
	return s
}

func TestSlackPayload(t *testing.T) {
	var c capture
	srv := c.server(t)
	err := newTestSender().Send(context.Background(), config.ChannelConfig{Type: config.ChannelSlack, URL: srv.URL}, testEvent())
	if err != nil {
		t.Fatal(err)
	}
	b := c.bodies[0]
	if b["text"] != "[FIRING] checkout p95 &gt; 500ms" {
		t.Errorf("text = %v", b["text"])
	}
	att := b["attachments"].([]any)[0].(map[string]any)
	if att["title_link"] != "https://nex.example.com/alerts" || att["color"] != "#e01e5a" {
		t.Errorf("attachment = %v", att)
	}
	if !strings.Contains(att["text"].(string), "&lt;@here&gt;") {
		t.Errorf("mention not escaped: %v", att["text"])
	}
}

func TestDiscordPayload(t *testing.T) {
	var c capture
	srv := c.server(t)
	ev := testEvent()
	ev.State = StateResolved
	if err := newTestSender().Send(context.Background(), config.ChannelConfig{Type: config.ChannelDiscord, URL: srv.URL}, ev); err != nil {
		t.Fatal(err)
	}
	b := c.bodies[0]
	embed := b["embeds"].([]any)[0].(map[string]any)
	if embed["title"] != "[RESOLVED] checkout p95 > 500ms" || embed["color"].(float64) != 0x2eb67d {
		t.Errorf("embed = %v", embed)
	}
	if am := b["allowed_mentions"].(map[string]any); len(am["parse"].([]any)) != 0 {
		t.Errorf("allowed_mentions = %v", am)
	}
}

func TestTeamsPayload(t *testing.T) {
	var c capture
	srv := c.server(t)
	if err := newTestSender().Send(context.Background(), config.ChannelConfig{Type: config.ChannelTeams, URL: srv.URL}, testEvent()); err != nil {
		t.Fatal(err)
	}
	att := c.bodies[0]["attachments"].([]any)[0].(map[string]any)
	if att["contentType"] != "application/vnd.microsoft.card.adaptive" {
		t.Fatalf("contentType = %v", att["contentType"])
	}
	card := att["content"].(map[string]any)
	if card["type"] != "AdaptiveCard" || len(card["actions"].([]any)) != 1 {
		t.Errorf("card = %v", card)
	}
}

func TestPagerDutyTriggerAndResolve(t *testing.T) {
	var c capture
	c.status = http.StatusAccepted
	srv := c.server(t)
	s := newTestSender()
	s.PagerDutyURL = srv.URL
	ch := config.ChannelConfig{Type: config.ChannelPagerDuty, RoutingKey: "rk"}
	ev := testEvent()
	if err := s.Send(context.Background(), ch, ev); err != nil {
		t.Fatal(err)
	}
	ev.State = StateResolved
	if err := s.Send(context.Background(), ch, ev); err != nil {
		t.Fatal(err)
	}
	trig, res := c.bodies[0], c.bodies[1]
	if trig["event_action"] != "trigger" || trig["dedup_key"] != "nex:rule:1:checkout" || trig["routing_key"] != "rk" {
		t.Errorf("trigger = %v", trig)
	}
	if p := trig["payload"].(map[string]any); p["severity"] != "critical" || p["component"] != "checkout" || p["source"] != "nex" {
		t.Errorf("payload = %v", p)
	}
	if res["event_action"] != "resolve" || res["dedup_key"] != trig["dedup_key"] || res["payload"] != nil {
		t.Errorf("resolve = %v", res)
	}
}

func TestWebhookSignature(t *testing.T) {
	var c capture
	srv := c.server(t)
	ch := config.ChannelConfig{Type: config.ChannelWebhook, URL: srv.URL, Secret: "s3cret"}
	if err := newTestSender().Send(context.Background(), ch, testEvent()); err != nil {
		t.Fatal(err)
	}
	h := c.hdrs[0]
	ts := h.Get(HeaderTimestamp)
	if ts != "1772366400" {
		t.Errorf("timestamp = %q", ts)
	}
	if got, want := h.Get(HeaderSignature), Sign("s3cret", ts, c.raw[0]); got != want || !strings.HasPrefix(got, "sha256=") {
		t.Errorf("signature = %q, want %q", got, want)
	}
	if h.Get("X-Nex-Event") != "rule.firing" {
		t.Errorf("event header = %q", h.Get("X-Nex-Event"))
	}
	var body WebhookBody
	if err := json.Unmarshal(c.raw[0], &body); err != nil || body.Version != 1 || body.Key != "rule:1:checkout" {
		t.Errorf("body = %+v, %v", body, err)
	}
	// No secret: no signature.
	ch.Secret = ""
	_ = newTestSender().Send(context.Background(), ch, testEvent())
	if c.hdrs[1].Get(HeaderSignature) != "" {
		t.Error("unexpected signature")
	}
}

func TestErrorsHideURLAndClassify(t *testing.T) {
	var c capture
	c.status = http.StatusNotFound
	srv := c.server(t)
	secretURL := srv.URL + "/services/T000/B000/SECRETTOKEN"
	err := newTestSender().Send(context.Background(), config.ChannelConfig{Type: config.ChannelSlack, URL: secretURL}, testEvent())
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 404 || Retryable(err) {
		t.Fatalf("err = %v", err)
	}
	c.status = http.StatusServiceUnavailable
	if err := newTestSender().Send(context.Background(), config.ChannelConfig{Type: config.ChannelSlack, URL: secretURL}, testEvent()); !Retryable(err) {
		t.Fatalf("503 should be retryable: %v", err)
	}
	// Network error: the message must not include the URL path.
	srv.Close()
	err = newTestSender().Send(context.Background(), config.ChannelConfig{Type: config.ChannelSlack, URL: secretURL}, testEvent())
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") || !Retryable(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestNoRedirects(t *testing.T) {
	var hit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer target.Close()
	redir := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer redir.Close()
	err := newTestSender().Send(context.Background(), config.ChannelConfig{Type: config.ChannelWebhook, URL: redir.URL}, testEvent())
	if err == nil || hit.Load() {
		t.Fatalf("redirect followed (err %v)", err)
	}
}

func quietLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestDispatcherRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	send := func(context.Context, config.ChannelConfig, Event) error {
		if calls.Add(1) < 3 {
			return &StatusError{Code: 502}
		}
		return nil
	}
	d := NewDispatcher(send, time.Second, quietLog())
	d.Backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	results := make(chan Result, 4)
	d.OnResult = func(r Result) { results <- r }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	d.Enqueue("ops", config.ChannelConfig{}, testEvent())
	select {
	case r := <-results:
		if r.Err != nil || r.Attempts != 3 {
			t.Fatalf("result = %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result")
	}
	if s := d.Stats(); s["sent"] != 1 {
		t.Errorf("stats = %v", s)
	}
}

func TestDispatcherGivesUp(t *testing.T) {
	var calls atomic.Int32
	send := func(context.Context, config.ChannelConfig, Event) error {
		calls.Add(1)
		return &StatusError{Code: 400} // permanent
	}
	d := NewDispatcher(send, time.Second, quietLog())
	d.Backoff = []time.Duration{time.Millisecond}
	results := make(chan Result, 2)
	d.OnResult = func(r Result) { results <- r }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	d.Enqueue("ops", config.ChannelConfig{}, testEvent())
	r := <-results
	if r.Err == nil || r.Attempts != 1 || calls.Load() != 1 {
		t.Fatalf("result = %+v calls=%d", r, calls.Load())
	}

	// Transient errors stop after the last backoff step.
	calls.Store(0)
	d.Send = func(context.Context, config.ChannelConfig, Event) error { calls.Add(1); return errors.New("down") }
	d.Enqueue("ops", config.ChannelConfig{}, testEvent())
	r = <-results
	if r.Err == nil || r.Attempts != 2 {
		t.Fatalf("result = %+v", r)
	}
}

func TestDispatcherNeverBlocks(t *testing.T) {
	d := NewDispatcher(func(context.Context, config.ChannelConfig, Event) error { return nil }, time.Second, quietLog())
	var dropped atomic.Int32
	d.OnResult = func(r Result) {
		if r.Dropped {
			dropped.Add(1)
		}
	}
	// Not running: the queue fills and further deliveries are dropped.
	done := make(chan struct{})
	go func() {
		for range QueueSize + 5 {
			d.Enqueue("ops", config.ChannelConfig{}, testEvent())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Enqueue blocked")
	}
	if dropped.Load() != 5 {
		t.Errorf("dropped = %d", dropped.Load())
	}
}

// fakeSMTP is a minimal SMTP server that records one message.
func fakeSMTP(t *testing.T, starttls bool) (addr string, got chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got = make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		say := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
		say("220 fake ESMTP")
		var log strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			log.WriteString(strings.TrimSpace(line) + "\n")
			switch {
			case strings.HasPrefix(cmd, "EHLO"):
				if starttls {
					say("250-fake")
					say("250-STARTTLS")
				} else {
					say("250-fake")
				}
				say("250 AUTH PLAIN")
			case strings.HasPrefix(cmd, "AUTH"):
				say("235 ok")
			case strings.HasPrefix(cmd, "DATA"):
				say("354 go")
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if l == ".\r\n" {
						break
					}
					log.WriteString(l)
				}
				say("250 queued")
			case strings.HasPrefix(cmd, "QUIT"):
				say("221 bye")
				got <- log.String()
				return
			case strings.HasPrefix(cmd, "STARTTLS"):
				say("454 not really")
			default:
				say("250 ok")
			}
		}
	}()
	return ln.Addr().String(), got
}

func TestEmail(t *testing.T) {
	addr, got := fakeSMTP(t, false)
	host, port, _ := net.SplitHostPort(addr)
	var p int
	for _, c := range port {
		p = p*10 + int(c-'0')
	}
	ch := config.ChannelConfig{
		Type: config.ChannelEmail, SMTPHost: host, SMTPPort: p, SMTPTLS: "none",
		Username: "nex", Password: "pw", From: "nex <nex@example.com>", To: []string{"oncall@example.com"},
	}
	ev := testEvent()
	ev.Title = "evil\r\nBcc: victim@example.com"
	if err := newTestSender().Send(context.Background(), ch, ev); err != nil {
		t.Fatal(err)
	}
	msg := <-got
	for _, want := range []string{"MAIL FROM:<nex@example.com>", "RCPT TO:<oncall@example.com>", "AUTH PLAIN", "Subject: [nex] [FIRING] evil  Bcc: victim@example.com", "Open in nex: https://nex.example.com/alerts"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in:\n%s", want, msg)
		}
	}
	if headers, _, _ := strings.Cut(msg, "\r\n\r\n"); strings.Contains(headers, "\nBcc:") {
		t.Errorf("header injection:\n%s", msg)
	}
}

func TestEmailRequiresStartTLS(t *testing.T) {
	addr, _ := fakeSMTP(t, false)
	host, port, _ := net.SplitHostPort(addr)
	var p int
	for _, c := range port {
		p = p*10 + int(c-'0')
	}
	ch := config.ChannelConfig{Type: config.ChannelEmail, SMTPHost: host, SMTPPort: p, From: "nex@example.com", To: []string{"a@example.com"}}
	err := newTestSender().Send(context.Background(), ch, testEvent())
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") || Retryable(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestDispatcherDropsSupersededRetry(t *testing.T) {
	var mu sync.Mutex
	var delivered []string
	fail := true
	send := func(_ context.Context, _ config.ChannelConfig, ev Event) error {
		mu.Lock()
		defer mu.Unlock()
		if ev.State == StateFiring && fail {
			fail = false
			return errors.New("timeout")
		}
		delivered = append(delivered, ev.State)
		return nil
	}
	d := NewDispatcher(send, time.Second, quietLog())
	d.Backoff = []time.Duration{50 * time.Millisecond}
	results := make(chan Result, 4)
	d.OnResult = func(r Result) { results <- r }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	firing := testEvent()
	d.Enqueue("pd", config.ChannelConfig{}, firing)
	time.Sleep(10 * time.Millisecond) // first attempt fails, retry scheduled
	resolved := firing
	resolved.State = StateResolved
	d.Enqueue("pd", config.ChannelConfig{}, resolved)
	r1, r2 := <-results, <-results
	if r1.Event.State != StateResolved || r1.Err != nil {
		t.Fatalf("first result = %+v", r1)
	}
	if r2.Event.State != StateFiring || !errors.Is(r2.Err, errSuperseded) {
		t.Fatalf("second result = %+v", r2)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 1 || delivered[0] != StateResolved {
		t.Errorf("delivered = %v", delivered)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.latest) != 0 {
		t.Errorf("latest not pruned: %v", d.latest)
	}
}
