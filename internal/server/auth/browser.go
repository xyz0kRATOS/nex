package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Browser tokens (nexb_…) are embedded in public web pages by the RUM
// script, so they are treated as public identifiers rather than secrets:
// they can only send browser monitoring data to /v1/rum, their data is
// always recorded under the service fixed at creation (a page can't claim
// to be a backend service), and they may be limited to a list of page
// origins.

// MaxBrowserOrigins bounds the allowed origins of one token.
const MaxBrowserOrigins = 32

// BrowserToken is a verified browser token's settings.
type BrowserToken struct {
	ID      int64
	Service string
	// Origins that may use the token (scheme://host[:port]); empty allows any.
	// A host starting with "*." matches its subdomains.
	Origins []string
}

type browserCached struct {
	service string
	origins []string
	expires time.Time
}

// CreateBrowserToken creates a browser token recording data as service,
// usable from the given page origins (none = any origin).
func (a *Auth) CreateBrowserToken(ctx context.Context, name, service string, origins []string) (string, Token, error) {
	service = strings.TrimSpace(service)
	if err := ValidBrowserService(service); err != nil {
		return "", Token{}, err
	}
	norm, err := NormalizeOrigins(origins)
	if err != nil {
		return "", Token{}, err
	}
	secret, t, err := a.CreateToken(ctx, name, KindBrowser)
	if err != nil {
		return "", Token{}, err
	}
	js := ""
	if len(norm) > 0 {
		b, _ := json.Marshal(norm)
		js = string(b)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE api_tokens SET allowed_origins = ?, browser_service = ? WHERE id = ?`, js, service, t.ID); err != nil {
		_ = a.RevokeToken(ctx, strconv.FormatInt(t.ID, 10))
		return "", Token{}, err
	}
	return secret, t, nil
}

// VerifyBrowserToken checks a browser token and returns its settings.
func (a *Auth) VerifyBrowserToken(ctx context.Context, secret string) (BrowserToken, error) {
	id, _, err := a.VerifyToken(ctx, secret, KindBrowser)
	if err != nil {
		return BrowserToken{}, err
	}
	now := time.Now()
	a.mu.Lock()
	c, ok := a.browser[id]
	a.mu.Unlock()
	if !ok || now.After(c.expires) {
		var origins string
		if err := a.db.QueryRowContext(ctx, `SELECT allowed_origins, browser_service FROM api_tokens WHERE id = ?`, id).
			Scan(&origins, &c.service); err != nil {
			return BrowserToken{}, err
		}
		c.origins = nil
		if origins != "" {
			if err := json.Unmarshal([]byte(origins), &c.origins); err != nil {
				return BrowserToken{}, fmt.Errorf("token %d allowed_origins: %w", id, err)
			}
		}
		c.expires = now.Add(a.CacheTTL)
		a.mu.Lock()
		if a.browser == nil {
			a.browser = map[int64]browserCached{}
		}
		a.browser[id] = c
		a.mu.Unlock()
	}
	if c.service == "" {
		return BrowserToken{}, ErrInvalid // created without a service (not via CreateBrowserToken)
	}
	return BrowserToken{ID: id, Service: c.service, Origins: c.origins}, nil
}

// OriginAllowed reports whether a request Origin header may use the token.
func (t BrowserToken) OriginAllowed(origin string) bool {
	if len(t.Origins) == 0 {
		return true
	}
	o, err := NormalizeOrigin(origin)
	if err != nil {
		return false
	}
	scheme, host, _ := strings.Cut(o, "://")
	for _, allowed := range t.Origins {
		if allowed == o {
			return true
		}
		as, ah, _ := strings.Cut(allowed, "://")
		if as != scheme || !strings.HasPrefix(ah, "*.") {
			continue
		}
		// *.example.com matches a.example.com and a.b.example.com (same port).
		if suffix := ah[1:]; strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}

// ValidBrowserService checks a service name for browser data.
func ValidBrowserService(s string) error {
	if s == "" || len(s) > 100 {
		return errors.New("browser tokens need a service name (1-100 characters)")
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-/:", r)
		if !ok {
			return fmt.Errorf("service %q: only letters, digits and . _ - / : are allowed", s)
		}
	}
	return nil
}

// NormalizeOrigins validates and normalizes a list of origins.
func NormalizeOrigins(in []string) ([]string, error) {
	if len(in) > MaxBrowserOrigins {
		return nil, fmt.Errorf("at most %d origins per token", MaxBrowserOrigins)
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		o, err := NormalizeOrigin(s)
		if err != nil {
			return nil, err
		}
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out, nil
}

// NormalizeOrigin turns "https://Shop.Example.com/" into
// "https://shop.example.com". Only http and https origins without a path,
// query or credentials are accepted; the host may start with "*.".
func NormalizeOrigin(s string) (string, error) {
	s = strings.TrimSuffix(strings.TrimSpace(s), "/")
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("origin %q: expected scheme://host[:port], e.g. https://shop.example.com", s)
	}
	host := strings.ToLower(u.Host)
	// Browsers omit default ports from the Origin header.
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	name := strings.TrimPrefix(u.Hostname(), "*.")
	if name == "" || strings.ContainsAny(name, "*/\\") {
		return "", fmt.Errorf("origin %q: invalid host", s)
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("origin %q: invalid port", s)
		}
	}
	return u.Scheme + "://" + host, nil
}
