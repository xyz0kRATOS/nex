package redact

import (
	"regexp"
	"strings"
)

var (
	passwordKeys = []string{"password", "passwd", "passphrase", "pwd", "secret", "client_secret"}
	awsKeys      = []string{"aws_secret_access_key", "secret_access_key", "aws_session_token"}
	tokenKeys    = []string{
		"token", "access_token", "refresh_token", "id_token", "auth_token", "api_key", "apikey",
		"api-key", "x-api-key", "session_id", "sessionid", "private_token", "x-auth-token",
	}
)

// keyedRule masks the value in key=value, key: value and "key": "value"
// forms. The key must end the token before the separator and not be preceded
// by a letter or digit ("bypass=" is not "pass=", "db_password=" is
// "password="); matching is case-insensitive and quoted values keep their
// quotes. It is a hand-written scanner rather than a regex: it runs on every
// line with a ':' or '=', so it has to be cheap.
func keyedRule(name string, keys []string) rule {
	return rule{
		name:  name,
		hint:  func(s string) bool { return strings.IndexByte(s, '=') >= 0 || strings.IndexByte(s, ':') >= 0 },
		apply: func(s string) string { return redactKeyed(s, keys, tag(name)) },
	}
}

func redactKeyed(s string, keys []string, repl string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != '=' && c != ':' {
			continue
		}
		if !keyBefore(s, i, keys) {
			continue
		}
		// Value: skip up to 3 spaces, then a quoted string or a bare token.
		j := i + 1
		for n := 0; n < 3 && j < len(s) && s[j] == ' '; n++ {
			j++
		}
		if j >= len(s) {
			break
		}
		vs, ve := j, j
		if q := s[j]; q == '"' || q == '\'' {
			k := strings.IndexByte(s[j+1:], q)
			if k < 0 {
				continue
			}
			vs, ve = j+1, j+1+k
		} else {
			for ve < len(s) && !valueEnd(s[ve]) {
				ve++
			}
		}
		if ve == vs || strings.HasPrefix(s[vs:ve], "[REDACTED") {
			continue // empty, or already redacted (keeps redaction idempotent)
		}
		b.WriteString(s[last:vs])
		b.WriteString(repl)
		last = ve
		i = ve - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// keyBefore reports whether s[:sep] ends with one of keys, optionally
// followed by a quote and up to 3 spaces.
func keyBefore(s string, sep int, keys []string) bool {
	e := sep
	for n := 0; n < 3 && e > 0 && s[e-1] == ' '; n++ {
		e--
	}
	if e > 0 && (s[e-1] == '"' || s[e-1] == '\'') {
		e--
	}
	for _, k := range keys {
		st := e - len(k)
		if st < 0 || (st > 0 && isAlnum(s[st-1])) {
			continue
		}
		if equalFold(s[st:e], k) {
			return true
		}
	}
	return false
}

func valueEnd(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '"', '\'', '&', ',', ';', '}', ']':
		return true
	}
	return false
}

func equalFold(s, lowerKey string) bool {
	for i := 0; i < len(s); i++ {
		if lower(s[i]) != lowerKey[i] {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool { return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// urlCredsRule masks the password in scheme://user:password@host.
func urlCredsRule() rule {
	re := regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.\-]{0,20}://[^/\s:@]{1,256}:([^/\s@]{1,256})@`)
	return rule{
		name:  "password",
		hint:  func(s string) bool { return strings.Contains(s, "://") && strings.IndexByte(s, '@') >= 0 },
		apply: func(s string) string { return replaceGroup(re, s, 1, func(string) string { return tag("password") }) },
	}
}

// authHeaderRule masks the credential after Bearer/Basic/Token schemes.
func authHeaderRule() rule {
	re := regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+([A-Za-z0-9\-._~+/]{8,}=*)`)
	return rule{
		name: "token",
		hint: func(s string) bool { return containsAnyFold(s, []string{"bearer", "basic"}) },
		apply: func(s string) string {
			return replaceGroup(re, s, 1, func(string) string { return tag("token") })
		},
	}
}

func jwtRule() rule {
	re := regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{4,}\.eyJ[A-Za-z0-9_\-]{4,}\.[A-Za-z0-9_\-]*`)
	return rule{
		name:  "jwt",
		hint:  func(s string) bool { return strings.Contains(s, "eyJ") },
		apply: func(s string) string { return re.ReplaceAllLiteralString(s, tag("jwt")) },
	}
}

var apiKeyPrefixes = []string{
	"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-", "xox", "sk_live_", "sk_test_",
	"rk_live_", "rk_test_", "AIza", "sk-", "npm_", "SG.", "hf_",
}

func apiKeyRule() rule {
	re := regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,255}|github_pat_[A-Za-z0-9_]{22,255}|glpat-[A-Za-z0-9_\-]{20,}|` +
		`xox[abposr]-[A-Za-z0-9\-]{10,}|[sr]k_(?:live|test)_[A-Za-z0-9]{16,}|AIza[0-9A-Za-z_\-]{35}|` +
		`sk-(?:proj-|ant-)?[A-Za-z0-9_\-]{20,}|npm_[A-Za-z0-9]{36}|SG\.[A-Za-z0-9_\-]{16,}\.[A-Za-z0-9_\-]{16,}|hf_[A-Za-z0-9]{30,})`)
	return rule{
		name: "api_key",
		hint: func(s string) bool {
			for _, p := range apiKeyPrefixes {
				if strings.Contains(s, p) {
					return true
				}
			}
			return false
		},
		apply: func(s string) string { return re.ReplaceAllLiteralString(s, tag("api_key")) },
	}
}

func awsKeyIDRule() rule {
	re := regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|ANPA|ANVA|AIPA)[0-9A-Z]{16}\b`)
	return rule{
		name: "aws_key",
		hint: func(s string) bool {
			return strings.Contains(s, "AKIA") || strings.Contains(s, "ASIA") || strings.Contains(s, "AGPA") ||
				strings.Contains(s, "AIDA") || strings.Contains(s, "AROA") || strings.Contains(s, "ANPA") ||
				strings.Contains(s, "ANVA") || strings.Contains(s, "AIPA")
		},
		apply: func(s string) string { return re.ReplaceAllLiteralString(s, tag("aws_key")) },
	}
}

func emailRule() rule {
	return rule{
		name:  "email",
		hint:  func(s string) bool { return strings.IndexByte(s, '@') >= 0 },
		apply: redactEmails,
	}
}

func isLocalChar(c byte) bool {
	return isAlnum(c) || c == '.' || c == '_' || c == '%' || c == '+' || c == '-'
}

func isDomainChar(c byte) bool { return isAlnum(c) || c == '.' || c == '-' }

// redactEmails replaces local@domain.tld addresses.
func redactEmails(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '@' {
			continue
		}
		st := i
		for st > last && i-st < 64 && isLocalChar(s[st-1]) {
			st--
		}
		e := i + 1
		for e < len(s) && isDomainChar(s[e]) {
			e++
		}
		for e > i+1 && (s[e-1] == '.' || s[e-1] == '-') {
			e--
		}
		dot := strings.LastIndexByte(s[i+1:e], '.')
		if st == i || dot <= 0 {
			continue
		}
		tld := s[i+1+dot+1 : e]
		if len(tld) < 2 || !allLetters(tld) {
			continue
		}
		b.WriteString(s[last:st])
		b.WriteString(tag("email"))
		last = e
		i = e - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func allLetters(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func ipv4Rule() rule {
	return rule{
		name:  "ipv4",
		hint:  func(s string) bool { return strings.Count(s, ".") >= 3 },
		apply: redactIPv4,
	}
}

// redactIPv4 replaces dotted-quad addresses that are not part of a longer
// dotted number (version strings such as 1.2.3.4.5 are left alone).
func redactIPv4(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) || (i > 0 && (isWord(s[i-1]) || s[i-1] == '.')) {
			continue
		}
		e, ok := i, true
		for part := range 4 {
			if part > 0 {
				if e >= len(s) || s[e] != '.' {
					ok = false
					break
				}
				e++
			}
			st, v := e, 0
			for e < len(s) && isDigit(s[e]) && e-st < 3 {
				v = v*10 + int(s[e]-'0')
				e++
			}
			if e == st || v > 255 || (e-st > 1 && s[st] == '0') {
				ok = false
				break
			}
		}
		if !ok || (e < len(s) && (isWord(s[e]) || (s[e] == '.' && e+1 < len(s) && isDigit(s[e+1])))) {
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(tag("ipv4"))
		last = e
		i = e - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// replaceGroup replaces capture group g of every match of re in s with f(group).
func replaceGroup(re *regexp.Regexp, s string, g int, f func(string) string) string {
	idx := re.FindAllStringSubmatchIndex(s, -1)
	if idx == nil {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, m := range idx {
		start, end := m[2*g], m[2*g+1]
		if start < 0 {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(f(s[start:end]))
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// containsAnyFold reports whether s contains any of subs (ASCII, case-
// insensitive; subs must be lower case) without allocating.
func containsAnyFold(s string, subs []string) bool {
	for _, sub := range subs {
		if indexFold(s, sub) >= 0 {
			return true
		}
	}
	return false
}

func indexFold(s, sub string) int {
	n := len(sub)
	if n == 0 {
		return 0
	}
	lo, up := sub[0], sub[0]
	if lo >= 'a' && lo <= 'z' {
		up = lo - 'a' + 'A'
	}
	for i := 0; i+n <= len(s); {
		// Jump to the next occurrence of the first byte in either case.
		k := strings.IndexByte(s[i:], lo)
		if up != lo {
			if ku := strings.IndexByte(s[i:], up); ku >= 0 && (k < 0 || ku < k) {
				k = ku
			}
		}
		if k < 0 {
			return -1
		}
		i += k
		if i+n > len(s) {
			return -1
		}
		if equalFold(s[i:i+n], sub) {
			return i
		}
		i++
	}
	return -1
}

func lower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// ------------------------------------------------------------ card numbers ---

// hasDigitRun is the prefilter for card numbers: at least 13 digits in total.
func hasDigitRun(s string) bool {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			n++
			if n >= 13 {
				return true
			}
		}
	}
	return false
}

// redactCards replaces 13-19 digit numbers (optionally grouped with single
// spaces or dashes) that start with an issuer digit (2-6), pass the Luhn check
// and are not part of a longer alphanumeric token.
func redactCards(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); {
		if !isDigit(s[i]) || (i > 0 && isWord(s[i-1])) {
			i++
			continue
		}
		// Scan a candidate: digits with single ' ' or '-' separators.
		j, digits, end := i, 0, i
		var buf [19]byte
		for j < len(s) {
			c := s[j]
			if isDigit(c) {
				if digits == 19 {
					digits++ // too long
					break
				}
				buf[digits] = c
				digits++
				j++
				end = j
				continue
			}
			if (c == ' ' || c == '-') && j+1 < len(s) && isDigit(s[j+1]) {
				j++
				continue
			}
			break
		}
		// Issuer prefixes start with 2-6; this also spares epoch-millisecond
		// and nanosecond timestamps, which start with 1.
		if digits >= 13 && digits <= 19 && buf[0] >= '2' && buf[0] <= '6' &&
			(end >= len(s) || !isWord(s[end])) && luhn(buf[:digits]) {
			b.WriteString(s[last:i])
			b.WriteString(tag("card"))
			last = end
		}
		// Skip past this run of digits either way.
		i = max(end, i+1)
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWord(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

// luhn reports whether the digit string passes the Luhn checksum.
func luhn(d []byte) bool {
	sum, double := 0, false
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if double {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		double = !double
	}
	return sum%10 == 0
}
