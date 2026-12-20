package api

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestClientKey(t *testing.T) {
	proxy := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	cases := []struct {
		name    string
		trusted []netip.Prefix
		remote  string
		xff     []string
		want    string
	}{
		{"direct", nil, "203.0.113.7:5000", nil, "203.0.113.7"},
		{"untrusted peer's header is ignored", nil, "203.0.113.7:5000", []string{"198.51.100.1"}, "203.0.113.7"},
		{"trusted proxy", proxy, "10.0.0.2:5000", []string{"198.51.100.1"}, "198.51.100.1"},
		// The client can prepend anything; only the entry the proxy appended counts.
		{"forged prefix", proxy, "10.0.0.2:5000", []string{"1.2.3.4, 198.51.100.1"}, "198.51.100.1"},
		{"proxy chain", proxy, "10.0.0.2:5000", []string{"198.51.100.1", "10.0.0.9"}, "198.51.100.1"},
		{"no header", proxy, "10.0.0.2:5000", nil, "10.0.0.2"},
		{"malformed", proxy, "10.0.0.2:5000", []string{"nonsense"}, "10.0.0.2"},
		{"ipv6 grouped by /64", nil, "[2001:db8:1:2:aaaa::1]:5000", nil, "2001:db8:1:2::/64"},
		{"ipv4-mapped", nil, "[::ffff:203.0.113.7]:5000", nil, "203.0.113.7"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &API{TrustedProxies: c.trusted}
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.RemoteAddr = c.remote
			for _, v := range c.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := a.clientKey(r); got != c.want {
				t.Errorf("clientKey = %q, want %q", got, c.want)
			}
		})
	}
}

func TestLimiterSurvivesAddressSpray(t *testing.T) {
	l := newLimiter(3, time.Minute)
	for range 3 {
		l.allow("victim-attacker")
	}
	if l.allow("victim-attacker") {
		t.Fatal("4th attempt allowed")
	}
	// Overflowing the map must not reset the counter of an active key.
	for i := range limiterPruneAt + 10 {
		l.allow("spray-" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + time.Duration(i).String())
	}
	if l.allow("victim-attacker") {
		t.Fatal("limit reset by a spray of keys")
	}
}

func TestLoginRequiresJSON(t *testing.T) {
	a := &API{}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"a","password":"b"}`))
	r.Header.Set("Content-Type", "text/plain")
	a.login(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", w.Code)
	}
}
