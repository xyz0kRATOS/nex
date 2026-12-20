package promapi

import (
	"math"
	"strings"
	"testing"
)

// paren renders an expression with every binary/unary node parenthesized,
// so tests can check how it was grouped.
func paren(e expr) string {
	switch x := e.(type) {
	case *binaryExpr:
		mod := ""
		if x.returnBool {
			mod = " bool"
		}
		if x.matching != nil {
			kw := "ignoring"
			if x.matching.on {
				kw = "on"
			}
			mod += " " + kw + "(" + strings.Join(x.matching.labels, ",") + ")"
		}
		return "(" + paren(x.lhs) + " " + string(x.op) + mod + " " + paren(x.rhs) + ")"
	case *unaryExpr:
		return "(-" + paren(x.expr) + ")"
	case *parenExpr:
		return paren(x.expr)
	case *call:
		args := make([]string, len(x.args))
		for i, a := range x.args {
			args[i] = paren(a)
		}
		return x.fn.name + "(" + strings.Join(args, ", ") + ")"
	case *aggregateExpr:
		s := x.op
		if x.hasGroup {
			if x.without {
				s += " without(" + strings.Join(x.grouping, ",") + ")"
			} else {
				s += " by(" + strings.Join(x.grouping, ",") + ")"
			}
		}
		if x.param != nil {
			return s + "(" + paren(x.param) + ", " + paren(x.expr) + ")"
		}
		return s + "(" + paren(x.expr) + ")"
	}
	return e.String()
}

func TestParsePrecedence(t *testing.T) {
	cases := map[string]string{
		"1 + 2 * 3":                  "(1 + (2 * 3))",
		"1 * 2 + 3":                  "((1 * 2) + 3)",
		"2 ^ 3 ^ 2":                  "(2 ^ (3 ^ 2))",
		"-2 ^ 2":                     "(-(2 ^ 2))",
		"a - b - c":                  "((a - b) - c)",
		"a + b > bool c * 2":         "((a + b) > bool (c * 2))",
		"a or b and c":               "(a or (b and c))",
		"a and b unless c":           "((a and b) unless c)",
		"(a + b) * c":                "((a + b) * c)",
		"a / on(x, y) b":             "(a / on(x,y) b)",
		"a == ignoring(i) b":         "(a == ignoring(i) b)",
		"sum by (job) (rate(x[5m]))": "sum by(job)(rate(x[5m]))",
		"sum(rate(x[5m])) by (job)":  "sum by(job)(rate(x[5m]))",
		"topk(3, x)":                 "topk(3, x)",
		"-x * 2":                     "((-x) * 2)",
		"x offset 5m":                "x offset 5m",
		"rate(x[5m] offset 1h)":      "rate(x[5m] offset 1h)",
		`{"http.server.duration"}`:   `http.server.duration`,
		"histogram_quantile(0.9, sum by (le) (rate(h_bucket[5m])))": "histogram_quantile(0.9, sum by(le)(rate(h_bucket[5m])))",
	}
	for in, want := range cases {
		e, err := parseQuery(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		got := paren(e)
		if in == `{"http.server.duration"}` {
			got = e.(*vectorSelector).matchers[0].value
		}
		if got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestParseLiterals(t *testing.T) {
	e, err := parseQuery("-1.5e3")
	if err != nil || e.(numberLit).val != -1500 {
		t.Fatalf("got %v %v", e, err)
	}
	e, _ = parseQuery("0x10")
	if e.(numberLit).val != 16 {
		t.Fatal("hex")
	}
	e, _ = parseQuery("Inf")
	if !math.IsInf(e.(numberLit).val, 1) {
		t.Fatal("inf")
	}
	e, _ = parseQuery(`x{a='it\'s', b=~"a|b", c!~` + "`x.*`" + `, d!=""} # comment`)
	vs := e.(*vectorSelector)
	if len(vs.matchers) != 5 || vs.matchers[1].value != "it's" || vs.matchers[3].value != "x.*" {
		t.Fatalf("matchers %v", vs.matchers)
	}
	if vs.matchers[2].matches("ab") || !vs.matchers[2].matches("a") {
		t.Fatal("regex must be anchored")
	}
	if vs.matchers[3].matches("xyz") || !vs.matchers[3].matches("y") {
		t.Fatal("negative regex")
	}
	d, err := parseDuration("1h30m")
	if err != nil || d != 90*60*1000 {
		t.Fatal(d, err)
	}
	if formatDuration(d) != "1h30m" {
		t.Fatal(formatDuration(d))
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"":                       "unexpected end of input",
		"sum(":                   "unexpected end",
		"x{a=}":                  "expected",
		"x{}":                    "", // fine: has a name
		`{a=""}`:                 "non-empty matcher",
		`{a=~".*"}`:              "non-empty matcher",
		"rate(x)":                "expected type range vector",
		"rate(x[5m:1m])":         "subqueries are not supported",
		"x @ 100":                "@ modifier",
		"label_replace(x, 'a')":  "unsupported function",
		"count_values('v', x)":   "not supported",
		"a / on(x) group_left b": "group_left",
		"1 > 2":                  "bool",
		"x + bool y":             "bool modifier can only be used on comparison",
		"x[5m] + 1":              "range vector",
		"x{a=~\"(\"}":            "invalid regex",
		"sum(x, y)":              "wrong number of arguments",
		"topk(x)":                "wrong number of arguments",
		"rate(x[5m], 1)":         "wrong number of arguments",
		"1 and 2":                "set operator",
		"(x)[5m]":                "only allowed on series selectors",
		"x offset 5m offset 1m":  "multiple times",
		"x[5]":                   "duration",
		"x $":                    "unexpected character",
		"foo{a=\"b\"":            "expected",
		strings.Repeat("(", 70) + "1" + strings.Repeat(")", 70): "nested too deeply",
	}
	for in, want := range cases {
		_, err := parseQuery(in)
		if want == "" {
			if err != nil {
				t.Errorf("%q: unexpected error %v", in, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want error containing %q", in, err, want)
		}
	}
	var many []string
	for range maxSelectors + 1 {
		many = append(many, "x")
	}
	if _, err := parseQuery(strings.Join(many, " + ")); err == nil || !strings.Contains(err.Error(), "too many selectors") {
		t.Errorf("selector limit: %v", err)
	}
	if _, err := parseQuery(`x{a=~"` + strings.Repeat("a", maxRegexLen+1) + `"}`); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("regex length limit: %v", err)
	}
	if _, err := parseSelector("rate(x[5m])"); err == nil {
		t.Error("parseSelector accepted a function")
	}
}

func TestStringRoundTrip(t *testing.T) {
	for _, q := range []string{
		`sum by (job) (rate(http_requests_total{code=~"5.."}[5m] offset 1h))`,
		`histogram_quantile(0.99, sum without (pod) (rate(x_bucket[5m])))`,
		`a > bool on (x) b`,
		`topk(5, -x)`,
		`clamp_min(x, 0) / ignoring (y) z`,
	} {
		e, err := parseQuery(q)
		if err != nil {
			t.Fatal(q, err)
		}
		e2, err := parseQuery(e.String())
		if err != nil {
			t.Fatalf("%s -> %s: %v", q, e.String(), err)
		}
		if e.String() != e2.String() {
			t.Errorf("not stable: %s vs %s", e.String(), e2.String())
		}
	}
}
