package promapi

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

type tokKind int

const (
	tEOF tokKind = iota
	tIdent
	tNumber
	tDuration
	tString
	tLBrace
	tRBrace
	tLParen
	tRParen
	tLBracket
	tRBracket
	tComma
	tColon
	tAt
	// operators
	tAssign // = (label matcher)
	tNeq
	tRegex
	tNRegex
	tAdd
	tSub
	tMul
	tDiv
	tMod
	tPow
	tEql
	tLss
	tGtr
	tLte
	tGte
)

var tokNames = map[tokKind]string{
	tEOF: "end of input", tIdent: "identifier", tNumber: "number", tDuration: "duration", tString: "string",
	tLBrace: "{", tRBrace: "}", tLParen: "(", tRParen: ")", tLBracket: "[", tRBracket: "]", tComma: ",",
	tColon: ":", tAt: "@", tAssign: "=", tNeq: "!=", tRegex: "=~", tNRegex: "!~", tAdd: "+", tSub: "-",
	tMul: "*", tDiv: "/", tMod: "%", tPow: "^", tEql: "==", tLss: "<", tGtr: ">", tLte: "<=", tGte: ">=",
}

func (k tokKind) String() string { return tokNames[k] }

type token struct {
	kind tokKind
	val  string // identifier, raw number/duration text, unquoted string
	pos  int
}

// lex splits a PromQL expression into tokens.
func lex(in string) ([]token, error) {
	var out []token
	i := 0
	for i < len(in) {
		c := in[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			continue
		case c == '#':
			for i < len(in) && in[i] != '\n' {
				i++
			}
			continue
		case isIdentStart(c):
			j := i + 1
			for j < len(in) && isIdentChar(in[j]) {
				j++
			}
			out = append(out, token{tIdent, in[i:j], i})
			i = j
			continue
		case isDigit(c) || (c == '.' && i+1 < len(in) && isDigit(in[i+1])):
			t, n, err := lexNumber(in, i)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
			i = n
			continue
		case c == '"' || c == '\'' || c == '`':
			s, n, err := lexString(in, i)
			if err != nil {
				return nil, err
			}
			out = append(out, token{tString, s, i})
			i = n
			continue
		}
		two := ""
		if i+1 < len(in) {
			two = in[i : i+2]
		}
		var k tokKind
		w := 2
		switch two {
		case "!=":
			k = tNeq
		case "=~":
			k = tRegex
		case "!~":
			k = tNRegex
		case "==":
			k = tEql
		case "<=":
			k = tLte
		case ">=":
			k = tGte
		default:
			w = 1
			switch c {
			case '{':
				k = tLBrace
			case '}':
				k = tRBrace
			case '(':
				k = tLParen
			case ')':
				k = tRParen
			case '[':
				k = tLBracket
			case ']':
				k = tRBracket
			case ',':
				k = tComma
			case ':':
				k = tColon
			case '@':
				k = tAt
			case '=':
				k = tAssign
			case '+':
				k = tAdd
			case '-':
				k = tSub
			case '*':
				k = tMul
			case '/':
				k = tDiv
			case '%':
				k = tMod
			case '^':
				k = tPow
			case '<':
				k = tLss
			case '>':
				k = tGtr
			default:
				r, _ := utf8.DecodeRuneInString(in[i:])
				return nil, fmt.Errorf("unexpected character %q at position %d", r, i)
			}
		}
		out = append(out, token{k, in[i : i+w], i})
		i += w
	}
	out = append(out, token{tEOF, "", len(in)})
	return out, nil
}

func isIdentStart(c byte) bool {
	return c == '_' || c == ':' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
func isIdentChar(c byte) bool { return isIdentStart(c) || isDigit(c) }
func isDigit(c byte) bool     { return c >= '0' && c <= '9' }

// lexNumber reads a number (1, 1.5, 1e3, 0x1f) or a duration (5m, 1h30m, 250ms).
func lexNumber(in string, i int) (token, int, error) {
	j := i
	if strings.HasPrefix(in[i:], "0x") || strings.HasPrefix(in[i:], "0X") {
		j += 2
		for j < len(in) && strings.IndexByte("0123456789abcdefABCDEF", in[j]) >= 0 {
			j++
		}
		return token{tNumber, in[i:j], i}, j, nil
	}
	for j < len(in) && isDigit(in[j]) {
		j++
	}
	// A duration: digits followed by a unit, possibly repeated (1h30m).
	if j < len(in) && strings.IndexByte("smhdwy", in[j]) >= 0 {
		k := i
		for k < len(in) && isDigit(in[k]) {
			for k < len(in) && isDigit(in[k]) {
				k++
			}
			switch {
			case strings.HasPrefix(in[k:], "ms"):
				k += 2
			case k < len(in) && strings.IndexByte("smhdwy", in[k]) >= 0:
				k++
			default:
				return token{}, 0, fmt.Errorf("bad duration at position %d", i)
			}
		}
		if k < len(in) && isIdentChar(in[k]) && in[k] != ':' {
			return token{}, 0, fmt.Errorf("bad duration %q at position %d", in[i:k+1], i)
		}
		return token{tDuration, in[i:k], i}, k, nil
	}
	if j < len(in) && in[j] == '.' {
		j++
		for j < len(in) && isDigit(in[j]) {
			j++
		}
	}
	if j < len(in) && (in[j] == 'e' || in[j] == 'E') {
		k := j + 1
		if k < len(in) && (in[k] == '+' || in[k] == '-') {
			k++
		}
		if k < len(in) && isDigit(in[k]) {
			for k < len(in) && isDigit(in[k]) {
				k++
			}
			j = k
		}
	}
	if j < len(in) && isIdentChar(in[j]) {
		return token{}, 0, fmt.Errorf("bad number at position %d", i)
	}
	return token{tNumber, in[i:j], i}, j, nil
}

func lexString(in string, i int) (string, int, error) {
	q := in[i]
	if q == '`' {
		end := strings.IndexByte(in[i+1:], '`')
		if end < 0 {
			return "", 0, fmt.Errorf("unterminated raw string at position %d", i)
		}
		return in[i+1 : i+1+end], i + end + 2, nil
	}
	j := i + 1
	for j < len(in) {
		switch in[j] {
		case '\\':
			j += 2
			continue
		case '\n':
			return "", 0, fmt.Errorf("unterminated string at position %d", i)
		case q:
			raw := in[i : j+1]
			if q == '\'' {
				// strconv.Unquote only takes single-quoted runes; convert.
				raw = `"` + strings.ReplaceAll(strings.ReplaceAll(raw[1:len(raw)-1], `\'`, `'`), `"`, `\"`) + `"`
			}
			s, err := strconv.Unquote(raw)
			if err != nil {
				return "", 0, fmt.Errorf("invalid string at position %d: %w", i, err)
			}
			return s, j + 1, nil
		}
		j++
	}
	return "", 0, fmt.Errorf("unterminated string at position %d", i)
}

// parseDuration parses a PromQL duration such as 5m, 1h30m or 250ms.
func parseDuration(s string) (int64, error) {
	var total int64
	i := 0
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	for i < len(s) {
		j := i
		for j < len(s) && isDigit(s[j]) {
			j++
		}
		if j == i {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		n, err := strconv.ParseInt(s[i:j], 10, 64)
		if err != nil || n > 1e12 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		var unit int64
		switch {
		case strings.HasPrefix(s[j:], "ms"):
			unit, j = 1, j+2
		case j < len(s):
			switch s[j] {
			case 's':
				unit = 1000
			case 'm':
				unit = 60 * 1000
			case 'h':
				unit = 3600 * 1000
			case 'd':
				unit = 24 * 3600 * 1000
			case 'w':
				unit = 7 * 24 * 3600 * 1000
			case 'y':
				unit = 365 * 24 * 3600 * 1000
			default:
				return 0, fmt.Errorf("bad duration unit in %q", s)
			}
			j++
		default:
			return 0, fmt.Errorf("duration %q needs a unit", s)
		}
		total += n * unit
		i = j
	}
	return total, nil
}
