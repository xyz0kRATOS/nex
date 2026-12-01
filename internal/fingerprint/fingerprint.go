// Package fingerprint groups log messages that differ only in variable parts
// (ids, numbers, addresses, quoted values) under one signature, so
// "user 42 not found" and "user 97 not found" count as the same error.
package fingerprint

import (
	"hash/fnv"
	"regexp"
	"strings"
)

// Placeholder replaces every masked token.
const Placeholder = "<*>"

// MaxTemplate bounds the template length that is hashed and stored.
const MaxTemplate = 240

// Masks are applied in order; earlier, more specific patterns win.
var masks = []*regexp.Regexp{
	// Timestamps first, so their digits aren't masked piecemeal.
	regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`),
	regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:[.,]\d+)?\b`),
	// UUIDs and long hex ids (trace ids, hashes, pointers).
	regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`),
	regexp.MustCompile(`(?i)\b0x[0-9a-f]+\b`),
	regexp.MustCompile(`(?i)\b[0-9a-f]*[0-9][0-9a-f]*[a-f][0-9a-f]*\b|\b[0-9a-f]*[a-f][0-9a-f]*[0-9][0-9a-f]*\b`),
	// Emails, URLs' query strings, IPs with optional port.
	regexp.MustCompile(`\b[\w.+-]+@[\w-]+\.[\w.-]+\b`),
	regexp.MustCompile(`\?[^\s"']*`),
	regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`),
	// Quoted values.
	regexp.MustCompile(`"[^"]*"|'[^']*'`),
	// Numbers, including decimals, units and signs ("12ms", "-3", "4.5").
	regexp.MustCompile(`[-+]?\b\d+(?:\.\d+)?(?:[a-zA-Z%]{1,3})?\b`),
}

var (
	spaces  = regexp.MustCompile(`\s+`)
	repeats = regexp.MustCompile(`(?:<\*>[\s,:=/.-]*){2,}`)
)

// Template returns the masked first line of msg.
func Template(msg string) string {
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	if len(msg) > 4*MaxTemplate {
		msg = msg[:4*MaxTemplate]
	}
	for _, re := range masks {
		msg = re.ReplaceAllString(msg, Placeholder)
	}
	msg = repeats.ReplaceAllString(msg, Placeholder+" ")
	msg = strings.TrimSpace(spaces.ReplaceAllString(msg, " "))
	if len(msg) > MaxTemplate {
		msg = msg[:MaxTemplate]
	}
	return msg
}

// Of returns the template of msg and its 63-bit hash (never 0).
func Of(msg string) (string, int64) {
	t := Template(msg)
	return t, Hash(t)
}

// Hash hashes a template.
func Hash(template string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(template))
	v := int64(h.Sum64() >> 1)
	if v == 0 {
		v = 1
	}
	return v
}
