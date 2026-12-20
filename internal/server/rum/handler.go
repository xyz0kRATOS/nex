package rum

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlprecv"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
)

// Path is where beacons are posted.
const Path = "/v1/rum"

// MaxHosts caps the distinct cross-origin fetch hosts per token that may
// appear on the service map (as server.address); calls to further hosts are
// still recorded, without it.
const MaxHosts = 50

// Verifier checks browser tokens (implemented by *auth.Auth).
type Verifier interface {
	VerifyBrowserToken(ctx context.Context, secret string) (auth.BrowserToken, error)
}

// Handler serves POST /v1/rum (and its CORS preflight).
type Handler struct {
	auth      Verifier
	sink      otlprecv.Sink
	maxBody   int64
	clientKey func(*http.Request) string
	log       *slog.Logger
	now       func() time.Time

	tokens, ips *buckets
	routes      *routeCap
	hosts       *routeCap // fetch hosts per token (service map nodes)

	beacons, events, dropped, rejected atomic.Int64
}

// New returns a handler sending converted data to sink. clientKey names the
// client for per-address rate limits (it should honour trusted proxies).
func New(v Verifier, sink otlprecv.Sink, cfg config.RUMConfig, clientKey func(*http.Request) string, log *slog.Logger) *Handler {
	if clientKey == nil {
		clientKey = func(r *http.Request) string { return r.RemoteAddr }
	}
	return &Handler{
		auth: v, sink: sink, maxBody: int64(cfg.MaxBodyBytes), clientKey: clientKey, log: log, now: time.Now,
		tokens: newBuckets(cfg.TokenRequestsPerMinute, 10_000),
		ips:    newBuckets(cfg.IPRequestsPerMinute, 100_000),
		routes: newRouteCap(cfg.MaxRoutes),
		hosts:  newRouteCap(MaxHosts),
	}
}

// Stats counts beacons since start.
type Stats struct {
	Beacons  int64 `json:"beacons"`  // accepted requests
	Events   int64 `json:"events"`   // events stored
	Dropped  int64 `json:"dropped"`  // events failing validation or over the per-beacon limit
	Rejected int64 `json:"rejected"` // requests refused (auth, origin, size, rate)
}

// Stats returns counters.
func (h *Handler) Stats() Stats {
	return Stats{h.beacons.Load(), h.events.Load(), h.dropped.Load(), h.rejected.Load()}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodOptions:
		h.preflight(w, r)
	case http.MethodPost:
		h.post(w, r)
	default:
		w.Header().Set("Allow", "POST, OPTIONS")
		h.fail(w, http.StatusMethodNotAllowed, "use POST")
	}
}

// preflight answers CORS preflights for fetch() with a JSON content type.
// The script normally sends text/plain beacons, which need none. The token
// and its origin list are checked on the POST itself, so answering here
// grants nothing; only the request's Origin is echoed.
func (h *Handler) preflight(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Add("Vary", "Origin")
	if o := r.Header.Get("Origin"); o != "" {
		hd.Set("Access-Control-Allow-Origin", o)
		hd.Set("Access-Control-Allow-Methods", "POST")
		hd.Set("Access-Control-Allow-Headers", "Content-Type")
		hd.Set("Access-Control-Max-Age", "86400")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) post(w http.ResponseWriter, r *http.Request) {
	now := h.now()
	if !h.ips.allow(h.clientKey(r), now) {
		w.Header().Set("Retry-After", "60")
		h.fail(w, http.StatusTooManyRequests, "too many requests from this address")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.fail(w, http.StatusRequestEntityTooLarge, "beacon too large")
			return
		}
		h.fail(w, http.StatusBadRequest, "could not read body")
		return
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		h.fail(w, http.StatusBadRequest, "expected a JSON beacon")
		return
	}
	key := r.URL.Query().Get("key")
	if key == "" {
		key = p.Key
	}
	tok, err := h.auth.VerifyBrowserToken(r.Context(), key)
	if err != nil {
		if !errors.Is(err, auth.ErrInvalid) {
			h.log.Error("verify browser token", "err", err)
		}
		h.fail(w, http.StatusUnauthorized, "a valid browser token (nexb_...) is required")
		return
	}
	origin := r.Header.Get("Origin")
	if !tok.OriginAllowed(origin) {
		h.fail(w, http.StatusForbidden, "origin not allowed for this token")
		return
	}
	if !h.tokens.allow(strconv.FormatInt(tok.ID, 10), now) {
		w.Header().Set("Retry-After", "60")
		h.fail(w, http.StatusTooManyRequests, "rate limit for this token exceeded")
		return
	}
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	}

	b := h.convert(tok, &p, r.UserAgent(), now)
	if err := h.store(r.Context(), b); err != nil {
		if errors.Is(err, otlprecv.ErrBusy) {
			w.Header().Set("Retry-After", "5")
			h.fail(w, http.StatusTooManyRequests, "server busy, retry later")
			return
		}
		h.log.Error("store browser data", "err", err)
		h.fail(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.beacons.Add(1)
	h.events.Add(int64(b.kept))
	h.dropped.Add(int64(b.dropped))
	writeJSON(w, http.StatusAccepted, map[string]int{"accepted": b.kept, "dropped": b.dropped})
}

// convert validates a beacon and builds OTLP requests from it.
func (h *Handler) convert(tok auth.BrowserToken, p *payload, ua string, now time.Time) batch {
	nowMs := float64(now.UnixNano()) / 1e6
	sentAt := p.SentAt
	if sentAt <= 0 || math.IsInf(sentAt, 0) { // missing: take event times as server times
		sentAt = nowMs
	}
	c := &converter{
		service: tok.Service, agent: parseUA(ua),
		offset: nowMs - sentAt, sentAt: sentAt, nowMs: nowMs,
		route: func(s string) string { return h.routes.route(tok.ID, NormalizeRoute(s)) },
		host:  func(s string) bool { return h.hosts.route(tok.ID, s) != otherRoute },
	}
	if validHex(p.Session, 16) || validHex(p.Session, 32) {
		c.session = p.Session
	}
	extra := 0
	if len(p.Events) > MaxEvents {
		extra = len(p.Events) - MaxEvents
		p.Events = p.Events[:MaxEvents]
	}
	for i := range p.Events {
		c.add(&p.Events[i])
	}
	b := c.build()
	b.kept = len(p.Events) - b.dropped
	b.dropped += extra
	return b
}

func (h *Handler) store(ctx context.Context, b batch) error {
	if b.traces != nil {
		if err := h.sink.ConsumeTraces(ctx, b.traces); err != nil {
			return err
		}
	}
	if b.logs != nil {
		if err := h.sink.ConsumeLogs(ctx, b.logs); err != nil {
			return err
		}
	}
	if b.metrics != nil {
		return h.sink.ConsumeMetrics(ctx, b.metrics)
	}
	return nil
}

func (h *Handler) fail(w http.ResponseWriter, code int, msg string) {
	h.rejected.Add(1)
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
