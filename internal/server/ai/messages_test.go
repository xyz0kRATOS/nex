package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// apiStub is a fake Messages API endpoint that answers from a script.
type apiStub struct {
	mu     sync.Mutex
	steps  []func(w http.ResponseWriter)
	bodies []string
	hdrs   []http.Header
	sleeps []time.Duration
}

func (s *apiStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	n := len(s.bodies)
	s.bodies = append(s.bodies, string(b))
	s.hdrs = append(s.hdrs, r.Header.Clone())
	step := s.steps[min(n, len(s.steps)-1)]
	s.mu.Unlock()
	if r.URL.Path != "/v1/messages" || r.Method != http.MethodPost {
		http.Error(w, "bad path", http.StatusNotFound)
		return
	}
	step(w)
}

func (s *apiStub) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func status(code int, errType string, hdr ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(hdr); i += 2 {
			w.Header().Set(hdr[i], hdr[i+1])
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"`+errType+`","message":"x"}}`)
	}
}

func ok(body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func newStubClient(t *testing.T, s *apiStub) *httpMessages {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &httpMessages{
		hc: srv.Client(), baseURL: srv.URL, key: "sk-test", timeout: 30 * time.Second,
		sleep: func(_ context.Context, d time.Duration) error {
			s.mu.Lock()
			s.sleeps = append(s.sleeps, d)
			s.mu.Unlock()
			return nil
		},
	}
}

func TestHTTPMessagesRequestShape(t *testing.T) {
	thinking := `{"type":"thinking","thinking":"","signature":"sig=="}`
	s := &apiStub{steps: []func(http.ResponseWriter){ok(msg("tool_use", 5, thinking, toolUse("tu1", "list_services", `{"a":1}`)))}}
	h := newStubClient(t, s)
	c := NewClient(h, testCfg())
	p := c.params("system prompt", []Message{UserMessage(TextBlock("hi"))})
	p.Tools = defs()
	p.ToolChoice = &ToolChoice{Type: "auto"}
	resp, err := h.New(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	hd := s.hdrs[0]
	for k, want := range map[string]string{
		"X-Api-Key": "sk-test", "Anthropic-Version": "2026-10-21", "Anthropic-Beta": "server-side-fallback-2026-07-01",
		"Content-Type": "application/json",
	} {
		if got := hd.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(s.bodies[0]), &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "claude-opus-5-5" || body["fallbacks"] != "default" || body["betas"] != nil {
		t.Errorf("body = %s", s.bodies[0])
	}
	sys := body["system"].([]any)[0].(map[string]any)
	if sys["type"] != "text" || sys["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Errorf("system = %v", sys)
	}
	tool := body["tools"].([]any)[0].(map[string]any)
	if tool["input_schema"].(map[string]any)["type"] != "object" || tool["name"] == "" {
		t.Errorf("tool = %v", tool)
	}
	if !strings.Contains(s.bodies[0], `"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]`) {
		t.Errorf("messages: %s", s.bodies[0])
	}

	// The assistant turn goes back byte for byte (thinking signature included).
	next := resp.AsMessage()
	b, _ := json.Marshal(next)
	if !strings.Contains(string(b), thinking) || next.Role != "assistant" {
		t.Errorf("round trip = %s", b)
	}
	blocks := resp.Blocks()
	if len(blocks) != 2 || blocks[1].Type != "tool_use" || string(blocks[1].Input) != `{"a":1}` || blocks[1].ID != "tu1" {
		t.Errorf("blocks = %+v", blocks)
	}
	tr, _ := json.Marshal(ToolResultBlock("tu1", "", true))
	if string(tr) != `{"type":"tool_result","tool_use_id":"tu1","content":"(empty)","is_error":true}` {
		t.Errorf("tool result = %s", tr)
	}
}

func TestHTTPMessagesRetries(t *testing.T) {
	// 529 then 429 with retry-after, then success: three attempts.
	s := &apiStub{steps: []func(http.ResponseWriter){
		status(529, "overloaded_error"),
		status(429, "rate_limit_error", "retry-after", "3"),
		ok(msg("end_turn", 1, textBlock("hello"))),
	}}
	h := newStubClient(t, s)
	resp, err := h.New(context.Background(), &Request{Model: "m", MaxTokens: 10})
	if err != nil || text(resp) != "hello" || s.calls() != 3 {
		t.Fatalf("resp=%v err=%v calls=%d", resp, err, s.calls())
	}
	if len(s.sleeps) != 2 || s.sleeps[1] != 3*time.Second || s.sleeps[0] <= 0 || s.sleeps[0] > 500*time.Millisecond {
		t.Errorf("sleeps = %v", s.sleeps)
	}

	// Retries stop after maxRetries; the error keeps status and type only.
	s = &apiStub{steps: []func(http.ResponseWriter){status(500, "api_error")}}
	_, err = newStubClient(t, s).New(context.Background(), &Request{})
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusInternalServerError || ae.Type != "api_error" || s.calls() != maxRetries+1 {
		t.Fatalf("err=%v calls=%d", err, s.calls())
	}
	if strings.Contains(err.Error(), "sk-test") {
		t.Fatal("key leaked into error")
	}

	// 400 is not retried; x-should-retry overrides the status code both ways.
	for _, c := range []struct {
		step  func(http.ResponseWriter)
		calls int
	}{
		{status(400, "invalid_request_error"), 1},
		{status(503, "api_error", "x-should-retry", "false"), 1},
		{status(400, "invalid_request_error", "x-should-retry", "true"), maxRetries + 1},
	} {
		s = &apiStub{steps: []func(http.ResponseWriter){c.step}}
		if _, err := newStubClient(t, s).New(context.Background(), &Request{}); err == nil || s.calls() != c.calls {
			t.Errorf("err=%v calls=%d want %d", err, s.calls(), c.calls)
		}
	}
}

func TestHTTPMessagesTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)
	h := &httpMessages{hc: srv.Client(), baseURL: srv.URL, key: "k", timeout: 200 * time.Millisecond, sleep: sleepCtx}
	start := time.Now()
	_, err := h.New(context.Background(), &Request{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(describe(err).Error(), "timed out") {
		t.Errorf("describe = %v", describe(err))
	}
	if time.Since(start) > 20*time.Second {
		t.Error("timeout did not bound retries")
	}
}

func TestBackoff(t *testing.T) {
	if d := backoff(0, 0); d <= 0 || d > 500*time.Millisecond {
		t.Errorf("attempt 0: %v", d)
	}
	if d := backoff(10, 0); d > 8*time.Second || d < 6*time.Second {
		t.Errorf("attempt 10: %v", d)
	}
	if d := backoff(0, time.Hour); d != time.Minute {
		t.Errorf("capped retry-after: %v", d)
	}
	r := &http.Response{Header: http.Header{}}
	r.Header.Set("retry-after-ms", "250")
	if retryAfter(r) != 250*time.Millisecond {
		t.Error("retry-after-ms")
	}
}
