// Package uptime runs server-side availability checks: HTTP(S) requests
// (status, optional body substring, TLS certificate expiry) and TCP
// connects. Results are stored for uptime percentages and latency charts;
// a check alerts after N consecutive failures and again when it recovers.
//
// Checks are created by admins and run from the server's network, so they
// can reach internal addresses (that is often the point). Treat the admin
// role accordingly: an admin can make the server send requests anywhere.
package uptime

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/alerts"
	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
)

// Check types.
const (
	TypeHTTP = "http"
	TypeTCP  = "tcp"
)

// Check statuses.
const (
	StatusPending = "pending" // no result yet
	StatusUp      = "up"
	StatusDown    = "down"
)

// MaxChecks bounds configured checks.
const MaxChecks = 100

// CheckSpec is the user-editable part of a check.
type CheckSpec struct {
	Name   string `json:"name"`
	Type   string `json:"type"`   // http or tcp
	Target string `json:"target"` // URL (http) or host:port (tcp)
	// HTTP only.
	Method          string `json:"method,omitempty"`        // GET (default), HEAD or POST (empty body)
	ExpectStatus    int    `json:"expect_status,omitempty"` // 0: any 2xx or 3xx
	BodyContains    string `json:"body_contains,omitempty"`
	FollowRedirects bool   `json:"follow_redirects,omitempty"`
	// CertExpiryDays warns when an HTTPS certificate expires within this
	// many days (0: off).
	CertExpiryDays int `json:"cert_expiry_days,omitempty"`

	Interval         config.Duration `json:"interval"`
	Timeout          config.Duration `json:"timeout"`
	FailureThreshold int             `json:"failure_threshold"` // consecutive failures before alerting
	Service          string          `json:"service,omitempty"` // optional, for silences and context
	Severity         string          `json:"severity"`
	Channels         []string        `json:"channels"`
}

// Check is a stored check with its current status.
type Check struct {
	ID int64 `json:"id"`
	CheckSpec
	Enabled     bool      `json:"enabled"`
	Status      string    `json:"status"`
	StatusSince time.Time `json:"status_since,omitzero"`
	Failures    int       `json:"consecutive_failures"`
	LastCheck   time.Time `json:"last_check,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	CertExpiry  time.Time `json:"cert_expiry,omitzero"`
	CertAlert   bool      `json:"cert_alert"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Result is one probe outcome.
type Result struct {
	Time       time.Time `json:"time"`
	OK         bool      `json:"ok"`
	LatencyMs  float64   `json:"latency_ms"`
	Status     int       `json:"status,omitempty"` // HTTP status
	Error      string    `json:"error,omitempty"`
	CertExpiry time.Time `json:"-"`
}

func invalid(err error) error { return &alerts.ValidationError{Err: err} }

// normalize fills defaults and validates.
func (c *CheckSpec) normalize() error {
	var errs []error
	if c.Name == "" || len(c.Name) > 100 || strings.TrimSpace(c.Name) != c.Name || strings.IndexFunc(c.Name, unicode.IsControl) >= 0 {
		errs = append(errs, errors.New("name: 1-100 characters, no surrounding spaces"))
	}
	switch c.Type {
	case TypeHTTP:
		u, err := url.Parse(c.Target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, errors.New("target: an absolute http or https URL"))
		}
		if c.Method == "" {
			c.Method = "GET"
		}
		c.Method = strings.ToUpper(c.Method)
		if !slices.Contains([]string{"GET", "HEAD", "POST"}, c.Method) {
			errs = append(errs, errors.New("method: GET, HEAD or POST"))
		}
		if c.ExpectStatus != 0 && (c.ExpectStatus < 100 || c.ExpectStatus > 599) {
			errs = append(errs, errors.New("expect_status: an HTTP status code, or 0 for any 2xx/3xx"))
		}
		if len(c.BodyContains) > 1000 {
			errs = append(errs, errors.New("body_contains: at most 1000 characters"))
		}
		if c.CertExpiryDays < 0 || c.CertExpiryDays > 365 {
			errs = append(errs, errors.New("cert_expiry_days: between 0 and 365"))
		}
	case TypeTCP:
		host, port, err := net.SplitHostPort(c.Target)
		if err != nil || host == "" || port == "" {
			errs = append(errs, errors.New("target: host:port"))
		}
		c.Method, c.ExpectStatus, c.BodyContains, c.FollowRedirects, c.CertExpiryDays = "", 0, "", false, 0
	default:
		errs = append(errs, errors.New("type: http or tcp"))
	}
	if len(c.Target) > 2000 {
		errs = append(errs, errors.New("target: at most 2000 characters"))
	}
	if c.Interval == 0 {
		c.Interval = config.Duration(time.Minute)
	}
	if c.Timeout == 0 {
		c.Timeout = config.Duration(10 * time.Second)
	}
	if c.FailureThreshold == 0 {
		c.FailureThreshold = 3
	}
	if iv := c.Interval.Std(); iv < 30*time.Second || iv > 24*time.Hour {
		errs = append(errs, errors.New("interval: between 30s and 24h"))
	}
	if to := c.Timeout.Std(); to < time.Second || to > time.Minute || to >= c.Interval.Std() {
		errs = append(errs, errors.New("timeout: between 1s and 1m, and shorter than the interval"))
	}
	if c.FailureThreshold < 1 || c.FailureThreshold > 20 {
		errs = append(errs, errors.New("failure_threshold: between 1 and 20"))
	}
	if c.Severity == "" {
		c.Severity = notify.SeverityCritical
	}
	if c.Severity != notify.SeverityInfo && c.Severity != notify.SeverityWarning && c.Severity != notify.SeverityCritical {
		errs = append(errs, errors.New("severity: info, warning or critical"))
	}
	if len(c.Service) > 200 {
		errs = append(errs, errors.New("service: at most 200 characters"))
	}
	if c.Channels == nil {
		c.Channels = []string{}
	}
	if len(c.Channels) > 10 {
		errs = append(errs, fmt.Errorf("channels: at most %d", 10))
	}
	if err := errors.Join(errs...); err != nil {
		return invalid(err)
	}
	return nil
}

// Transitions reported by apply.
const (
	changeDown   = "down"
	changeUp     = "up"
	changeCert   = "cert"    // certificate expiry within the threshold
	changeCertOK = "cert_ok" // certificate renewed
)

// apply updates the check's status with a result and returns what changed.
func apply(c *Check, r Result) []string {
	var out []string
	c.LastCheck = r.Time
	if r.OK {
		c.Failures, c.LastError = 0, ""
		if c.Status != StatusUp {
			if c.Status == StatusDown {
				out = append(out, changeUp)
			}
			c.Status, c.StatusSince = StatusUp, r.Time
		}
	} else {
		c.Failures++
		c.LastError = r.Error
		if c.Failures >= c.FailureThreshold && c.Status != StatusDown {
			c.Status, c.StatusSince = StatusDown, r.Time
			out = append(out, changeDown)
		}
	}
	if !r.CertExpiry.IsZero() {
		c.CertExpiry = r.CertExpiry
	}
	if c.CertExpiryDays > 0 && !c.CertExpiry.IsZero() {
		soon := c.CertExpiry.Sub(r.Time) < time.Duration(c.CertExpiryDays)*24*time.Hour
		switch {
		case soon && !c.CertAlert:
			c.CertAlert = true
			out = append(out, changeCert)
		case !soon && c.CertAlert:
			c.CertAlert = false
			out = append(out, changeCertOK)
		}
	} else if c.CertAlert {
		c.CertAlert = false
		out = append(out, changeCertOK)
	}
	return out
}
