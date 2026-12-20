package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// This file is a minimal client for the Claude Messages API (POST
// /v1/messages) over net/http. nex uses a small slice of the API (text,
// tools, structured output, prompt caching), and a hand-written client keeps
// the server binary small; the official SDK more than doubled it.

const (
	defaultBaseURL = "https://api.anthropic.com"
	apiVersion     = "2026-10-21"
	betaFallback   = "server-side-fallback-2026-07-01"
	maxRetries     = 2
	maxResponse    = 8 << 20
)

// Stop reasons the loops act on.
const (
	StopEndTurn   = "end_turn"
	StopToolUse   = "tool_use"
	StopMaxTokens = "max_tokens"
	StopPauseTurn = "pause_turn"
	StopRefusal   = "refusal"
)

// Request is the subset of the Messages API request nex sends.
type Request struct {
	Model        string        `json:"model"`
	MaxTokens    int64         `json:"max_tokens"`
	System       []Block       `json:"system,omitempty"`
	Messages     []Message     `json:"messages"`
	Tools        []Tool        `json:"tools,omitempty"`
	ToolChoice   *ToolChoice   `json:"tool_choice,omitempty"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
	OutputConfig *OutputConfig `json:"output_config,omitempty"`
	// Fallbacks is "default" or a list of {"model": ...}; it needs the
	// server-side fallback beta in Betas.
	Fallbacks any `json:"fallbacks,omitempty"`
	// Betas are sent as the anthropic-beta header.
	Betas []string `json:"-"`
}

// Message is one conversation turn. Content holds raw content blocks so an
// assistant turn (thinking blocks and their signatures included) is sent
// back byte for byte, as the API requires.
type Message struct {
	Role    string            `json:"role"`
	Content []json.RawMessage `json:"content"`
}

// Block is a content block nex builds or reads: text, tool_use and
// tool_result. Other block types (thinking, server tools) are only passed
// through as raw JSON.
type Block struct {
	Type         string          `json:"type"`
	Text         string          `json:"text,omitempty"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	Input        json.RawMessage `json:"input,omitempty"`
	ToolUseID    string          `json:"tool_use_id,omitempty"`
	Content      string          `json:"content,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	CacheControl *CacheControl   `json:"cache_control,omitempty"`
}

// CacheControl marks a prompt-cache breakpoint.
type CacheControl struct {
	Type string `json:"type"`
}

// Ephemeral is the default (5 minute) cache breakpoint.
func Ephemeral() *CacheControl { return &CacheControl{Type: "ephemeral"} }

// Tool is a client tool definition.
type Tool struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	InputSchema InputSchema `json:"input_schema"`
}

// InputSchema is a tool's JSON Schema (always an object).
type InputSchema struct {
	Type       string         `json:"type"`
	Properties map[string]any `json:"properties"`
	Required   []string       `json:"required,omitempty"`
}

// ToolChoice says whether and how the model may call tools.
type ToolChoice struct {
	Type string `json:"type"`
}

// OutputConfig sets effort and structured output.
type OutputConfig struct {
	Effort string        `json:"effort,omitempty"`
	Format *OutputFormat `json:"format,omitempty"`
}

// OutputFormat constrains the response to a JSON schema.
type OutputFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

// Response is the part of a Messages API response nex reads.
type Response struct {
	ID         string            `json:"id"`
	Model      string            `json:"model"`
	Role       string            `json:"role"`
	Content    []json.RawMessage `json:"content"`
	StopReason string            `json:"stop_reason"`
	Usage      Usage             `json:"usage"`
}

// Usage is the token accounting of a response.
type Usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// Blocks decodes the response's content blocks; unknown types keep only
// their Type.
func (r *Response) Blocks() []Block {
	out := make([]Block, 0, len(r.Content))
	for _, raw := range r.Content {
		var b Block
		if err := json.Unmarshal(raw, &b); err != nil {
			continue
		}
		out = append(out, b)
	}
	return out
}

// AsMessage returns the response as an assistant turn for the next request.
func (r *Response) AsMessage() Message {
	return Message{Role: "assistant", Content: append([]json.RawMessage(nil), r.Content...)}
}

// UserMessage builds a user turn from blocks.
func UserMessage(blocks ...Block) Message {
	m := Message{Role: "user", Content: make([]json.RawMessage, 0, len(blocks))}
	for _, b := range blocks {
		m.Content = append(m.Content, mustJSON(b))
	}
	return m
}

// TextBlock is a text content block.
func TextBlock(s string) Block { return Block{Type: "text", Text: s} }

// ToolResultBlock answers a tool_use block. Content is always set, even when
// empty, so the API sees a result.
func ToolResultBlock(id, content string, isError bool) Block {
	if content == "" {
		content = "(empty)"
	}
	return Block{Type: "tool_result", ToolUseID: id, Content: content, IsError: isError}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only nex-built values are marshalled here
	}
	return b
}

// APIError is a non-2xx answer from the API. It never holds the request,
// the key or the full response body.
type APIError struct {
	StatusCode int
	Type       string // e.g. rate_limit_error
}

func (e *APIError) Error() string {
	if e.Type != "" {
		return fmt.Sprintf("claude api: HTTP %d %s", e.StatusCode, e.Type)
	}
	return fmt.Sprintf("claude api: HTTP %d", e.StatusCode)
}

// httpMessages is the Messages implementation used in production.
type httpMessages struct {
	hc      *http.Client
	baseURL string
	key     string
	timeout time.Duration
	sleep   func(context.Context, time.Duration) error
}

func (h *httpMessages) New(ctx context.Context, p *Request) (*Response, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if h.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.timeout)
		defer cancel()
	}
	for attempt := 0; ; attempt++ {
		resp, retryAfter, retry, err := h.do(ctx, body, p.Betas)
		if err == nil {
			return resp, nil
		}
		if !retry || attempt >= maxRetries || ctx.Err() != nil {
			return nil, err
		}
		if err := h.sleep(ctx, backoff(attempt, retryAfter)); err != nil {
			return nil, err
		}
	}
}

// do sends one attempt. retry reports whether the failure is worth retrying.
func (h *httpMessages) do(ctx context.Context, body []byte, betas []string) (*Response, time.Duration, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, 0, false, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json")
	req.Header.Set("x-api-key", h.key)
	req.Header.Set("anthropic-version", apiVersion)
	if len(betas) > 0 {
		req.Header.Set("anthropic-beta", strings.Join(betas, ","))
	}
	res, err := h.hc.Do(req)
	if err != nil {
		return nil, 0, ctx.Err() == nil, err // connection errors are retried
	}
	defer func() { _ = res.Body.Close() }()
	data, rerr := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	if res.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return nil, retryAfter(res), shouldRetry(res), &APIError{StatusCode: res.StatusCode, Type: e.Error.Type}
	}
	if rerr != nil {
		retry := true
		if v, ok := retryHeader(res); ok {
			retry = v
		}
		return nil, 0, retry && ctx.Err() == nil, rerr
	}
	var out Response
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, 0, false, fmt.Errorf("claude api: malformed response: %w", err)
	}
	return &out, 0, false, nil
}

// shouldRetry follows the official SDKs: x-should-retry wins, otherwise
// 408, 409, 429 and 5xx are retried.
func shouldRetry(res *http.Response) bool {
	if v, ok := retryHeader(res); ok {
		return v
	}
	c := res.StatusCode
	return c == http.StatusRequestTimeout || c == http.StatusConflict || c == http.StatusTooManyRequests || c >= 500
}

func retryHeader(res *http.Response) (retry, ok bool) {
	switch res.Header.Get("x-should-retry") {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// retryAfter reads retry-after-ms or retry-after (seconds or HTTP date).
func retryAfter(res *http.Response) time.Duration {
	if v := res.Header.Get("retry-after-ms"); v != "" {
		if ms, err := strconv.ParseFloat(v, 64); err == nil && ms > 0 {
			return time.Duration(ms * float64(time.Millisecond))
		}
	}
	if v := res.Header.Get("retry-after"); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
			return time.Duration(s * float64(time.Second))
		}
		if t, err := http.ParseTime(v); err == nil {
			return time.Until(t)
		}
	}
	return 0
}

// backoff is the server's requested delay (capped at a minute), else
// exponential from 0.5s with jitter, capped at 8s.
func backoff(attempt int, after time.Duration) time.Duration {
	if after > 0 {
		return min(after, time.Minute)
	}
	d := min(time.Duration(float64(500*time.Millisecond)*float64(int64(1)<<attempt)), 8*time.Second)
	return d - time.Duration(rand.Int64N(int64(d/4)+1)) //nolint:gosec // retry jitter, not security
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// isAPIError reports whether err is an API error and returns it.
func isAPIError(err error) (*APIError, bool) {
	var e *APIError
	ok := errors.As(err, &e)
	return e, ok
}
