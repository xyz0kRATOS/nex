package k8sapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeToken(t *testing.T, path, tok string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newTestClient(t *testing.T, srv *httptest.Server, tokenFile string) *Client {
	t.Helper()
	c, err := New(Config{Server: srv.URL, TokenFile: tokenFile, MaxResponseBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestInClusterServer(t *testing.T) {
	env := map[string]string{"KUBERNETES_SERVICE_HOST": "fd00::1", "KUBERNETES_SERVICE_PORT": "6443"}
	s, err := InClusterServer(func(k string) string { return env[k] })
	if err != nil || s != "https://[fd00::1]:6443" {
		t.Fatalf("got %q, %v", s, err)
	}
	if _, err := InClusterServer(func(string) string { return "" }); err == nil {
		t.Fatal("want error outside a cluster")
	}
	if _, err := New(Config{Server: "ftp://x"}); err == nil {
		t.Fatal("want error for a non-http URL")
	}
	if _, err := New(Config{Server: "https://x", CAFile: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("want error for a missing CA file")
	}
}

func TestTokenRotationRetriesOn401(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	writeToken(t, tokFile, "old")
	var mu sync.Mutex
	valid := "old"
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+valid {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"Unauthorized","reason":"Unauthorized","code":401}`))
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"x"}}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv, tokFile)
	var w Workload
	if err := c.Get(context.Background(), "/x", nil, &w); err != nil || w.Metadata.Name != "x" {
		t.Fatalf("get: %v %+v", err, w)
	}
	// The token rotates; the cached one is now rejected once, then re-read.
	writeToken(t, tokFile, "new")
	mu.Lock()
	valid = "new"
	mu.Unlock()
	if err := c.Get(context.Background(), "/x", nil, &w); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"Bearer old", "Bearer old", "Bearer new"}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("auth headers %v, want %v", seen, want)
	}
}

func TestTokenReReadAfterTTL(t *testing.T) {
	tokFile := filepath.Join(t.TempDir(), "token")
	writeToken(t, tokFile, "a")
	c, err := New(Config{Server: "https://example.invalid", TokenFile: tokFile})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	if c.Token(false) != "a" {
		t.Fatal("first read")
	}
	writeToken(t, tokFile, "b")
	if c.Token(false) != "a" {
		t.Fatal("cached token expected within TTL")
	}
	now = now.Add(tokenTTL + time.Second)
	if c.Token(false) != "b" {
		t.Fatal("token not re-read after TTL")
	}
	_ = os.Remove(tokFile)
	if c.Token(true) != "b" {
		t.Fatal("last good token should be kept when the file vanishes")
	}
}

func TestResponseSizeBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"metadata":{"name":"` + strings.Repeat("x", 2<<20) + `"}}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv, "")
	var w Workload
	if err := c.Get(context.Background(), "/big", nil, &w); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("want size error, got %v", err)
	}
	if _, err := RawGet(context.Background(), srv.Client(), srv.URL, "tok", 1024); err == nil {
		t.Fatal("RawGet: want size error")
	}
}

func TestAPIErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"pods \"x\" not found","reason":"NotFound","code":404}`))
		case "/conflict":
			w.WriteHeader(http.StatusConflict)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv, "")
	err := c.Get(context.Background(), "/missing", nil, nil)
	if !IsNotFound(err) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("got %v", err)
	}
	if err := c.Send(context.Background(), http.MethodPut, "/conflict", map[string]string{}, nil); !IsConflict(err) {
		t.Fatalf("got %v", err)
	}
	if err := c.Get(context.Background(), "/forbidden", nil, nil); !IsStatus(err, 403) || IsGone(err) {
		t.Fatalf("got %v", err)
	}
	if _, err := RawGet(context.Background(), srv.Client(), srv.URL+"/forbidden", "", 1024); !IsStatus(err, 403) {
		t.Fatalf("RawGet: got %v", err)
	}
}

// fakePods is a minimal API server for one collection: lists return the
// current scripted list; each watch request consumes the next script.
type fakePods struct {
	mu      sync.Mutex
	lists   []string   // list bodies, consumed in order (last one repeats)
	watches [][]string // each: lines to stream, or "STATUS:<code>" to fail the request
	reqs    []*http.Request
	block   chan struct{} // when watches run out, hold the stream until closed
}

func (f *fakePods) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r.Clone(context.Background()))
	if r.URL.Query().Get("watch") == "" {
		body := f.lists[0]
		if len(f.lists) > 1 {
			f.lists = f.lists[1:]
		}
		f.mu.Unlock()
		_, _ = w.Write([]byte(body))
		return
	}
	if len(f.watches) == 0 {
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-f.block:
		case <-r.Context().Done():
		}
		return
	}
	script := f.watches[0]
	f.watches = f.watches[1:]
	f.mu.Unlock()
	if len(script) == 1 && strings.HasPrefix(script[0], "STATUS:") {
		var code int
		_, _ = fmt.Sscanf(script[0], "STATUS:%d", &code)
		w.WriteHeader(code)
		return
	}
	for _, l := range script {
		_, _ = w.Write([]byte(l + "\n"))
		w.(http.Flusher).Flush()
	}
}

func (f *fakePods) requests() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.reqs...)
}

func podJSON(name, rv string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"default","uid":"uid-%s","resourceVersion":%q},"spec":{"nodeName":"n1"},"status":{"podIP":"10.0.0.1"}}`, name, name, rv)
}

func ev(typ, obj string) string { return fmt.Sprintf(`{"type":%q,"object":%s}`, typ, obj) }

type recorder struct {
	mu     sync.Mutex
	log    []string
	notify chan struct{}
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	r.log = append(r.log, s)
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

func (r *recorder) wait(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		r.mu.Lock()
		if len(r.log) >= n {
			out := append([]string(nil), r.log...)
			r.mu.Unlock()
			return out
		}
		r.mu.Unlock()
		select {
		case <-r.notify:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			r.mu.Lock()
			defer r.mu.Unlock()
			t.Fatalf("timed out; got %v", r.log)
		}
	}
}

func TestListWatchEventsBookmarksAndGone(t *testing.T) {
	f := &fakePods{
		lists: []string{
			`{"metadata":{"resourceVersion":"10"},"items":[` + podJSON("a", "5") + `,` + podJSON("b", "6") + `]}`,
			`{"metadata":{"resourceVersion":"20"},"items":[` + podJSON("c", "19") + `]}`,
		},
		watches: [][]string{
			{
				ev(Added, podJSON("c", "11")),
				ev(Modified, podJSON("a", "12")),
				ev(Bookmark, `{"metadata":{"resourceVersion":"15"}}`),
				ev(Deleted, podJSON("b", "16")),
			},
			{ev(Error, `{"kind":"Status","code":410,"reason":"Expired","message":"too old resource version"}`)},
			{"STATUS:410"},
		},
		block: make(chan struct{}),
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	defer close(f.block)

	rec := &recorder{notify: make(chan struct{}, 1)}
	lw := &ListWatch[Pod, *Pod]{
		Client: newTestClient(t, srv, ""),
		Path:   "/api/v1/pods",
		Query:  map[string][]string{"fieldSelector": {"spec.nodeName=n1"}},
		OnReplace: func(items []*Pod) {
			names := []string{}
			for _, p := range items {
				names = append(names, p.Metadata.Name)
			}
			rec.add("REPLACE " + strings.Join(names, ","))
		},
		OnEvent:    func(typ string, p *Pod) { rec.add(typ + " " + p.Metadata.Name) },
		MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { lw.Run(ctx); close(done) }()

	got := rec.wait(t, 6)
	want := []string{"REPLACE a,b", "ADDED c", "MODIFIED a", "DELETED b", "REPLACE c", "REPLACE c"}
	if strings.Join(got[:6], "|") != strings.Join(want, "|") {
		t.Fatalf("events:\n got %v\nwant %v", got, want)
	}
	cancel()
	<-done

	var watchRVs []string
	for _, r := range f.requests() {
		q := r.URL.Query()
		if q.Get("fieldSelector") != "spec.nodeName=n1" {
			t.Errorf("fieldSelector missing on %s", r.URL)
		}
		if q.Get("watch") != "" {
			watchRVs = append(watchRVs, q.Get("resourceVersion"))
			if q.Get("allowWatchBookmarks") != "true" {
				t.Errorf("bookmarks not requested: %s", r.URL)
			}
		}
	}
	// 10: after the first list; 16: resumed after the stream ended (the
	// DELETED event was newer than the bookmark); 20: after the re-list.
	if len(watchRVs) < 3 || watchRVs[0] != "10" || watchRVs[1] != "16" || watchRVs[2] != "20" {
		t.Fatalf("watch resourceVersions %v", watchRVs)
	}
	if lw.Lists() < 3 {
		t.Fatalf("lists = %d, want >= 3 (initial + two 410 re-lists)", lw.Lists())
	}
}

func TestListWatchPaginationAndOnlyNew(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		q := r.URL.Query()
		switch {
		case q.Get("watch") != "":
			<-r.Context().Done()
		case q.Get("continue") == "":
			_, _ = w.Write([]byte(`{"metadata":{"resourceVersion":"7","continue":"next"},"items":[` + podJSON("a", "1") + `]}`))
		default:
			_, _ = w.Write([]byte(`{"metadata":{"resourceVersion":"7"},"items":[` + podJSON("b", "2") + `]}`))
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv, "")

	got := make(chan int, 1)
	lw := &ListWatch[Pod, *Pod]{Client: c, Path: "/api/v1/pods", OnReplace: func(items []*Pod) { got <- len(items) }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { lw.Run(ctx); close(done) }()
	if n := <-got; n != 2 {
		t.Fatalf("paged list delivered %d items", n)
	}
	// Stop it before the next check, or its watch request may be recorded
	// after lw2's list.
	cancel()
	<-done

	// OnlyNew: one small list for the resourceVersion, no items delivered.
	called := false
	lw2 := &ListWatch[Event, *Event]{Client: c, Path: "/api/v1/events", OnlyNew: true, OnReplace: func([]*Event) { called = true }}
	rv, err := lw2.list(context.Background())
	if err != nil || rv != "7" || called {
		t.Fatalf("OnlyNew list: rv=%q err=%v called=%v", rv, err, called)
	}
	// Find the events list by path: a cancelled pod watch can still reach
	// the server after it, so "the last request" isn't reliable.
	mu.Lock()
	defer mu.Unlock()
	var eventsList string
	for _, q := range queries {
		if strings.HasPrefix(q, "/api/v1/events?") && !strings.Contains(q, "watch=") {
			eventsList = q
		}
	}
	if !strings.Contains(eventsList, "limit=1") {
		t.Fatalf("OnlyNew should list with limit=1: %v", queries)
	}
}

func TestWatchEventTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(ev(Added, podJSON(strings.Repeat("x", 2<<20), "1")) + "\n"))
	}))
	defer srv.Close()
	lw := &ListWatch[Pod, *Pod]{Client: newTestClient(t, srv, ""), Path: "/p"}
	if _, _, err := lw.watch(context.Background(), "1"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("want size error, got %v", err)
	}
}

// fakeLeases is an in-memory Lease API with optimistic concurrency.
type fakeLeases struct {
	mu    sync.Mutex
	lease *Lease
	rv    int
}

func (f *fakeLeases) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if f.lease == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(f.lease)
	case http.MethodPost:
		if f.lease != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		var l Lease
		_ = json.NewDecoder(r.Body).Decode(&l)
		f.rv++
		l.Metadata.ResourceVersion = fmt.Sprint(f.rv)
		f.lease = &l
		_ = json.NewEncoder(w).Encode(l)
	case http.MethodPut:
		var l Lease
		_ = json.NewDecoder(r.Body).Decode(&l)
		if f.lease == nil || l.Metadata.ResourceVersion != f.lease.Metadata.ResourceVersion {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.rv++
		l.Metadata.ResourceVersion = fmt.Sprint(f.rv)
		f.lease = &l
		_ = json.NewEncoder(w).Encode(l)
	}
}

func (f *fakeLeases) holder() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lease == nil || f.lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *f.lease.Spec.HolderIdentity
}

func TestLeaderElection(t *testing.T) {
	f := &fakeLeases{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := newTestClient(t, srv, "")

	var mu sync.Mutex
	leading := map[string]bool{}
	run := func(ctx context.Context, id string) (context.CancelFunc, chan struct{}) {
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		le := &LeaderElector{
			Client: c, Namespace: "nex", Name: "events", Identity: id,
			LeaseDuration: time.Second, RetryPeriod: 20 * time.Millisecond,
		}
		go func() {
			le.Run(ctx, func(ctx context.Context) {
				mu.Lock()
				leading[id] = true
				mu.Unlock()
				<-ctx.Done()
				mu.Lock()
				leading[id] = false
				mu.Unlock()
			})
			close(done)
		}()
		return cancel, done
	}
	isLeading := func(id string) bool {
		mu.Lock()
		defer mu.Unlock()
		return leading[id]
	}
	waitFor := func(cond func() bool, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	stopA, doneA := run(context.Background(), "a")
	waitFor(func() bool { return isLeading("a") }, "a to lead")
	stopB, doneB := run(context.Background(), "b")
	defer func() { stopB(); <-doneB }()
	time.Sleep(100 * time.Millisecond)
	if isLeading("b") {
		t.Fatal("two leaders")
	}
	if f.holder() != "a" {
		t.Fatalf("holder %q", f.holder())
	}
	// A stops and releases the lease: B takes over promptly.
	stopA()
	<-doneA
	if isLeading("a") {
		t.Fatal("a still leading after stop")
	}
	waitFor(func() bool { return isLeading("b") }, "b to take over")
	if f.holder() != "b" {
		t.Fatalf("holder %q", f.holder())
	}
	f.mu.Lock()
	transitions := *f.lease.Spec.LeaseTransitions
	f.mu.Unlock()
	if transitions != 1 {
		t.Fatalf("leaseTransitions = %d", transitions)
	}
}

func TestLeaseExpiry(t *testing.T) {
	le := &LeaderElector{LeaseDuration: 10 * time.Second}
	now := time.Now()
	renew := now.Add(-20 * time.Second).UTC().Format(MicroTimeFormat)
	d := int32(15)
	if !le.expired(Lease{Spec: LeaseSpec{RenewTime: &renew, LeaseDurationSeconds: &d}}, now) {
		t.Fatal("lease renewed 20s ago with 15s duration should be expired")
	}
	renew = now.Add(-5 * time.Second).UTC().Format(MicroTimeFormat)
	if le.expired(Lease{Spec: LeaseSpec{RenewTime: &renew, LeaseDurationSeconds: &d}}, now) {
		t.Fatal("fresh lease reported expired")
	}
	if !le.expired(Lease{}, now) {
		t.Fatal("lease without renewTime should be expired")
	}
}

func TestHelpers(t *testing.T) {
	yes := true
	m := ObjectMeta{OwnerReferences: []OwnerReference{{Kind: "A", Name: "a"}, {Kind: "B", Name: "b", Controller: &yes}}}
	if o, ok := ControllerOf(m); !ok || o.Kind != "B" {
		t.Fatalf("controller %+v", o)
	}
	if o, ok := ControllerOf(ObjectMeta{OwnerReferences: m.OwnerReferences[:1]}); !ok || o.Kind != "A" {
		t.Fatalf("fallback owner %+v", o)
	}
	if _, ok := ControllerOf(ObjectMeta{}); ok {
		t.Fatal("no owner expected")
	}
	if rt, id := SplitContainerID("containerd://abc"); rt != "containerd" || id != "abc" {
		t.Fatal(rt, id)
	}
	if rt, id := SplitContainerID("abc"); rt != "" || id != "abc" {
		t.Fatal(rt, id)
	}
	if _, ok := ParseMicroTime("2024-01-02T03:04:05.123456Z"); !ok {
		t.Fatal("micro time")
	}
	p := &Pod{}
	if p.Meta() != &p.Metadata {
		t.Fatal("pod meta")
	}
	e := &Event{}
	if e.Meta() != &e.Metadata {
		t.Fatal("event meta")
	}
}
