// Package query implements nex's read side: the log search syntax, and
// queries over logs, traces, metrics, RED totals, edges and events that fan
// out across time partitions.
package query

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Filter is a parsed log search such as:
//
//	service:checkout level:>=warn "payment declined" -timeout trace_id:4bf9...
//
// Bare words and "quoted phrases" are full-text matches; key:value pairs
// filter fields; a leading "-" negates either. Supported keys:
//
//	service (svc)       service name; * wildcards allowed
//	level (lvl)         trace|debug|info|warn|error|fatal, optionally >= or <=
//	trace_id (trace)    32 hex chars
//	span_id (span)      16 hex chars
//	fp (fingerprint)    error signature id
//	host, container     resource host name / container name
//	attr.<key>          log attribute equality, e.g. attr.http.route:/pay
type Filter struct {
	Services    []string
	NotServices []string
	MinSev      int32
	MaxSev      int32
	TraceID     []byte
	SpanID      []byte
	FP          int64
	Hosts       []string
	Containers  []string
	Attrs       []AttrFilter
	Words       []string
	NotWords    []string
}

// AttrFilter matches one log attribute.
type AttrFilter struct {
	Key, Value string
	Neg        bool
}

// Empty reports whether the filter matches everything.
func (f Filter) Empty() bool {
	return len(f.Services)+len(f.NotServices)+len(f.Hosts)+len(f.Containers)+len(f.Attrs)+len(f.Words)+len(f.NotWords) == 0 &&
		f.MinSev == 0 && f.MaxSev == 0 && f.TraceID == nil && f.SpanID == nil && f.FP == 0
}

// severity ranges per OTel SeverityNumber.
var levels = map[string][2]int32{
	"trace": {1, 4}, "debug": {5, 8}, "info": {9, 12}, "warn": {13, 16}, "warning": {13, 16},
	"error": {17, 20}, "err": {17, 20}, "fatal": {21, 24}, "critical": {21, 24},
}

// Parse parses a search string.
func Parse(s string) (Filter, error) {
	var f Filter
	toks, err := tokenize(s)
	if err != nil {
		return f, err
	}
	for _, t := range toks {
		if t.quoted || !strings.Contains(t.text, ":") {
			if t.text == "" {
				continue
			}
			if t.neg {
				f.NotWords = append(f.NotWords, t.text)
			} else {
				f.Words = append(f.Words, t.text)
			}
			continue
		}
		key, val, _ := strings.Cut(t.text, ":")
		key = strings.ToLower(key)
		if val == "" {
			return f, fmt.Errorf("%s: missing value", key)
		}
		switch {
		case key == "service" || key == "svc":
			if t.neg {
				f.NotServices = append(f.NotServices, val)
			} else {
				f.Services = append(f.Services, val)
			}
		case key == "level" || key == "lvl" || key == "severity":
			if t.neg {
				return f, fmt.Errorf("negated level is not supported; use level:<=info or level:>=warn")
			}
			if err := f.level(val); err != nil {
				return f, err
			}
		case key == "trace_id" || key == "trace":
			b, err := hex.DecodeString(strings.ToLower(val))
			if err != nil || len(b) != 16 {
				return f, fmt.Errorf("trace_id must be 32 hex characters")
			}
			f.TraceID = b
		case key == "span_id" || key == "span":
			b, err := hex.DecodeString(strings.ToLower(val))
			if err != nil || len(b) != 8 {
				return f, fmt.Errorf("span_id must be 16 hex characters")
			}
			f.SpanID = b
		case key == "fp" || key == "fingerprint":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return f, fmt.Errorf("fp must be a number")
			}
			f.FP = n
		case key == "host":
			f.Hosts = append(f.Hosts, val)
		case key == "container":
			f.Containers = append(f.Containers, val)
		case strings.HasPrefix(key, "attr."):
			f.Attrs = append(f.Attrs, AttrFilter{Key: t.text[len("attr."):strings.Index(t.text, ":")], Value: val, Neg: t.neg})
		default:
			// Unknown key: treat the whole token as text (e.g. "error: timeout").
			if t.neg {
				f.NotWords = append(f.NotWords, t.text)
			} else {
				f.Words = append(f.Words, t.text)
			}
		}
	}
	return f, nil
}

func (f *Filter) level(v string) error {
	op := ""
	for _, p := range []string{">=", "<=", ">", "<"} {
		if strings.HasPrefix(v, p) {
			op, v = p, v[len(p):]
			break
		}
	}
	r, ok := levels[strings.ToLower(v)]
	if !ok {
		return fmt.Errorf("unknown level %q (trace, debug, info, warn, error, fatal)", v)
	}
	switch op {
	case "":
		f.MinSev, f.MaxSev = r[0], r[1]
	case ">=":
		f.MinSev = r[0]
	case ">":
		f.MinSev = r[1] + 1
	case "<=":
		f.MaxSev = r[1]
	case "<":
		f.MaxSev = r[0] - 1
	}
	return nil
}

type token struct {
	text   string
	neg    bool
	quoted bool
}

func tokenize(s string) ([]token, error) {
	var out []token
	rs := []rune(s)
	for i := 0; i < len(rs); {
		if unicode.IsSpace(rs[i]) {
			i++
			continue
		}
		t := token{}
		if rs[i] == '-' && i+1 < len(rs) && !unicode.IsSpace(rs[i+1]) {
			t.neg = true
			i++
		}
		var b strings.Builder
		for i < len(rs) && !unicode.IsSpace(rs[i]) {
			if rs[i] == '"' {
				j := i + 1
				for j < len(rs) && rs[j] != '"' {
					j++
				}
				if j >= len(rs) {
					return nil, fmt.Errorf("unterminated quote")
				}
				if b.Len() == 0 && (j+1 >= len(rs) || unicode.IsSpace(rs[j+1])) {
					t.quoted = true
				}
				b.WriteString(string(rs[i+1 : j]))
				i = j + 1
				continue
			}
			b.WriteRune(rs[i])
			i++
		}
		t.text = b.String()
		out = append(out, t)
	}
	return out, nil
}

// FTS returns an FTS5 MATCH expression for the positive words (each quoted
// so user input can't inject FTS syntax), plus NOT clauses when there is at
// least one positive word. ok is false when there are no positive words.
func (f Filter) FTS() (expr string, ok bool) {
	if len(f.Words) == 0 {
		return "", false
	}
	q := func(w string) string { return `"` + strings.ReplaceAll(w, `"`, `""`) + `"` }
	parts := make([]string, len(f.Words))
	for i, w := range f.Words {
		parts[i] = q(w)
	}
	expr = strings.Join(parts, " AND ")
	for _, w := range f.NotWords {
		expr += " NOT " + q(w)
	}
	return expr, true
}

// Matches evaluates the filter against one record in memory (live tail).
// Host and container filters are resolved by the caller into resource ids.
func (f Filter) Matches(service string, sev int32, body string, traceID, spanID []byte, fp int64, attrs map[string]string) bool {
	if len(f.Services) > 0 && !anyGlob(f.Services, service) {
		return false
	}
	if anyGlob(f.NotServices, service) {
		return false
	}
	if f.MinSev > 0 && sev < f.MinSev || f.MaxSev > 0 && sev > f.MaxSev {
		return false
	}
	if f.TraceID != nil && string(f.TraceID) != string(traceID) || f.SpanID != nil && string(f.SpanID) != string(spanID) {
		return false
	}
	if f.FP != 0 && f.FP != fp {
		return false
	}
	lower := strings.ToLower(body)
	for _, w := range f.Words {
		if !strings.Contains(lower, strings.ToLower(w)) {
			return false
		}
	}
	for _, w := range f.NotWords {
		if strings.Contains(lower, strings.ToLower(w)) {
			return false
		}
	}
	for _, a := range f.Attrs {
		if (attrs[a.Key] == a.Value) == a.Neg {
			return false
		}
	}
	return true
}

// Glob matches s against a pattern where * matches any run of characters.
func Glob(pattern, s string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == s
	}
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for i, p := range parts[1:] {
		if i == len(parts)-2 {
			return strings.HasSuffix(s, p)
		}
		j := strings.Index(s, p)
		if j < 0 {
			return false
		}
		s = s[j+len(p):]
	}
	return true
}

func anyGlob(patterns []string, s string) bool {
	for _, p := range patterns {
		if Glob(p, s) {
			return true
		}
	}
	return false
}

// globToLike converts a * glob to a SQL LIKE pattern (escape char \).
func globToLike(p string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`, `*`, `%`)
	return r.Replace(p)
}

// MatchesResource evaluates the host: and container: terms against a
// record's source (for in-memory matching where resource ids aren't known).
func (f Filter) MatchesResource(host, container string) bool {
	if len(f.Hosts) > 0 && !anyGlob(f.Hosts, host) {
		return false
	}
	return len(f.Containers) == 0 || anyGlob(f.Containers, container)
}
