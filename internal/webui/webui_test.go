package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// These hold whether or not the dashboard has been built into dist/.
func TestRoutes(t *testing.T) {
	for _, p := range []string{"/", "/services", "/services/checkout", "/logs"} {
		rec := get(t, p)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Header().Get("Content-Type"))
		}
		if rec.Header().Get("Cache-Control") != "no-cache" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("%s: headers %v", p, rec.Header())
		}
	}
	if rec := get(t, "/api/v1/nope"); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"error"`) {
		t.Errorf("unknown API path should be a JSON 404, got %d %q", rec.Code, rec.Body.String())
	}
	if rec := get(t, "/assets/missing-abc123.js"); rec.Code != http.StatusNotFound {
		t.Errorf("missing asset should 404, got %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/services", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST to the app: %d", rec.Code)
	}
}
