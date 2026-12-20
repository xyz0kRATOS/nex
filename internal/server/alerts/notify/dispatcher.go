package notify

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
)

// Delivery is one event for one channel.
type Delivery struct {
	Channel string
	Config  config.ChannelConfig
	Event   Event
	attempt int
	seq     uint64
}

func (d *Delivery) alertKey() string { return d.Channel + "\x00" + d.Event.Key }

// Result is the final outcome of a delivery.
type Result struct {
	Delivery
	Attempts int
	Err      error // nil when delivered
	Dropped  bool  // the queue was full or the server was stopping
}

// SendFunc delivers one event to a channel.
type SendFunc func(ctx context.Context, ch config.ChannelConfig, ev Event) error

// Dispatcher delivers notifications from bounded queues so callers never
// block. Each channel is served by one worker, so a channel receives its
// notifications in order. Transient failures are retried after Backoff[i]
// (re-queued on a timer, so a slow channel doesn't hold the worker while it
// waits); a retry is dropped once a newer notification for the same alert
// and channel was queued, so a late "firing" can't follow its "resolved".
type Dispatcher struct {
	Send     SendFunc
	Timeout  time.Duration   // per attempt
	Backoff  []time.Duration // delay before each retry; len = max retries
	OnResult func(Result)    // called once per delivery from a worker; may be nil
	Log      *slog.Logger

	queues  [workers]chan *Delivery
	ctx     context.Context
	mu      sync.Mutex
	timers  map[*time.Timer]struct{}
	seq     uint64
	latest  map[string]uint64 // newest queued seq per channel and alert
	sent    atomic.Int64
	failed  atomic.Int64
	dropped atomic.Int64
}

// QueueSize bounds pending deliveries per worker.
const QueueSize = 128

// workers bounds concurrent deliveries.
const workers = 2

// NewDispatcher builds a dispatcher; call Run to start delivering.
func NewDispatcher(send SendFunc, timeout time.Duration, log *slog.Logger) *Dispatcher {
	d := &Dispatcher{
		Send: send, Timeout: timeout, Log: log,
		Backoff: []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute},
		ctx:     context.Background(),
		timers:  map[*time.Timer]struct{}{},
		latest:  map[string]uint64{},
	}
	for i := range d.queues {
		d.queues[i] = make(chan *Delivery, QueueSize)
	}
	return d
}

// Enqueue queues a delivery without blocking. It reports false (and records
// the delivery as dropped) when the queue is full.
func (d *Dispatcher) Enqueue(channel string, ch config.ChannelConfig, ev Event) bool {
	j := &Delivery{Channel: channel, Config: ch, Event: ev}
	d.mu.Lock()
	d.seq++
	j.seq = d.seq
	d.latest[j.alertKey()] = j.seq
	d.mu.Unlock()
	return d.push(j)
}

func (d *Dispatcher) push(j *Delivery) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(j.Channel))
	select {
	case d.queues[h.Sum32()%workers] <- j:
		return true
	default:
		d.dropped.Add(1)
		d.Log.Warn("notification queue full; dropping", "channel", j.Channel, "key", j.Event.Key)
		d.finish(Result{Delivery: *j, Attempts: j.attempt, Dropped: true})
		return false
	}
}

// Run delivers queued notifications until ctx ends.
func (d *Dispatcher) Run(ctx context.Context) {
	d.mu.Lock()
	d.ctx = ctx
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, q := range d.queues {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case j := <-q:
					d.deliver(ctx, j)
				}
			}
		})
	}
	wg.Wait()
	d.mu.Lock()
	for t := range d.timers {
		t.Stop()
	}
	clear(d.timers)
	d.mu.Unlock()
}

// errSuperseded ends a retry made pointless by a newer notification.
var errSuperseded = errors.New("superseded by a newer notification for this alert")

func (d *Dispatcher) deliver(ctx context.Context, j *Delivery) {
	if j.attempt > 0 {
		d.mu.Lock()
		stale := d.latest[j.alertKey()] != j.seq
		d.mu.Unlock()
		if stale {
			d.failed.Add(1)
			d.finish(Result{Delivery: *j, Attempts: j.attempt, Err: errSuperseded})
			return
		}
	}
	j.attempt++
	actx, cancel := context.WithTimeout(ctx, d.Timeout)
	err := d.Send(actx, j.Config, j.Event)
	cancel()
	if err == nil {
		d.sent.Add(1)
		d.finish(Result{Delivery: *j, Attempts: j.attempt})
		return
	}
	if ctx.Err() == nil && Retryable(err) && j.attempt <= len(d.Backoff) {
		d.Log.Info("notification failed; will retry", "channel", j.Channel, "key", j.Event.Key, "attempt", j.attempt, "err", err)
		d.retryAfter(d.Backoff[j.attempt-1], j)
		return
	}
	d.failed.Add(1)
	d.Log.Warn("notification failed", "channel", j.Channel, "key", j.Event.Key, "attempts", j.attempt, "err", err)
	d.finish(Result{Delivery: *j, Attempts: j.attempt, Err: err})
}

func (d *Dispatcher) retryAfter(delay time.Duration, j *Delivery) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx.Err() != nil {
		return
	}
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		d.mu.Lock()
		delete(d.timers, t)
		stopped := d.ctx.Err() != nil
		d.mu.Unlock()
		if !stopped {
			d.push(j)
		}
	})
	d.timers[t] = struct{}{}
}

func (d *Dispatcher) finish(r Result) {
	d.mu.Lock()
	if k := r.alertKey(); d.latest[k] == r.seq {
		delete(d.latest, k)
	}
	d.mu.Unlock()
	if d.OnResult != nil {
		d.OnResult(r)
	}
}

// Stats reports delivery counters.
func (d *Dispatcher) Stats() map[string]int64 {
	queued := 0
	for _, q := range d.queues {
		queued += len(q)
	}
	return map[string]int64{
		"sent": d.sent.Load(), "failed": d.failed.Load(), "dropped": d.dropped.Load(), "queued": int64(queued),
	}
}
