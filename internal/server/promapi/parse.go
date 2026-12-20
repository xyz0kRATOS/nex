package promapi

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	nameLabel = "__name__"
	// maxRegexLen bounds a regex matcher's pattern. RE2 matching is linear
	// in the input, so this plus the label value sizes bounds matching cost.
	maxRegexLen = 1024
	// maxDepth bounds expression nesting (parser recursion).
	maxDepth = 64
	// maxSelectors bounds the selectors in one query (each one reads storage).
	maxSelectors = 32
	// maxMatchers bounds the matchers in one selector.
	maxMatchers = 32
)

// supportedSyntax is appended to "unsupported" errors.
const supportedSyntax = "nex supports: selectors with =, !=, =~, !~ matchers, range selectors [5m], offset; " +
	"functions " + funcList + "; aggregations sum, avg, min, max, count, group, stddev, stdvar, topk, bottomk, quantile with by/without; " +
	"binary + - * / % ^, comparisons (with bool), and/or/unless with on/ignoring (one-to-one); parentheses"

var aggOps = []string{"sum", "avg", "min", "max", "count", "group", "stddev", "stdvar", "topk", "bottomk", "quantile"}

var unsupportedAggs = []string{"count_values", "limitk", "limit_ratio"}

type parser struct {
	toks      []token
	i         int
	depth     int
	selectors int
}

type parseError struct{ msg string }

func (e *parseError) Error() string { return e.msg }

func errf(format string, args ...any) error { return &parseError{fmt.Sprintf(format, args...)} }

// parseQuery parses a PromQL expression.
func parseQuery(q string) (expr, error) {
	toks, err := lex(q)
	if err != nil {
		return nil, &parseError{err.Error()}
	}
	p := &parser{toks: toks}
	e, err := p.expr(0)
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tEOF {
		return nil, errf("unexpected %s at position %d", describe(t), t.pos)
	}
	return e, nil
}

// parseSelector parses a series selector (match[] parameters).
func parseSelector(q string) (*vectorSelector, error) {
	e, err := parseQuery(q)
	if err != nil {
		return nil, err
	}
	vs, ok := e.(*vectorSelector)
	if !ok {
		return nil, errf("match[] must be a series selector such as up{job=\"x\"}")
	}
	return vs, nil
}

func describe(t token) string {
	switch t.kind {
	case tEOF:
		return "end of input"
	case tIdent, tNumber, tDuration:
		return strconv.Quote(t.val)
	case tString:
		return "string " + strconv.Quote(t.val)
	}
	return strconv.Quote(t.kind.String())
}

func (p *parser) peek() token { return p.toks[p.i] }
func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tEOF {
		p.i++
	}
	return t
}

func (p *parser) expect(k tokKind, ctx string) (token, error) {
	t := p.next()
	if t.kind != k {
		return t, errf("unexpected %s in %s, expected %q at position %d", describe(t), ctx, k.String(), t.pos)
	}
	return t, nil
}

// binary operator precedence; higher binds tighter.
func precedence(t token) (string, int) {
	switch t.kind {
	case tIdent:
		switch strings.ToLower(t.val) {
		case "or":
			return "or", 1
		case "and":
			return "and", 2
		case "unless":
			return "unless", 2
		case "atan2":
			return "atan2", 5
		}
	case tEql:
		return "==", 3
	case tNeq:
		return "!=", 3
	case tLss:
		return "<", 3
	case tGtr:
		return ">", 3
	case tLte:
		return "<=", 3
	case tGte:
		return ">=", 3
	case tAdd:
		return "+", 4
	case tSub:
		return "-", 4
	case tMul:
		return "*", 5
	case tDiv:
		return "/", 5
	case tMod:
		return "%", 5
	case tPow:
		return "^", 6
	}
	return "", 0
}

func isComparison(op string) bool {
	switch op {
	case "==", "!=", "<", ">", "<=", ">=":
		return true
	}
	return false
}

func isSetOp(op string) bool { return op == "and" || op == "or" || op == "unless" }

func (p *parser) expr(minPrec int) (expr, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxDepth {
		return nil, errf("expression nested too deeply (max %d)", maxDepth)
	}
	lhs, err := p.unary()
	if err != nil {
		return nil, err
	}
	for {
		op, prec := precedence(p.peek())
		if prec == 0 || prec < minPrec {
			return lhs, nil
		}
		if op == "atan2" {
			return nil, errf("atan2 is not supported; %s", supportedSyntax)
		}
		p.next()
		b := &binaryExpr{op: tokKindOrSet(op), lhs: lhs}
		if t := p.peek(); t.kind == tIdent && strings.EqualFold(t.val, "bool") {
			p.next()
			if !isComparison(op) {
				return nil, errf("bool modifier can only be used on comparison operators")
			}
			b.returnBool = true
		}
		if t := p.peek(); t.kind == tIdent && (strings.EqualFold(t.val, "on") || strings.EqualFold(t.val, "ignoring")) {
			p.next()
			labels, err := p.labelList()
			if err != nil {
				return nil, err
			}
			b.matching = &vectorMatching{on: strings.EqualFold(t.val, "on"), labels: labels}
			if t := p.peek(); t.kind == tIdent && (strings.EqualFold(t.val, "group_left") || strings.EqualFold(t.val, "group_right")) {
				return nil, errf("%s (many-to-one matching) is not supported; %s", t.val, supportedSyntax)
			}
		}
		next := prec + 1
		if op == "^" {
			next = prec // right-associative
		}
		rhs, err := p.expr(next)
		if err != nil {
			return nil, err
		}
		b.rhs = rhs
		if err := checkBinary(b); err != nil {
			return nil, err
		}
		lhs = b
	}
}

func checkBinary(b *binaryExpr) error {
	op := string(b.op)
	lt, rt := b.lhs.Type(), b.rhs.Type()
	for _, t := range []valueType{lt, rt} {
		if t != typeScalar && t != typeVector {
			return errf("binary expression must contain only scalar and instant vector types, got %s", t)
		}
	}
	if isSetOp(op) && (lt != typeVector || rt != typeVector) {
		return errf("set operator %q not allowed in binary scalar expression", op)
	}
	if isComparison(op) && lt == typeScalar && rt == typeScalar && !b.returnBool {
		return errf("comparisons between scalars must use the bool modifier")
	}
	if b.matching != nil && (lt != typeVector || rt != typeVector) {
		return errf("vector matching only allowed between instant vectors")
	}
	return nil
}

func (p *parser) unary() (expr, error) {
	t := p.peek()
	if t.kind == tSub || t.kind == tAdd {
		p.next()
		// Unary minus binds looser than ^ (-2^2 == -4) but tighter than *.
		e, err := p.expr(6)
		if err != nil {
			return nil, err
		}
		if e.Type() != typeScalar && e.Type() != typeVector {
			return nil, errf("unary expression only allowed on expressions of type scalar or instant vector, got %s", e.Type())
		}
		if t.kind == tAdd {
			return e, nil
		}
		if n, ok := e.(numberLit); ok {
			return numberLit{-n.val}, nil
		}
		return &unaryExpr{neg: true, expr: e}, nil
	}
	e, err := p.primary()
	if err != nil {
		return nil, err
	}
	return p.postfix(e)
}

func (p *parser) primary() (expr, error) {
	t := p.next()
	switch t.kind {
	case tNumber:
		v, err := parseNumber(t.val)
		if err != nil {
			return nil, errf("bad number %q at position %d", t.val, t.pos)
		}
		return numberLit{v}, nil
	case tDuration:
		return nil, errf("unexpected duration %q at position %d", t.val, t.pos)
	case tString:
		return stringLit{t.val}, nil
	case tLParen:
		e, err := p.expr(0)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tRParen, "parenthesized expression"); err != nil {
			return nil, err
		}
		return &parenExpr{e}, nil
	case tLBrace:
		p.i--
		return p.selector("")
	case tIdent:
		lower := strings.ToLower(t.val)
		switch lower {
		case "inf", "+inf":
			return numberLit{math.Inf(1)}, nil
		case "nan":
			return numberLit{math.NaN()}, nil
		}
		nt := p.peek()
		if slices.Contains(aggOps, lower) && (nt.kind == tLParen || (nt.kind == tIdent && (strings.EqualFold(nt.val, "by") || strings.EqualFold(nt.val, "without")))) {
			return p.aggregate(lower)
		}
		if slices.Contains(unsupportedAggs, lower) && nt.kind == tLParen {
			return nil, errf("aggregation %s is not supported; %s", lower, supportedSyntax)
		}
		if nt.kind == tLParen {
			return p.call(t)
		}
		return p.selector(t.val)
	}
	return nil, errf("unexpected %s at position %d", describe(t), t.pos)
}

func parseNumber(s string) (float64, error) {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		n, err := strconv.ParseUint(s[2:], 16, 64)
		return float64(n), err
	}
	return strconv.ParseFloat(s, 64)
}

func (p *parser) postfix(e expr) (expr, error) {
	for {
		t := p.peek()
		switch {
		case t.kind == tLBracket:
			p.next()
			d, err := p.expect(tDuration, "range selector")
			if err != nil {
				if d.kind == tNumber {
					return nil, errf("range must be a duration such as 5m, got %q", d.val)
				}
				return nil, err
			}
			if nt := p.peek(); nt.kind == tColon || (nt.kind == tIdent && strings.HasPrefix(nt.val, ":")) {
				return nil, errf("subqueries are not supported; %s", supportedSyntax)
			}
			if _, err := p.expect(tRBracket, "range selector"); err != nil {
				return nil, err
			}
			vs, ok := e.(*vectorSelector)
			if !ok {
				return nil, errf("ranges are only allowed on series selectors (subqueries are not supported)")
			}
			if vs.offset != 0 {
				return nil, errf("put offset after the range: x[5m] offset 1h")
			}
			rng, err := parseDuration(d.val)
			if err != nil || rng <= 0 {
				return nil, errf("bad range %q", d.val)
			}
			e = &matrixSelector{vs: vs, rng: rng}
		case t.kind == tIdent && strings.EqualFold(t.val, "offset"):
			p.next()
			neg := false
			if p.peek().kind == tSub {
				p.next()
				neg = true
			}
			d, err := p.expect(tDuration, "offset")
			if err != nil {
				return nil, err
			}
			off, err := parseDuration(d.val)
			if err != nil {
				return nil, errf("bad offset %q", d.val)
			}
			if neg {
				off = -off
			}
			switch x := e.(type) {
			case *vectorSelector:
				if x.offset != 0 {
					return nil, errf("offset may not be set multiple times")
				}
				x.offset = off
			case *matrixSelector:
				if x.vs.offset != 0 {
					return nil, errf("offset may not be set multiple times")
				}
				x.vs.offset = off
			default:
				return nil, errf("offset modifier must be preceded by a selector")
			}
		case t.kind == tAt:
			return nil, errf("the @ modifier is not supported; %s", supportedSyntax)
		default:
			return e, nil
		}
	}
}

func (p *parser) selector(name string) (expr, error) {
	p.selectors++
	if p.selectors > maxSelectors {
		return nil, errf("too many selectors in one query (max %d)", maxSelectors)
	}
	vs := &vectorSelector{name: name}
	if name != "" {
		vs.matchers = append(vs.matchers, &matcher{typ: matchEqual, name: nameLabel, value: name})
	}
	if p.peek().kind == tLBrace {
		p.next()
		for p.peek().kind != tRBrace {
			m, err := p.matcher()
			if err != nil {
				return nil, err
			}
			if m.name == nameLabel && name != "" && m.typ == matchEqual {
				return nil, errf("metric name given twice")
			}
			vs.matchers = append(vs.matchers, m)
			if len(vs.matchers) > maxMatchers {
				return nil, errf("too many matchers in one selector (max %d)", maxMatchers)
			}
			if p.peek().kind == tComma {
				p.next()
				continue
			}
			if p.peek().kind != tRBrace {
				t := p.peek()
				return nil, errf("unexpected %s in label matching, expected \",\" or \"}\" at position %d", describe(t), t.pos)
			}
		}
		p.next()
	}
	// As in Prometheus, a selector must not match every series.
	nonEmpty := false
	for _, m := range vs.matchers {
		if !m.matches("") {
			nonEmpty = true
			break
		}
	}
	if !nonEmpty {
		return nil, errf("vector selector must contain at least one non-empty matcher")
	}
	return vs, nil
}

func (p *parser) matcher() (*matcher, error) {
	t := p.next()
	var name string
	switch t.kind {
	case tIdent:
		name = t.val
	case tString:
		// {"my.metric"} is a metric name; {"my.label"="x"} a quoted label.
		if k := p.peek().kind; k == tComma || k == tRBrace {
			return &matcher{typ: matchEqual, name: nameLabel, value: t.val}, nil
		}
		name = t.val
	default:
		return nil, errf("unexpected %s in label matching, expected label name at position %d", describe(t), t.pos)
	}
	op := p.next()
	var typ matchType
	switch op.kind {
	case tAssign:
		typ = matchEqual
	case tNeq:
		typ = matchNotEqual
	case tRegex:
		typ = matchRegexp
	case tNRegex:
		typ = matchNotRegexp
	default:
		return nil, errf("unexpected %s in label matching, expected one of =, !=, =~, !~ at position %d", describe(op), op.pos)
	}
	v, err := p.expect(tString, "label matching")
	if err != nil {
		return nil, err
	}
	return newMatcher(typ, name, v.val)
}

func newMatcher(typ matchType, name, value string) (*matcher, error) {
	m := &matcher{typ: typ, name: name, value: value}
	if typ == matchRegexp || typ == matchNotRegexp {
		if len(value) > maxRegexLen {
			return nil, errf("regex for %s is too long (max %d bytes)", name, maxRegexLen)
		}
		re, err := regexp.Compile("^(?s:" + value + ")$")
		if err != nil {
			return nil, errf("invalid regex for %s: %v", name, err)
		}
		m.re = re
	}
	return m, nil
}

func (p *parser) labelList() ([]string, error) {
	if _, err := p.expect(tLParen, "grouping"); err != nil {
		return nil, err
	}
	out := []string{}
	for p.peek().kind != tRParen {
		t := p.next()
		if t.kind != tIdent && t.kind != tString {
			return nil, errf("unexpected %s in grouping, expected label at position %d", describe(t), t.pos)
		}
		out = append(out, t.val)
		if p.peek().kind == tComma {
			p.next()
		} else if p.peek().kind != tRParen {
			t := p.peek()
			return nil, errf("unexpected %s in grouping at position %d", describe(t), t.pos)
		}
	}
	p.next()
	return out, nil
}

func (p *parser) aggregate(op string) (expr, error) {
	a := &aggregateExpr{op: op}
	grouping := func() error {
		t := p.peek()
		if t.kind == tIdent && (strings.EqualFold(t.val, "by") || strings.EqualFold(t.val, "without")) {
			if a.hasGroup {
				return errf("grouping given twice in %s", op)
			}
			p.next()
			l, err := p.labelList()
			if err != nil {
				return err
			}
			a.grouping, a.without, a.hasGroup = l, strings.EqualFold(t.val, "without"), true
		}
		return nil
	}
	if err := grouping(); err != nil {
		return nil, err
	}
	if _, err := p.expect(tLParen, op); err != nil {
		return nil, err
	}
	var args []expr
	for p.peek().kind != tRParen {
		e, err := p.expr(0)
		if err != nil {
			return nil, err
		}
		args = append(args, e)
		if p.peek().kind == tComma {
			p.next()
		} else if p.peek().kind != tRParen {
			t := p.peek()
			return nil, errf("unexpected %s in aggregation at position %d", describe(t), t.pos)
		}
	}
	p.next()
	if err := grouping(); err != nil {
		return nil, err
	}
	withParam := op == "topk" || op == "bottomk" || op == "quantile"
	want := 1
	if withParam {
		want = 2
	}
	if len(args) != want {
		return nil, errf("wrong number of arguments for aggregate expression %s: got %d, want %d", op, len(args), want)
	}
	if withParam {
		if args[0].Type() != typeScalar {
			return nil, errf("expected scalar parameter for %s, got %s", op, args[0].Type())
		}
		a.param = args[0]
	}
	a.expr = args[len(args)-1]
	if a.expr.Type() != typeVector {
		return nil, errf("expected instant vector in aggregation %s, got %s", op, a.expr.Type())
	}
	return a, nil
}

func (p *parser) call(name token) (expr, error) {
	fn, ok := functions[name.val]
	if !ok {
		return nil, errf("unknown or unsupported function %q; %s", name.val, supportedSyntax)
	}
	p.next() // (
	var args []expr
	for p.peek().kind != tRParen {
		e, err := p.expr(0)
		if err != nil {
			return nil, err
		}
		args = append(args, e)
		if p.peek().kind == tComma {
			p.next()
		} else if p.peek().kind != tRParen {
			t := p.peek()
			return nil, errf("unexpected %s in call to %s at position %d", describe(t), fn.name, t.pos)
		}
	}
	p.next()
	minArgs := len(fn.args) - fn.optional
	if len(args) < minArgs || len(args) > len(fn.args) {
		return nil, errf("wrong number of arguments for %s(): got %d", fn.name, len(args))
	}
	for i, a := range args {
		if a.Type() != fn.args[i] {
			return nil, errf("expected type %s in call to %s(), got %s", fn.args[i], fn.name, a.Type())
		}
	}
	return &call{fn: fn, args: args}, nil
}
