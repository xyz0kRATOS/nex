package promapi

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// valueType is the type an expression evaluates to.
type valueType int

const (
	typeScalar valueType = iota
	typeVector
	typeMatrix
	typeString
)

func (t valueType) String() string {
	return [...]string{"scalar", "instant vector", "range vector", "string"}[t]
}

// expr is a parsed PromQL expression.
type expr interface {
	Type() valueType
	String() string
}

type numberLit struct{ val float64 }

type stringLit struct{ val string }

type matchType int

const (
	matchEqual matchType = iota
	matchNotEqual
	matchRegexp
	matchNotRegexp
)

func (m matchType) String() string { return [...]string{"=", "!=", "=~", "!~"}[m] }

// matcher is one label matcher. Regexes are fully anchored, as in Prometheus.
type matcher struct {
	typ   matchType
	name  string
	value string
	re    *regexp.Regexp
}

func (m *matcher) matches(v string) bool {
	switch m.typ {
	case matchEqual:
		return v == m.value
	case matchNotEqual:
		return v != m.value
	case matchRegexp:
		return m.re.MatchString(v)
	default:
		return !m.re.MatchString(v)
	}
}

func (m *matcher) String() string { return m.name + m.typ.String() + strconv.Quote(m.value) }

type vectorSelector struct {
	name     string // from the metric-name position, may be empty
	matchers []*matcher
	offset   int64 // ms
}

type matrixSelector struct {
	vs  *vectorSelector
	rng int64 // ms
}

type call struct {
	fn   *function
	args []expr
}

type aggregateExpr struct {
	op       string
	expr     expr
	param    expr // topk/bottomk k
	grouping []string
	without  bool
	hasGroup bool // by()/without() given (possibly empty)
}

type vectorMatching struct {
	on     bool
	labels []string
}

type binaryExpr struct {
	op         tokKindOrSet
	lhs, rhs   expr
	returnBool bool
	matching   *vectorMatching // nil: default (ignoring nothing)
}

type parenExpr struct{ expr expr }

type unaryExpr struct {
	neg  bool
	expr expr
}

// tokKindOrSet is a binary operator: an arithmetic/comparison token or a set
// operator (and, or, unless).
type tokKindOrSet string

func (numberLit) Type() valueType       { return typeScalar }
func (stringLit) Type() valueType       { return typeString }
func (*vectorSelector) Type() valueType { return typeVector }
func (*matrixSelector) Type() valueType { return typeMatrix }
func (c *call) Type() valueType         { return c.fn.ret }
func (*aggregateExpr) Type() valueType  { return typeVector }
func (p *parenExpr) Type() valueType    { return p.expr.Type() }
func (u *unaryExpr) Type() valueType    { return u.expr.Type() }
func (b *binaryExpr) Type() valueType {
	if b.lhs.Type() == typeScalar && b.rhs.Type() == typeScalar {
		return typeScalar
	}
	return typeVector
}

func (n numberLit) String() string { return formatFloat(n.val) }
func (s stringLit) String() string { return strconv.Quote(s.val) }

func (v *vectorSelector) String() string {
	var ms []string
	for _, m := range v.matchers {
		if m.name == nameLabel && m.typ == matchEqual && v.name != "" {
			continue
		}
		ms = append(ms, m.String())
	}
	s := v.name
	if len(ms) > 0 || s == "" {
		s += "{" + strings.Join(ms, ", ") + "}"
	}
	if v.offset != 0 {
		s += " offset " + formatDuration(v.offset)
	}
	return s
}

func (m *matrixSelector) String() string {
	vs := *m.vs
	vs.offset = 0
	s := vs.String() + "[" + formatDuration(m.rng) + "]"
	if m.vs.offset != 0 {
		s += " offset " + formatDuration(m.vs.offset)
	}
	return s
}

func (c *call) String() string {
	args := make([]string, len(c.args))
	for i, a := range c.args {
		args[i] = a.String()
	}
	return c.fn.name + "(" + strings.Join(args, ", ") + ")"
}

func (a *aggregateExpr) String() string {
	s := a.op
	if a.hasGroup {
		kw := "by"
		if a.without {
			kw = "without"
		}
		s += " " + kw + " (" + strings.Join(a.grouping, ", ") + ")"
	}
	s += " ("
	if a.param != nil {
		s += a.param.String() + ", "
	}
	return s + a.expr.String() + ")"
}

func (b *binaryExpr) String() string {
	s := b.lhs.String() + " " + string(b.op)
	if b.returnBool {
		s += " bool"
	}
	if b.matching != nil {
		kw := "ignoring"
		if b.matching.on {
			kw = "on"
		}
		s += " " + kw + " (" + strings.Join(b.matching.labels, ", ") + ")"
	}
	return s + " " + b.rhs.String()
}

func (p *parenExpr) String() string { return "(" + p.expr.String() + ")" }

func (u *unaryExpr) String() string {
	if u.neg {
		return "-" + u.expr.String()
	}
	return "+" + u.expr.String()
}

func formatDuration(ms int64) string {
	if ms == 0 {
		return "0s"
	}
	var b strings.Builder
	units := []struct {
		n    int64
		name string
	}{{365 * 86400000, "y"}, {7 * 86400000, "w"}, {86400000, "d"}, {3600000, "h"}, {60000, "m"}, {1000, "s"}, {1, "ms"}}
	if ms < 0 {
		b.WriteByte('-')
		ms = -ms
	}
	for _, u := range units {
		if ms >= u.n {
			fmt.Fprintf(&b, "%d%s", ms/u.n, u.name)
			ms %= u.n
		}
	}
	return b.String()
}
