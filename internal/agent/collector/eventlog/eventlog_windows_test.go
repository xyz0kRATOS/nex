//go:build windows

package eventlog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	weventlog "golang.org/x/sys/windows/svc/eventlog"

	"github.com/xyz0kRATOS/nex/internal/config"
)

// TestLiveApplicationLog writes to the Application log through an
// unregistered source (allowed without administrator rights), reads it back,
// then checks that a restart resumes from the persisted bookmark.
func TestLiveApplicationLog(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	src, err := weventlog.Open("nex-agent-test")
	if err != nil {
		t.Skipf("cannot open event source: %v", err)
	}
	defer src.Close()
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.EventLogCollector{Enabled: true, Channels: []string{"Application"}}

	run := func(token string, write bool) *sink {
		s := &sink{}
		c := New(cfg, s, nil, dir, log)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { _ = c.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		if write {
			time.Sleep(time.Second) // let the subscription start
			if err := src.Warning(1001, token); err != nil {
				t.Fatalf("write event: %v", err)
			}
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) && s.find(token) == nil {
			time.Sleep(100 * time.Millisecond)
		}
		return s
	}

	first := fmt.Sprintf("nex-test-%d", time.Now().UnixNano())
	s := run(first, true)
	r := s.find(first)
	if r == nil {
		t.Fatal("event not collected")
	}
	t.Logf("body: %q", r.Body.GetStringValue())
	if r.SeverityText != "WARN" {
		t.Errorf("severity = %s", r.SeverityText)
	}
	a := attrMap(r.Attributes)
	if a["winlog.channel"] != "Application" || a["winlog.provider.name"] != "nex-agent-test" || a["winlog.event_id"] != int64(1001) {
		t.Errorf("attrs = %v", a)
	}

	// Written while the agent is stopped: picked up via the bookmark.
	second := fmt.Sprintf("nex-test-offline-%d", time.Now().UnixNano())
	if err := src.Info(1002, second); err != nil {
		t.Fatal(err)
	}
	s = run(second, false)
	if s.find(second) == nil {
		t.Fatal("event written while stopped was not collected after restart")
	}
	if s.find(first) != nil {
		t.Error("already shipped event was collected again")
	}
}

type sink struct {
	mu   sync.Mutex
	recs []*logspb.LogRecord
}

func (s *sink) AddLogs(_ context.Context, rl []*logspb.ResourceLogs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rl {
		for _, sl := range r.ScopeLogs {
			s.recs = append(s.recs, sl.LogRecords...)
		}
	}
	return nil
}

func (s *sink) find(token string) *logspb.LogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.recs {
		if strings.Contains(r.Body.GetStringValue(), token) {
			return r
		}
		for _, kv := range r.Attributes {
			if strings.Contains(kv.Value.GetStringValue(), token) {
				return r
			}
		}
	}
	return nil
}
