// Package alerts adds user-defined alert rules, silences and notification
// routing on top of incident detection. Rules are evaluated periodically
// against the 1-minute rollups and the log store; each rule's series move
// ok -> pending -> firing (after the rule's "for" duration) and back, and
// every transition to firing or back to ok is sent to the rule's channels
// unless a silence mutes it. Detected incidents are routed to channels that
// opt in; uptime checks (package uptime) send through the same path.
package alerts

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// Limits on user-defined objects (keep evaluation cheap on a small server).
const (
	MaxRules    = 200
	MaxSilences = 500
	MaxChannels = 50
	maxChannels = 10 // per rule or check
)

// ErrNotFound is returned for unknown ids or names.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a name is already taken.
var ErrConflict = errors.New("name already in use")

// ValidationError is a user error in a request.
type ValidationError struct{ Err error }

func (e *ValidationError) Error() string { return e.Err.Error() }
func (e *ValidationError) Unwrap() error { return e.Err }

func invalid(format string, a ...any) error {
	return &ValidationError{fmt.Errorf(format, a...)}
}

// --------------------------------------------------------------- channels ---

// Channel sources.
const (
	SourceConfig = "config" // nex.yaml; read-only in the API
	SourceAPI    = "api"
)

// Channel is a notification channel.
type Channel struct {
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name"`
	config.ChannelConfig
	Enabled   bool      `json:"enabled"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Redacted returns c with its secrets masked (set secrets become
// config.RedactedValue, so a client can tell they are set).
func (c Channel) Redacted() Channel {
	mask := func(s *string) {
		if *s != "" {
			*s = config.RedactedValue
		}
	}
	mask(&c.URL)
	mask(&c.RoutingKey)
	mask(&c.Secret)
	mask(&c.Password)
	c.To = slices.Clone(c.To)
	return c
}

// keepSecrets replaces masked secrets in an update with the stored values,
// so a client can edit a channel without re-entering its secrets.
func (c *Channel) keepSecrets(old Channel) {
	keep := func(s *string, prev string) {
		if *s == config.RedactedValue {
			*s = prev
		}
	}
	keep(&c.URL, old.URL)
	keep(&c.RoutingKey, old.RoutingKey)
	keep(&c.Secret, old.Secret)
	keep(&c.Password, old.Password)
}

func (c Channel) validate() error {
	if !config.ValidChannelName(c.Name) {
		return invalid("name: letters, digits, '_', '.' and '-' only (max 64)")
	}
	if err := c.ChannelConfig.Validate(); err != nil {
		return &ValidationError{err}
	}
	return nil
}

// ------------------------------------------------------------------ rules ---

// Rule kinds.
const (
	KindRED    = "red"    // service request rate, errors, latency
	KindMetric = "metric" // any metric through the query engine
	KindLog    = "log"    // count of log records matching a search
)

// RED signals.
var redSignals = map[string]string{
	"p50": "ms", "p95": "ms", "p99": "ms", "error_rate": "", "rate": "req/s", "errors": "", "calls": "",
}

var metricAggs = []string{"avg", "min", "max", "sum", "last", "rate"}

// RuleSpec is the user-editable part of a rule.
type RuleSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind"` // red, metric, log

	// red: Service empty evaluates every service separately.
	Service   string `json:"service,omitempty"`
	Operation string `json:"operation,omitempty"`
	Signal    string `json:"signal,omitempty"` // p50, p95, p99 (ms), error_rate (0..1), rate (req/s), errors, calls
	// MinCalls skips latency and error-rate evaluation for series with fewer
	// calls in the window (avoids alerts on a handful of requests).
	MinCalls int `json:"min_calls,omitempty"`

	// metric
	Metric  string            `json:"metric,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"` // equality filters; "service", "host", "container" also work
	Agg     string            `json:"agg,omitempty"`    // avg (default), min, max, sum, last, rate
	GroupBy []string          `json:"group_by,omitempty"`

	// log: a search string as on the Logs page, e.g. `service:checkout level:error timeout`.
	Query string `json:"query,omitempty"`

	Window    config.Duration `json:"window"` // evaluated range, e.g. 5m
	Op        string          `json:"op"`     // >, >=, <, <=
	Threshold float64         `json:"threshold"`
	For       config.Duration `json:"for"` // how long the condition must hold before firing
	Severity  string          `json:"severity"`
	Channels  []string        `json:"channels"`
}

// Rule is a stored rule.
type Rule struct {
	ID int64 `json:"id"`
	RuleSpec
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func validName(s string, maxLen int) bool {
	return s != "" && len(s) <= maxLen && strings.TrimSpace(s) == s &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

// normalize fills defaults and validates the spec (channels are checked by
// the Service, which knows them).
func (r *RuleSpec) normalize() error {
	var errs []error
	if !validName(r.Name, 100) {
		errs = append(errs, errors.New("name: 1-100 characters, no surrounding spaces"))
	}
	if len(r.Description) > 1000 {
		errs = append(errs, errors.New("description: at most 1000 characters"))
	}
	switch r.Kind {
	case KindRED:
		if _, ok := redSignals[r.Signal]; !ok {
			errs = append(errs, errors.New("signal: must be p50, p95, p99, error_rate, rate, errors or calls"))
		}
		if r.Operation != "" && r.Service == "" {
			errs = append(errs, errors.New("operation: requires a service"))
		}
		if r.MinCalls < 0 {
			errs = append(errs, errors.New("min_calls: must not be negative"))
		}
		r.Metric, r.Labels, r.Agg, r.GroupBy, r.Query = "", nil, "", nil, ""
	case KindMetric:
		if r.Metric == "" {
			errs = append(errs, errors.New("metric: required"))
		}
		if r.Agg == "" {
			r.Agg = "avg"
		}
		if !slices.Contains(metricAggs, r.Agg) {
			errs = append(errs, errors.New("agg: must be avg, min, max, sum, last or rate"))
		}
		if len(r.GroupBy) > 5 || len(r.Labels) > 20 {
			errs = append(errs, errors.New("group_by: at most 5 keys; labels: at most 20"))
		}
		r.Service, r.Operation, r.Signal, r.MinCalls, r.Query = "", "", "", 0, ""
	case KindLog:
		if _, err := query.Parse(r.Query); err != nil {
			errs = append(errs, fmt.Errorf("query: %w", err))
		}
		if len(r.Query) > 1000 {
			errs = append(errs, errors.New("query: at most 1000 characters"))
		}
		r.Service, r.Operation, r.Signal, r.MinCalls = "", "", "", 0
		r.Metric, r.Labels, r.Agg, r.GroupBy = "", nil, "", nil
	default:
		errs = append(errs, errors.New("kind: must be red, metric or log"))
	}
	if r.Window == 0 {
		r.Window = config.Duration(5 * time.Minute)
	}
	if w := r.Window.Std(); w < time.Minute || w > 6*time.Hour || w%time.Minute != 0 {
		errs = append(errs, errors.New("window: whole minutes between 1m and 6h"))
	}
	if f := r.For.Std(); f < 0 || f > 24*time.Hour {
		errs = append(errs, errors.New("for: between 0 and 24h"))
	}
	switch r.Op {
	case ">", ">=", "<", "<=":
	default:
		errs = append(errs, errors.New("op: must be >, >=, < or <="))
	}
	if math.IsNaN(r.Threshold) || math.IsInf(r.Threshold, 0) {
		errs = append(errs, errors.New("threshold: must be a number"))
	}
	if r.Severity == "" {
		r.Severity = notify.SeverityWarning
	}
	if !validSeverity(r.Severity) {
		errs = append(errs, errors.New("severity: must be info, warning or critical"))
	}
	if r.Channels == nil {
		r.Channels = []string{}
	}
	if len(r.Channels) > maxChannels {
		errs = append(errs, fmt.Errorf("channels: at most %d", maxChannels))
	}
	if err := errors.Join(errs...); err != nil {
		return &ValidationError{err}
	}
	return nil
}

func validSeverity(s string) bool {
	return s == notify.SeverityInfo || s == notify.SeverityWarning || s == notify.SeverityCritical
}

// compare applies the rule's operator.
func (r *RuleSpec) compare(v float64) bool {
	switch r.Op {
	case ">":
		return v > r.Threshold
	case ">=":
		return v >= r.Threshold
	case "<":
		return v < r.Threshold
	case "<=":
		return v <= r.Threshold
	}
	return false
}

// Condition describes the rule, e.g. "p95 of checkout > 500 ms over 5m".
func (r *RuleSpec) Condition() string {
	var what string
	switch r.Kind {
	case KindRED:
		what = r.Signal
		switch {
		case r.Operation != "":
			what += " of " + r.Service + " " + r.Operation
		case r.Service != "":
			what += " of " + r.Service
		default:
			what += " of each service"
		}
	case KindMetric:
		what = r.Agg + "(" + r.Metric + ")"
	case KindLog:
		what = "count of logs"
		if r.Query != "" {
			what += " matching \"" + r.Query + "\""
		}
	}
	unit := ""
	if r.Kind == KindRED && redSignals[r.Signal] != "" {
		unit = " " + redSignals[r.Signal]
	}
	return fmt.Sprintf("%s %s %s%s over %s", what, r.Op, formatValue(r.Threshold), unit, shortDuration(r.Window.Std()))
}

// shortDuration formats d without zero units: 5m, 1h, 1h30m.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func formatValue(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.4g", v)
}

// Rule series states.
const (
	StatePending = "pending"
	StateFiring  = "firing"
)

// RuleState is one series of a rule that is pending or firing.
type RuleState struct {
	RuleID int64 `json:"rule_id"`
	// Key identifies the series: a service name, a label set ("k=v,k=v") or
	// "" for a rule with a single series.
	Key       string            `json:"key"`
	Labels    map[string]string `json:"labels,omitempty"`
	State     string            `json:"state"`
	Since     time.Time         `json:"since"`
	Value     float64           `json:"value"`
	FiredAt   time.Time         `json:"fired_at,omitzero"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// EvalInfo is the outcome of a rule's last evaluation.
type EvalInfo struct {
	At      time.Time `json:"at"`
	Error   string    `json:"error,omitempty"`
	Samples []Sample  `json:"samples"`
}

// --------------------------------------------------------------- silences ---

// SilenceSpec says what a silence mutes and when. Set matchers must all
// match; a silence with no matcher mutes everything.
type SilenceSpec struct {
	Comment    string `json:"comment"`
	Kind       string `json:"kind,omitempty"`        // incident, rule or uptime
	Service    string `json:"service,omitempty"`     // glob; matches any of the event's services
	Name       string `json:"name,omitempty"`        // glob on the rule or uptime check name
	IncidentID int64  `json:"incident_id,omitempty"` // one incident
	// Weekly makes the silence recurring: it mutes only inside this window
	// (and only between StartsAt and EndsAt, when set).
	Weekly *Weekly `json:"weekly,omitempty"`
}

// Weekly is a recurring maintenance window. End before Start crosses
// midnight (e.g. 22:00-02:00); End equal to Start covers the whole day.
type Weekly struct {
	Days     []int  `json:"days"`     // 0 = Sunday ... 6 = Saturday
	Start    string `json:"start"`    // HH:MM
	End      string `json:"end"`      // HH:MM
	Timezone string `json:"timezone"` // IANA name; empty = UTC

	start, end int // minutes of the day
	loc        *time.Location
	days       [7]bool
}

// Silence is a stored silence.
type Silence struct {
	ID int64 `json:"id"`
	SilenceSpec
	StartsAt  time.Time `json:"starts_at"`
	EndsAt    time.Time `json:"ends_at,omitzero"` // zero: no end (recurring only)
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// --------------------------------------------------------- notification log ---

// Notification outcomes.
const (
	StatusSent     = "sent"
	StatusFailed   = "failed"
	StatusSilenced = "silenced"
	StatusDropped  = "dropped"
)

// Notification is one entry of the notification log.
type Notification struct {
	ID      int64     `json:"id"`
	Time    time.Time `json:"time"`
	Channel string    `json:"channel"`
	Kind    string    `json:"kind"`
	Key     string    `json:"key"`
	State   string    `json:"state"`
	Title   string    `json:"title"`
	Status  string    `json:"status"`
	Error   string    `json:"error,omitempty"`
}
