// Package redact masks sensitive data (secrets, card numbers, optionally
// personal data) in log records and span attributes before the agent ships
// them. Every rule is precompiled; Go's RE2 engine runs in linear time, so no
// input can trigger catastrophic backtracking, and each rule has a cheap
// substring prefilter so the regexes only run on text that could match.
package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"sync/atomic"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
)

// Mask is the replacement for a value redacted because of its key.
const Mask = "[REDACTED]"

func tag(name string) string { return "[REDACTED:" + name + "]" }

type rule struct {
	name  string
	hint  func(s string) bool // cheap prefilter; nil = always run
	apply func(s string) string
}

// Redactor applies the configured rules. It is safe for concurrent use.
type Redactor struct {
	rules     []rule
	sensitive map[string]bool // attribute keys whose whole value is masked
	drop      map[string]bool
	hash      map[string]bool
	salt      string
	count     atomic.Int64
}

// New builds a Redactor; it returns nil when redaction is disabled or no rule
// is active. Patterns must have been validated (config.ValidateAgent).
func New(cfg config.RedactionConfig) (*Redactor, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	r := &Redactor{
		sensitive: map[string]bool{},
		drop:      lowerSet(cfg.DropKeys),
		hash:      lowerSet(cfg.HashKeys),
		salt:      cfg.HashSalt,
	}
	// Order matters: structured secrets (keyed values, JWTs, keys) go before
	// the generic number/address rules so their replacement tag is specific.
	if cfg.Passwords {
		r.rules = append(r.rules, keyedRule("password", passwordKeys), urlCredsRule())
		r.addSensitive(passwordKeys)
	}
	if cfg.AWSKeys {
		r.rules = append(r.rules, keyedRule("aws_secret", awsKeys), awsKeyIDRule())
		r.addSensitive(awsKeys)
	}
	if cfg.BearerTokens {
		r.rules = append(r.rules, authHeaderRule(), keyedRule("token", tokenKeys))
		r.addSensitive(tokenKeys)
		r.addSensitive([]string{"authorization", "proxy-authorization", "cookie", "set-cookie"})
	}
	if cfg.JWTs {
		r.rules = append(r.rules, jwtRule())
	}
	if cfg.APIKeys {
		r.rules = append(r.rules, apiKeyRule())
	}
	if cfg.CreditCards {
		r.rules = append(r.rules, rule{name: "card", hint: hasDigitRun, apply: redactCards})
	}
	if cfg.Emails {
		r.rules = append(r.rules, emailRule())
	}
	if cfg.IPv4 {
		r.rules = append(r.rules, ipv4Rule())
	}
	for _, c := range cfg.Custom {
		re, err := regexp.Compile(c.Pattern)
		if err != nil {
			return nil, err
		}
		repl := c.Replacement
		if repl == "" {
			repl = tag(c.Name)
		}
		r.rules = append(r.rules, rule{name: c.Name, apply: func(s string) string { return re.ReplaceAllString(s, repl) }})
	}
	if len(r.rules) == 0 && len(r.sensitive) == 0 && len(r.drop) == 0 && len(r.hash) == 0 {
		return nil, nil
	}
	return r, nil
}

func lowerSet(keys []string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[strings.ToLower(k)] = true
	}
	return m
}

func (r *Redactor) addSensitive(keys []string) {
	for _, k := range keys {
		r.sensitive[k] = true
	}
}

// Count returns how many values have been redacted so far.
func (r *Redactor) Count() int64 {
	if r == nil {
		return 0
	}
	return r.count.Load()
}

// String redacts free text.
func (r *Redactor) String(s string) string {
	if r == nil || s == "" {
		return s
	}
	out := s
	for i := range r.rules {
		ru := &r.rules[i]
		if ru.hint != nil && !ru.hint(out) {
			continue
		}
		out = ru.apply(out)
	}
	if out != s {
		r.count.Add(1)
	}
	return out
}

// Logs redacts log bodies and attributes in place. Changed values get new
// KeyValue/AnyValue objects, so values shared with other records (collectors
// reuse some attribute pointers) are never modified.
func (r *Redactor) Logs(rls []*logspb.ResourceLogs) {
	if r == nil {
		return
	}
	for _, rl := range rls {
		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				if lr.Body != nil {
					if v, ok := r.value(lr.Body); ok {
						lr.Body = v
					}
				}
				lr.Attributes = r.Attributes(lr.Attributes)
			}
		}
	}
}

// Traces redacts span, span event and span link attributes in place.
func (r *Redactor) Traces(rss []*tracepb.ResourceSpans) {
	if r == nil {
		return
	}
	for _, rs := range rss {
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				sp.Attributes = r.Attributes(sp.Attributes)
				for _, ev := range sp.Events {
					ev.Attributes = r.Attributes(ev.Attributes)
				}
				for _, l := range sp.Links {
					l.Attributes = r.Attributes(l.Attributes)
				}
				if sp.Status != nil && sp.Status.Message != "" {
					sp.Status.Message = r.String(sp.Status.Message)
				}
			}
		}
	}
}

// Attributes returns attrs with rules applied; the slice is reused unless a
// key is dropped.
func (r *Redactor) Attributes(attrs []*commonpb.KeyValue) []*commonpb.KeyValue {
	if r == nil {
		return attrs
	}
	dropped := false
	for i, kv := range attrs {
		if kv == nil {
			continue
		}
		lk := strings.ToLower(kv.Key)
		switch {
		case r.drop[lk]:
			attrs[i] = nil
			dropped = true
			r.count.Add(1)
		case r.hash[lk]:
			attrs[i] = &commonpb.KeyValue{Key: kv.Key, Value: strValue(r.hashValue(kv.Value))}
			r.count.Add(1)
		case r.isSensitiveKey(lk) && !isEmpty(kv.Value):
			attrs[i] = &commonpb.KeyValue{Key: kv.Key, Value: strValue(Mask)}
			r.count.Add(1)
		default:
			if v, ok := r.value(kv.Value); ok {
				attrs[i] = &commonpb.KeyValue{Key: kv.Key, Value: v}
			}
		}
	}
	if !dropped {
		return attrs
	}
	out := attrs[:0]
	for _, kv := range attrs {
		if kv != nil {
			out = append(out, kv)
		}
	}
	return out
}

// isSensitiveKey matches the whole key or its last dotted segment, so
// http.request.header.authorization is caught as well as authorization.
func (r *Redactor) isSensitiveKey(lk string) bool {
	if len(r.sensitive) == 0 {
		return false
	}
	if r.sensitive[lk] {
		return true
	}
	if i := strings.LastIndexByte(lk, '.'); i >= 0 {
		return r.sensitive[lk[i+1:]]
	}
	return false
}

// value returns a redacted copy of v and true if anything changed.
func (r *Redactor) value(v *commonpb.AnyValue) (*commonpb.AnyValue, bool) {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		if s := r.String(x.StringValue); s != x.StringValue {
			return strValue(s), true
		}
	case *commonpb.AnyValue_KvlistValue:
		if x.KvlistValue == nil {
			return v, false
		}
		in := x.KvlistValue.Values
		cp := append([]*commonpb.KeyValue(nil), in...)
		cp = r.Attributes(cp)
		if !samePtrs(in, cp) {
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: cp}}}, true
		}
	case *commonpb.AnyValue_ArrayValue:
		if x.ArrayValue == nil {
			return v, false
		}
		var cp []*commonpb.AnyValue
		for i, e := range x.ArrayValue.Values {
			if nv, ok := r.value(e); ok {
				if cp == nil {
					cp = append([]*commonpb.AnyValue(nil), x.ArrayValue.Values...)
				}
				cp[i] = nv
			}
		}
		if cp != nil {
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: cp}}}, true
		}
	}
	return v, false
}

func samePtrs(a, b []*commonpb.KeyValue) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (r *Redactor) hashValue(v *commonpb.AnyValue) string {
	h := sha256.New()
	h.Write([]byte(r.salt))
	h.Write([]byte(anyString(v)))
	return "sha256:" + hex.EncodeToString(h.Sum(nil)[:8])
}

func anyString(v *commonpb.AnyValue) string {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case nil:
		return ""
	default:
		return v.String()
	}
}

func isEmpty(v *commonpb.AnyValue) bool {
	s, ok := v.GetValue().(*commonpb.AnyValue_StringValue)
	return v.GetValue() == nil || (ok && s.StringValue == "")
}

func strValue(s string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
}
