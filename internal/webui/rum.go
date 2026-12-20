package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// The browser monitoring script (web/rum, built into dist/rum/nex-rum.js)
// is loaded by third-party websites, so it is served differently from the
// dashboard: no CSP (it is not a document), Cross-Origin-Resource-Policy
// cross-origin and Access-Control-Allow-Origin * so any page may load it,
// and long caching on a content-hashed path.

// RUMPrefix is the URL prefix of the script.
const RUMPrefix = "/rum/"

type script struct {
	body, gz []byte
	hashed   string // nex-rum.<hash>.js
}

func newScript(body []byte) *script {
	if len(body) == 0 {
		return &script{}
	}
	h := sha256.Sum256(body)
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = zw.Write(body)
	_ = zw.Close()
	return &script{body: body, gz: buf.Bytes(), hashed: "nex-rum." + hex.EncodeToString(h[:5]) + ".js"}
}

var builtScript = sync.OnceValue(func() *script {
	b, _ := fs.ReadFile(dist, "dist/rum/nex-rum.js")
	return newScript(b)
})

// RUMScriptPath is the content-hashed path of the script (cache it
// forever), or "" when the script was not built into this binary.
func RUMScriptPath() string {
	if s := builtScript(); s.hashed != "" {
		return RUMPrefix + s.hashed
	}
	return ""
}

// RUMHandler serves GET /rum/nex-rum.js (cached for an hour, so updates
// reach sites that use the plain name) and /rum/nex-rum.<hash>.js (immutable).
func RUMHandler() http.Handler { return builtScript().handler() }

func (s *script) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, RUMPrefix)
		cache := ""
		switch {
		case s.body == nil:
			http.Error(w, "the browser monitoring script was not built into this server", http.StatusNotFound)
			return
		case name == "nex-rum.js":
			cache = "public, max-age=3600"
		case name == s.hashed:
			cache = "public, max-age=31536000, immutable"
		default:
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/javascript; charset=utf-8")
		h.Set("Cache-Control", cache)
		h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Vary", "Accept-Encoding")
		body := s.body
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			body = s.gz
			h.Set("Content-Encoding", "gzip")
		}
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	})
}

func acceptsGzip(h string) bool {
	for part := range strings.SplitSeq(h, ",") {
		enc, q, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			return strings.ReplaceAll(strings.TrimSpace(q), " ", "") != "q=0"
		}
	}
	return false
}
