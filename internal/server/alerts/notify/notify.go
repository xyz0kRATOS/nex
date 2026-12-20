// Package notify delivers alert notifications to Slack, Discord, Microsoft
// Teams, PagerDuty, email (SMTP) and generic JSON webhooks, with plain HTTP
// (no vendor SDKs). A Dispatcher queues deliveries so that detection and
// ingest never wait on a slow or failing endpoint, and retries transient
// failures with backoff.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/version"
)

// Event kinds and states.
const (
	KindIncident = "incident"
	KindRule     = "rule"
	KindUptime   = "uptime"
	KindTest     = "test"

	StateFiring   = "firing"
	StateResolved = "resolved"

	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Event is one notification: something started (firing) or ended (resolved).
type Event struct {
	Kind     string `json:"kind"`  // incident, rule, uptime, test
	State    string `json:"state"` // firing, resolved
	// Key identifies the alert across its firing and resolved notifications
	// (e.g. "incident:12", "rule:3:checkout"); PagerDuty uses it to dedupe.
	Key      string    `json:"key"`
	Title    string    `json:"title"`
	Summary  string    `json:"summary,omitempty"`
	Severity string    `json:"severity"` // info, warning, critical
	Services []string  `json:"services,omitempty"`
	Source   string    `json:"source,omitempty"` // rule or check name
	URL      string    `json:"url,omitempty"`    // dashboard link, when server.http.public_url is set
	Time     time.Time `json:"time"`
	Fields   []Field   `json:"fields,omitempty"`
	// IncidentID is set for incident events (silences can target one).
	IncidentID int64 `json:"incident_id,omitempty"`
}

// Field is a labelled detail shown with the notification.
type Field struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Firing reports whether the event starts an alert.
func (e Event) Firing() bool { return e.State != StateResolved }

// heading is "[FIRING] title" / "[RESOLVED] title".
func (e Event) heading() string {
	tag := "FIRING"
	switch {
	case e.Kind == KindTest:
		tag = "TEST"
	case !e.Firing():
		tag = "RESOLVED"
	}
	return "[" + tag + "] " + e.Title
}

// Sender delivers one event to one channel.
type Sender struct {
	Client *http.Client
	// PagerDutyURL is the default Events API v2 endpoint.
	PagerDutyURL string
	now          func() time.Time
}

// DefaultPagerDutyURL is PagerDuty's Events API v2 endpoint.
const DefaultPagerDutyURL = "https://events.pagerduty.com/v2/enqueue"

// NewSender builds a sender whose HTTP client never follows redirects (a
// webhook that redirects is misconfigured, and following could reach an
// unintended host).
func NewSender() *Sender {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 4
	tr.IdleConnTimeout = 30 * time.Second
	return &Sender{
		Client: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		PagerDutyURL: DefaultPagerDutyURL,
		now:          time.Now,
	}
}

// Send delivers ev to a channel. ctx bounds the attempt. Errors never
// contain the channel's URL or keys.
func (s *Sender) Send(ctx context.Context, ch config.ChannelConfig, ev Event) error {
	switch ch.Type {
	case config.ChannelSlack:
		return s.post(ctx, ch.URL, slackPayload(ev), nil)
	case config.ChannelDiscord:
		return s.post(ctx, ch.URL, discordPayload(ev), nil)
	case config.ChannelTeams:
		return s.post(ctx, ch.URL, teamsPayload(ev), nil)
	case config.ChannelPagerDuty:
		u := ch.URL
		if u == "" {
			u = s.PagerDutyURL
		}
		return s.post(ctx, u, pagerDutyPayload(ch.RoutingKey, ev), nil)
	case config.ChannelWebhook:
		body, hdr := webhookRequest(ch.Secret, ev, s.now())
		return s.post(ctx, ch.URL, json.RawMessage(body), hdr)
	case config.ChannelEmail:
		return sendEmail(ctx, ch, ev, s.now())
	}
	return fmt.Errorf("unknown channel type %q", ch.Type)
}

// StatusError is a non-2xx response.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("endpoint returned HTTP %d", e.Code) }

// Retryable reports whether a delivery error is worth retrying: network
// errors, timeouts, 429 and 5xx responses. Other 4xx responses mean the
// request or the channel's configuration is wrong.
func Retryable(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code == http.StatusTooManyRequests || se.Code >= 500
	}
	var pe *permanentError
	return !errors.As(err, &pe)
}

// permanentError marks failures that retrying can't fix.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

func (s *Sender) post(ctx context.Context, target string, payload any, hdr http.Header) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return &permanentError{err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return &permanentError{errors.New("invalid channel URL")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "nex/"+version.Get().Version)
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		// *url.Error includes the full URL, which holds the webhook's secret.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("deliver: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &StatusError{Code: resp.StatusCode}
	}
	return nil
}
