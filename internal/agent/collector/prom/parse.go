// Package prom scrapes Prometheus /metrics endpoints and converts them to
// OTLP. It includes a small parser for the Prometheus text exposition format
// (version 0.0.4) that also accepts OpenMetrics 1.0 text, so the agent does
// not need the Prometheus client libraries.
package prom

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Type is a metric family type.
type Type string

// Family types. OpenMetrics' "unknown" is folded into Untyped; "info" and
// "stateset" are kept so they can be mapped to gauges.
const (
	Counter        Type = "counter"
	Gauge          Type = "gauge"
	Histogram      Type = "histogram"
	GaugeHistogram Type = "gaugehistogram"
	Summary        Type = "summary"
	Info           Type = "info"
	StateSet       Type = "stateset"
	Untyped        Type = "untyped"
)

// Label is one name="value" pair.
type Label struct{ Name, Value string }

// Sample is one line of the exposition.
type Sample struct {
	Name   string
	Labels []Label
	Value  float64
	// TimestampMs is the sample's own timestamp in milliseconds; 0 = none.
	TimestampMs int64
}

// Family groups the samples of one metric.
type Family struct {
	Name    string
	Help    string
	Type    Type
	Unit    string
	Samples []Sample
}

// ParseError points at the offending line.
type ParseError struct {
	Line int
	Msg  string
}

func (e *ParseError) Error() string { return fmt.Sprintf("line %d: %s", e.Line, e.Msg) }

// suffixes a sample name may carry beyond its family name, by family type.
var suffixes = map[Type][]string{
	Counter:        {"_total", "_created"},
	Histogram:      {"_bucket", "_sum", "_count", "_created"},
	GaugeHistogram: {"_bucket", "_gsum", "_gcount"},
	Summary:        {"_sum", "_count", "_created"},
	Info:           {"_info"},
}

// Parse reads a text exposition. openMetrics selects OpenMetrics timestamp
// units (seconds instead of milliseconds); both dialects are otherwise
// accepted. A malformed line fails the whole parse, as in Prometheus.
func Parse(data []byte, openMetrics bool) ([]*Family, error) {
	p := parser{openMetrics: openMetrics, byName: map[string]*Family{}}
	lineNo := 0
	for len(data) > 0 {
		lineNo++
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		line = bytes.TrimRight(line, "\r")
		if err := p.line(string(line)); err != nil {
			return nil, &ParseError{Line: lineNo, Msg: err.Error()}
		}
		if p.eof {
			break
		}
	}
	return p.families, nil
}

type parser struct {
	openMetrics bool
	eof         bool
	families    []*Family
	byName      map[string]*Family
}

func (p *parser) family(name string) *Family {
	if f, ok := p.byName[name]; ok {
		return f
	}
	f := &Family{Name: name, Type: Untyped}
	p.byName[name] = f
	p.families = append(p.families, f)
	return f
}

func (p *parser) line(s string) error {
	t := strings.TrimLeft(s, " \t")
	if t == "" {
		return nil
	}
	if t[0] == '#' {
		return p.comment(t)
	}
	smp, err := parseSample(t, p.openMetrics)
	if err != nil {
		return err
	}
	f := p.owner(smp.Name)
	f.Samples = append(f.Samples, smp)
	return nil
}

// owner finds the family a sample belongs to: its exact name, or a typed
// family whose name plus a type-specific suffix gives the sample name.
func (p *parser) owner(name string) *Family {
	if f, ok := p.byName[name]; ok {
		return f
	}
	for i := len(name) - 1; i > 0; i-- {
		if name[i] != '_' {
			continue
		}
		base, suf := name[:i], name[i:]
		if f, ok := p.byName[base]; ok {
			for _, s := range suffixes[f.Type] {
				if s == suf {
					return f
				}
			}
		}
	}
	return p.family(name)
}

func (p *parser) comment(t string) error {
	fields := strings.SplitN(strings.TrimSpace(t[1:]), " ", 3)
	if len(fields) == 0 {
		return nil
	}
	switch fields[0] {
	case "EOF":
		p.eof = true
		return nil
	case "HELP", "TYPE", "UNIT":
	default:
		return nil // other comments are allowed and ignored
	}
	if len(fields) < 2 || !validName(fields[1]) {
		return fmt.Errorf("malformed # %s line", fields[0])
	}
	f := p.family(fields[1])
	rest := ""
	if len(fields) == 3 {
		rest = fields[2]
	}
	switch fields[0] {
	case "HELP":
		f.Help = unescapeHelp(rest)
	case "UNIT":
		f.Unit = strings.TrimSpace(rest)
	case "TYPE":
		typ := Type(strings.ToLower(strings.TrimSpace(rest)))
		switch typ {
		case Counter, Gauge, Histogram, GaugeHistogram, Summary, Info, StateSet, Untyped:
		case "unknown":
			typ = Untyped
		default:
			return fmt.Errorf("unknown metric type %q", rest)
		}
		if len(f.Samples) > 0 {
			return fmt.Errorf("# TYPE for %s after its samples", f.Name)
		}
		f.Type = typ
	}
	return nil
}

func unescapeHelp(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			case '\\':
				b.WriteByte('\\')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func validName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == ':' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func isLabelChar(c byte, first bool) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (!first && c >= '0' && c <= '9')
}

// parseSample parses `name{labels} value [timestamp] [# exemplar]`. The
// metric name may also be given as a quoted first label-set entry
// ({"my.metric", a="b"}), as in newer exposition formats.
func parseSample(s string, openMetrics bool) (Sample, error) {
	var smp Sample
	i := 0
	for i < len(s) && (s[i] == '_' || s[i] == ':' || (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (i > 0 && s[i] >= '0' && s[i] <= '9')) {
		i++
	}
	smp.Name = s[:i]
	j := i
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j < len(s) && s[j] == '{' {
		i = j
		n, labels, name, err := parseLabels(s[i:])
		if err != nil {
			return smp, err
		}
		if name != "" {
			if smp.Name != "" {
				return smp, errors.New("metric name given twice")
			}
			smp.Name = name
		}
		smp.Labels = labels
		i += n
	}
	if smp.Name == "" {
		return smp, errors.New("missing metric name")
	}
	rest := s[i:]
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return smp, errors.New("expected whitespace before value")
	}
	// Drop an OpenMetrics exemplar.
	if j := strings.Index(rest, " # "); j >= 0 {
		rest = rest[:j]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 || len(fields) > 2 {
		return smp, errors.New("expected value and optional timestamp")
	}
	v, err := parseValue(fields[0])
	if err != nil {
		return smp, err
	}
	smp.Value = v
	if len(fields) == 2 {
		if openMetrics {
			sec, err := strconv.ParseFloat(fields[1], 64)
			if err != nil || math.IsNaN(sec) || math.IsInf(sec, 0) {
				return smp, fmt.Errorf("invalid timestamp %q", fields[1])
			}
			smp.TimestampMs = int64(sec * 1000)
		} else {
			ms, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return smp, fmt.Errorf("invalid timestamp %q", fields[1])
			}
			smp.TimestampMs = ms
		}
	}
	return smp, nil
}

func parseValue(s string) (float64, error) {
	switch s {
	case "+Inf", "Inf", "+inf", "inf":
		return math.Inf(1), nil
	case "-Inf", "-inf":
		return math.Inf(-1), nil
	case "NaN", "nan":
		return math.NaN(), nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", s)
	}
	return v, nil
}

// parseLabels parses a {...} block starting at s[0] == '{'. It returns the
// number of bytes consumed, the labels, and a quoted metric name if present.
func parseLabels(s string) (int, []Label, string, error) {
	i := 1
	var labels []Label
	var name string
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return 0, nil, "", errors.New("unterminated label set")
		}
		if s[i] == '}' {
			return i + 1, labels, name, nil
		}
		var key string
		if s[i] == '"' {
			q, n, err := parseQuoted(s[i:])
			if err != nil {
				return 0, nil, "", err
			}
			i += n
			for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
			if i < len(s) && (s[i] == ',' || s[i] == '}') {
				// A bare quoted string is the metric name.
				if name != "" || len(labels) > 0 {
					return 0, nil, "", errors.New("quoted metric name must come first")
				}
				name = q
				if s[i] == ',' {
					i++
				}
				continue
			}
			key = q
		} else {
			st := i
			for i < len(s) && isLabelChar(s[i], i == st) {
				i++
			}
			key = s[st:i]
			if key == "" {
				return 0, nil, "", fmt.Errorf("invalid label name at %q", trunc(s[st:]))
			}
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			return 0, nil, "", fmt.Errorf("expected '=' after label %q", key)
		}
		i++
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] != '"' {
			return 0, nil, "", fmt.Errorf("expected quoted value for label %q", key)
		}
		val, n, err := parseQuoted(s[i:])
		if err != nil {
			return 0, nil, "", err
		}
		i += n
		for _, l := range labels {
			if l.Name == key {
				return 0, nil, "", fmt.Errorf("duplicate label %q", key)
			}
		}
		labels = append(labels, Label{Name: key, Value: val})
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i < len(s) && s[i] == ',' {
			i++
			continue
		}
		if i < len(s) && s[i] == '}' {
			return i + 1, labels, name, nil
		}
		return 0, nil, "", errors.New("expected ',' or '}' in label set")
	}
}

// parseQuoted parses a "..." string with \\, \" and \n escapes starting at
// s[0] == '"', returning the value and the bytes consumed.
func parseQuoted(s string) (string, int, error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			return b.String(), i + 1, nil
		case '\\':
			if i+1 >= len(s) {
				return "", 0, errors.New("unterminated escape")
			}
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case '\\', '"':
				b.WriteByte(s[i])
			default:
				// Prometheus keeps unknown escapes verbatim.
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		case '\n':
			return "", 0, errors.New("newline in label value")
		default:
			b.WriteByte(c)
		}
	}
	return "", 0, errors.New("unterminated quoted string")
}

func trunc(s string) string {
	if len(s) > 20 {
		return s[:20] + "..."
	}
	return s
}
