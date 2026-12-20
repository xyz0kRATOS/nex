// Package rum receives browser monitoring (real user monitoring) beacons
// from the nex-rum.js script on customers' websites and turns them into the
// same data OTLP clients send: page views and fetch calls become spans,
// JavaScript errors become ERROR logs (fingerprinted, so they feed error
// groups and incidents), and Core Web Vitals become metric points.
//
// Everything in a beacon is untrusted: the browser token that authorizes it
// is public (it sits in page source), so the handler limits sizes, rates and
// route cardinality, and validates or clamps every field.
package rum

import (
	"math"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Limits on one beacon's content.
const (
	MaxEvents     = 100
	maxRouteLen   = 200
	maxURLLen     = 300
	maxMessageLen = 1000
	maxStackLen   = 8 << 10
	maxTypeLen    = 100
	maxFileLen    = 300
	maxDurMs      = 10 * 60 * 1000 // page and fetch durations
	maxVitalMs    = 120_000
	maxCLS        = 100
	maxSegments   = 20
)

// payload is the JSON document the script sends.
type payload struct {
	Key     string  `json:"key"`
	SentAt  float64 `json:"sent_at"` // client clock, unix ms
	Session string  `json:"session"`
	Events  []event `json:"events"`
}

// event is one page view, fetch, error or vitals record. Unused fields of a
// type are ignored.
type event struct {
	Type   string  `json:"t"`  // page, fetch, error, vitals
	TS     float64 `json:"ts"` // client clock, unix ms
	Trace  string  `json:"trace"`
	Span   string  `json:"span"`
	Parent string  `json:"parent"`
	Route  string  `json:"route"`

	// page
	Nav    string  `json:"nav"`
	Dur    float64 `json:"dur"`
	TTFB   float64 `json:"ttfb"`
	DCL    float64 `json:"dcl"`
	Load   float64 `json:"load"`
	Errors float64 `json:"errors"`

	// fetch
	Method string  `json:"method"`
	URL    string  `json:"url"`
	Status float64 `json:"status"`

	// error
	Kind  string  `json:"kind"`
	Msg   string  `json:"msg"`
	Stack string  `json:"stack"`
	File  string  `json:"file"`
	Line  float64 `json:"line"`
	Col   float64 `json:"col"`

	// vitals (absent = not measured)
	LCP *float64 `json:"lcp"`
	INP *float64 `json:"inp"`
	CLS *float64 `json:"cls"`
	FCP *float64 `json:"fcp"`
}

// clampStr makes s valid UTF-8 without control characters (newlines and
// tabs kept only when multiline) and at most n bytes.
func clampStr(s string, n int, multiline bool) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			if multiline {
				return r
			}
			return ' '
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// clampNum returns v limited to [lo, hi]; NaN and infinities become lo.
func clampNum(v, lo, hi float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < lo {
		return lo
	}
	return min(v, hi)
}

// validHex reports whether s is n lowercase hex digits, not all zero.
func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	nonzero := false
	for i := range len(s) {
		c := s[i]
		switch {
		case c == '0':
		case c >= '1' && c <= '9', c >= 'a' && c <= 'f':
			nonzero = true
		default:
			return false
		}
	}
	return nonzero
}

// NormalizeRoute turns a page path into a low-cardinality route: query and
// fragment dropped, and segments that look like identifiers (numbers,
// UUIDs, hex or long mixed tokens, emails) replaced by ":id". The script
// does the same; the server repeats it because the script can't be trusted.
func NormalizeRoute(p string) string {
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if strings.Contains(p, "://") {
		if u, err := url.Parse(p); err == nil {
			p = u.EscapedPath()
		}
	}
	segs := strings.Split(p, "/")
	out := make([]string, 0, min(len(segs), maxSegments))
	for _, s := range segs {
		if s == "" {
			continue
		}
		if len(out) == maxSegments {
			out = append(out, "…")
			break
		}
		if s != ":id" && looksLikeID(s) {
			s = ":id"
		}
		out = append(out, s)
	}
	r := clampStr("/"+strings.Join(out, "/"), maxRouteLen, false)
	return r
}

// looksLikeID reports whether a path segment is probably a variable value.
func looksLikeID(s string) bool {
	if strings.ContainsRune(s, '@') || len(s) > 40 {
		return true
	}
	digits, hex, letters := 0, 0, 0
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
			hex++
		case c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F':
			hex++
			letters++
		case c >= 'g' && c <= 'z' || c >= 'G' && c <= 'Z':
			letters++
		}
	}
	switch {
	case digits == len(s): // 12345
		return true
	case digits > 0 && hex == len(s) && len(s) >= 8: // deadbeef01
		return true
	case len(s) == 36 && strings.Count(s, "-") == 4: // UUID
		return true
	case digits >= 4 && len(s) >= 16 && letters > 0: // long tokens with digits
		return true
	}
	return false
}

// normalizeFetchURL keeps a fetch URL's origin (when absolute) and its
// normalized path. It returns the host for server.address ("" if relative).
func normalizeFetchURL(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "/", ""
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return NormalizeRoute(raw), ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return NormalizeRoute(raw), ""
	}
	host := strings.ToLower(clampStr(u.Host, 100, false))
	return clampStr(u.Scheme+"://"+host+NormalizeRoute(u.EscapedPath()), maxURLLen, false), u.Hostname()
}

var methods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}

func normalizeMethod(m string) string {
	m = strings.ToUpper(m)
	if methods[m] {
		return m
	}
	return "HTTP"
}

var navTypes = map[string]bool{"navigate": true, "reload": true, "back_forward": true, "prerender": true, "route_change": true}

func normalizeNav(n string) string {
	if navTypes[n] {
		return n
	}
	return "navigate"
}
