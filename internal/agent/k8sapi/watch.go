package k8sapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"
)

// Object is an API object with metadata.
type Object interface {
	Meta() *ObjectMeta
}

// Watch event types.
const (
	Added    = "ADDED"
	Modified = "MODIFIED"
	Deleted  = "DELETED"
	Bookmark = "BOOKMARK"
	Error    = "ERROR"
)

// ListWatch keeps a local view of a collection: it lists, then watches from
// the list's resourceVersion (with bookmarks, so a reconnect resumes from a
// recent version), re-lists when the server answers 410 Gone, and backs off
// exponentially on errors.
type ListWatch[T any, PT interface {
	*T
	Object
}] struct {
	Client *Client
	Path   string     // collection path, e.g. /api/v1/pods
	Query  url.Values // e.g. fieldSelector=spec.nodeName=node-1
	// OnlyNew lists just to learn the current resourceVersion: existing items
	// are not delivered (e.g. events that happened before the agent started).
	OnlyNew bool
	// OnReplace receives the full collection after every list (not called
	// with OnlyNew).
	OnReplace func(items []PT)
	// OnEvent receives ADDED, MODIFIED and DELETED objects.
	OnEvent func(typ string, obj PT)
	Log     *slog.Logger

	MinBackoff, MaxBackoff time.Duration

	lists atomic.Int64
}

// Lists returns how many times the collection was (re-)listed.
func (lw *ListWatch[T, PT]) Lists() int64 { return lw.lists.Load() }

type listPage[T any] struct {
	Metadata ListMeta `json:"metadata"`
	Items    []T      `json:"items"`
}

type watchEvent struct {
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

// errGone is returned by watch when the resourceVersion expired.
var errGone = &APIError{Code: http.StatusGone, Reason: "Gone"}

// Run lists and watches until ctx is cancelled.
func (lw *ListWatch[T, PT]) Run(ctx context.Context) {
	minB, maxB := lw.MinBackoff, lw.MaxBackoff
	if minB <= 0 {
		minB = time.Second
	}
	if maxB < minB {
		maxB = 30 * time.Second
	}
	backoff := minB
	fail := func(what string, err error) bool {
		lw.logger().Warn("kubernetes "+what+" failed; retrying", "path", lw.Path, "err", err, "in", backoff.Round(time.Millisecond))
		d := backoff + time.Duration(rand.Int64N(int64(backoff)/4+1)) //nolint:gosec // jitter, not security
		backoff = min(backoff*2, maxB)
		return sleep(ctx, d)
	}
	rv := ""
	for ctx.Err() == nil {
		if rv == "" {
			var err error
			rv, err = lw.list(ctx)
			if err != nil {
				if ctx.Err() != nil || !fail("list", err) {
					return
				}
				continue
			}
		}
		newRV, got, err := lw.watch(ctx, rv)
		if newRV != "" {
			rv = newRV
		}
		switch {
		case ctx.Err() != nil:
			return
		case IsGone(err):
			lw.logger().Debug("kubernetes watch expired; re-listing", "path", lw.Path)
			rv = ""
		case err != nil:
			if !fail("watch", err) {
				return
			}
		default:
			if got {
				backoff = minB // a healthy stream that timed out normally
			} else if !sleep(ctx, minB) { // closed at once: don't spin
				return
			}
		}
	}
}

func (lw *ListWatch[T, PT]) logger() *slog.Logger {
	if lw.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return lw.Log
}

func (lw *ListWatch[T, PT]) list(ctx context.Context) (string, error) {
	lw.lists.Add(1)
	var all []PT
	cont := ""
	for {
		q := cloneQuery(lw.Query)
		if lw.OnlyNew {
			q.Set("limit", "1")
		} else {
			q.Set("limit", "500")
		}
		if cont != "" {
			q.Set("continue", cont)
		}
		var page listPage[T]
		lctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := lw.Client.Get(lctx, lw.Path, q, &page)
		cancel()
		if err != nil {
			return "", err
		}
		if lw.OnlyNew {
			return page.Metadata.ResourceVersion, nil
		}
		for i := range page.Items {
			all = append(all, PT(&page.Items[i]))
		}
		if page.Metadata.Continue == "" {
			if lw.OnReplace != nil {
				lw.OnReplace(all)
			}
			return page.Metadata.ResourceVersion, nil
		}
		cont = page.Metadata.Continue
	}
}

// watch streams changes after rv. It returns the newest resourceVersion seen
// and whether any event arrived.
func (lw *ListWatch[T, PT]) watch(ctx context.Context, rv string) (string, bool, error) {
	q := cloneQuery(lw.Query)
	q.Set("watch", "1")
	q.Set("resourceVersion", rv)
	q.Set("allowWatchBookmarks", "true")
	q.Set("timeoutSeconds", strconv.Itoa(300+rand.IntN(300))) //nolint:gosec // spread reconnects, not security
	resp, err := lw.Client.do(ctx, lw.Client.stream, http.MethodGet, lw.Path, q, nil)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), int(lw.Client.maxBody))
	latest, got := "", false
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev watchEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return latest, got, fmt.Errorf("decode watch event: %w", err)
		}
		got = true
		switch ev.Type {
		case Error:
			var st Status
			_ = json.Unmarshal(ev.Object, &st)
			if st.Code == http.StatusGone {
				return latest, got, errGone
			}
			return latest, got, &APIError{Code: st.Code, Reason: st.Reason, Message: st.Message}
		case Bookmark:
			var obj struct {
				Metadata ObjectMeta `json:"metadata"`
			}
			if json.Unmarshal(ev.Object, &obj) == nil && obj.Metadata.ResourceVersion != "" {
				latest = obj.Metadata.ResourceVersion
			}
		case Added, Modified, Deleted:
			obj := PT(new(T))
			if err := json.Unmarshal(ev.Object, obj); err != nil {
				return latest, got, fmt.Errorf("decode watch object: %w", err)
			}
			if v := obj.Meta().ResourceVersion; v != "" {
				latest = v
			}
			if lw.OnEvent != nil {
				lw.OnEvent(ev.Type, obj)
			}
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return latest, got, fmt.Errorf("watch event larger than %d bytes", lw.Client.maxBody)
		}
		return latest, got, err
	}
	return latest, got, nil
}

func cloneQuery(q url.Values) url.Values {
	out := url.Values{}
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
