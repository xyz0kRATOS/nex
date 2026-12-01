// Package health serves liveness (/healthz), readiness (/readyz) and build
// info (/version) endpoints shared by nex-server and nex-agent.
package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/version"
)

// Check reports nil when a dependency is ready.
type Check func(ctx context.Context) error

// Registry holds named readiness checks.
type Registry struct {
	mu      sync.RWMutex
	checks  map[string]Check
	order   []string
	timeout time.Duration
	started time.Time
}

// New returns an empty registry; each readiness check gets checkTimeout.
func New(checkTimeout time.Duration) *Registry {
	return &Registry{checks: map[string]Check{}, timeout: checkTimeout, started: time.Now()}
}

// Add registers a readiness check. Adding an existing name replaces it.
func (r *Registry) Add(name string, c Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.checks[name]; !ok {
		r.order = append(r.order, name)
	}
	r.checks[name] = c
}

type report struct {
	Status        string            `json:"status"`
	UptimeSeconds int64             `json:"uptime_seconds,omitempty"`
	Checks        map[string]string `json:"checks,omitempty"`
}

// Register mounts /healthz, /readyz and /version on mux.
func (r *Registry) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", r.liveness)
	mux.HandleFunc("GET /readyz", r.readiness)
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, version.Get())
	})
}

// liveness only reports that the process is serving HTTP; it never runs
// dependency checks so an orchestrator won't restart us for a slow disk.
func (r *Registry) liveness(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, report{Status: "ok", UptimeSeconds: int64(time.Since(r.started).Seconds())})
}

func (r *Registry) readiness(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	names := append([]string(nil), r.order...)
	checks := make([]Check, len(names))
	for i, n := range names {
		checks[i] = r.checks[n]
	}
	r.mu.RUnlock()

	results := make([]error, len(names))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(req.Context(), r.timeout)
			defer cancel()
			results[i] = c(ctx)
		})
	}
	wg.Wait()

	rep := report{Status: "ok", Checks: make(map[string]string, len(names))}
	code := http.StatusOK
	for i, n := range names {
		if results[i] != nil {
			rep.Checks[n] = results[i].Error()
			rep.Status, code = "unavailable", http.StatusServiceUnavailable
		} else {
			rep.Checks[n] = "ok"
		}
	}
	writeJSON(w, code, rep)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
