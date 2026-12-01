package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// Hub fans committed log records out to live-tail subscribers. Slow
// subscribers lose records (counted) rather than slowing ingestion.
type Hub struct {
	mu   sync.RWMutex
	subs map[*subscriber]struct{}
}

type subscriber struct {
	filter  query.Filter
	resIDs  map[int64]bool // nil = no host/container filter
	ch      chan store.LogRow
	dropped atomic.Int64
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{subs: map[*subscriber]struct{}{}} }

// Publish delivers rows to matching subscribers (call after commit).
func (h *Hub) Publish(b *store.Batch) {
	if len(b.Logs) == 0 {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for s := range h.subs {
		needAttrs := len(s.filter.Attrs) > 0
		for _, r := range b.Logs {
			if s.resIDs != nil && !s.resIDs[r.ResourceID] {
				continue
			}
			var attrs map[string]string
			if needAttrs && r.Attrs != "" {
				_ = json.Unmarshal([]byte(r.Attrs), &attrs)
			}
			if !s.filter.Matches(r.Service, r.Sev, r.Body, r.TraceID, r.SpanID, r.FP, attrs) {
				continue
			}
			select {
			case s.ch <- r:
			default:
				s.dropped.Add(1)
			}
		}
	}
}

// Subscribers returns the number of open tails.
func (h *Hub) Subscribers() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

func (h *Hub) add(s *subscriber) {
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
}

func (h *Hub) remove(s *subscriber) {
	h.mu.Lock()
	delete(h.subs, s)
	h.mu.Unlock()
}

type tailEvent struct {
	Time     time.Time `json:"time"`
	Service  string    `json:"service"`
	Severity string    `json:"severity"`
	SevNum   int32     `json:"severity_number"`
	Body     string    `json:"body"`
	TraceID  string    `json:"trace_id,omitempty"`
	SpanID   string    `json:"span_id,omitempty"`
}

// GET /api/v1/logs/tail?q — Server-Sent Events, one "log" event per record
// and a comment heartbeat every 15s.
func (a *API) tail(w http.ResponseWriter, r *http.Request) {
	f, err := query.Parse(r.URL.Query().Get("q"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "q: "+err.Error())
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	s := &subscriber{filter: f, ch: make(chan store.LogRow, 512)}
	if len(f.Hosts)+len(f.Containers) > 0 {
		ids, err := a.Engine.ResourceIDs(r.Context(), f.Hosts, f.Containers)
		if err != nil {
			a.internal(w, err)
			return
		}
		s.resIDs = map[int64]bool{}
		for _, id := range ids {
			s.resIDs[id] = true
		}
	}
	a.Tail.add(s)
	defer a.Tail.remove(s)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // disable proxy buffering (nginx)
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	var reported int64
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if d := s.dropped.Load(); d > reported {
				_, _ = fmt.Fprintf(w, "event: dropped\ndata: %s\n\n", strconv.FormatInt(d-reported, 10))
				reported = d
			} else {
				_, _ = fmt.Fprint(w, ": ping\n\n")
			}
			flusher.Flush()
		case row := <-s.ch:
			writeTail(w, row)
			// Drain whatever else is queued before flushing once.
			for n := 0; n < 256; n++ {
				select {
				case row = <-s.ch:
					writeTail(w, row)
					continue
				default:
				}
				break
			}
			flusher.Flush()
		}
	}
}

func writeTail(w http.ResponseWriter, r store.LogRow) {
	ev := tailEvent{Time: time.Unix(0, r.TS).UTC(), Service: r.Service, Severity: r.SevText, SevNum: r.Sev, Body: r.Body}
	if len(r.TraceID) > 0 {
		ev.TraceID = hex.EncodeToString(r.TraceID)
	}
	if len(r.SpanID) > 0 {
		ev.SpanID = hex.EncodeToString(r.SpanID)
	}
	b, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "event: log\ndata: %s\n\n", b)
}
