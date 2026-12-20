package webui

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRUMScript(t *testing.T) {
	s := newScript([]byte("(()=>{})();"))
	h := s.handler()
	serve := func(method, path, enc string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if enc != "" {
			r.Header.Set("Accept-Encoding", enc)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := serve(http.MethodGet, "/rum/nex-rum.js", "")
	if w.Code != http.StatusOK || w.Body.String() != "(()=>{})();" {
		t.Fatalf("plain: %d %q", w.Code, w.Body)
	}
	for k, want := range map[string]string{
		"Content-Type":                 "text/javascript; charset=utf-8",
		"Cache-Control":                "public, max-age=3600",
		"Cross-Origin-Resource-Policy": "cross-origin",
		"Access-Control-Allow-Origin":  "*",
		"Content-Security-Policy":      "",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	if !strings.HasPrefix(s.hashed, "nex-rum.") || len(s.hashed) != len("nex-rum.0123456789.js") {
		t.Fatalf("hashed name %q", s.hashed)
	}
	w = serve(http.MethodGet, "/rum/"+s.hashed, "br, gzip;q=0.8")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("hashed: %d %v", w.Code, w.Header())
	}
	zr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != "(()=>{})();" {
		t.Errorf("gzip body %q", b)
	}
	if w := serve(http.MethodGet, "/rum/nex-rum.js", "gzip;q=0"); w.Header().Get("Content-Encoding") != "" {
		t.Error("gzip sent although refused")
	}
	if w := serve(http.MethodHead, "/rum/nex-rum.js", ""); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("HEAD: %d %d", w.Code, w.Body.Len())
	}
	if w := serve(http.MethodGet, "/rum/nex-rum.deadbeef00.js", ""); w.Code != http.StatusNotFound {
		t.Errorf("stale hash: %d", w.Code)
	}
	if w := serve(http.MethodPost, "/rum/nex-rum.js", ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
	if w := newScript(nil).handler(); w != nil {
		rec := httptest.NewRecorder()
		w.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rum/nex-rum.js", nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("not built: %d", rec.Code)
		}
	}
	// Works whether or not the script was built into dist/.
	if p := RUMScriptPath(); p != "" && !strings.HasPrefix(p, RUMPrefix+"nex-rum.") {
		t.Errorf("RUMScriptPath %q", p)
	}
	_ = RUMHandler()
}
