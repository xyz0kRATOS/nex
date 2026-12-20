// Package ai implements nex's optional Claude-powered features: incident
// summaries (an incidents.Summarizer) and "ask your data", a tool-use loop
// over read-only queries. Both are opt-in (server.ai) and send incident data
// and query results to Anthropic's API.
//
// Everything model-facing goes through the small Messages interface, so tests
// use a fake and never touch the network. Telemetry is untrusted: it is
// passed to the model as data inside tags, the model can only call read-only
// tools, and its output is returned as plain text for the dashboard to render
// safely.
package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/xyz0kRATOS/nex/internal/config"
)

// Messages creates one Claude message. The SDK's Beta.Messages service
// satisfies it through sdkMessages; tests use a fake.
type Messages interface {
	New(ctx context.Context, p anthropic.BetaMessageNewParams) (*anthropic.BetaMessage, error)
}

type sdkMessages struct {
	c       anthropic.Client
	timeout time.Duration
}

func (s sdkMessages) New(ctx context.Context, p anthropic.BetaMessageNewParams) (*anthropic.BetaMessage, error) {
	return s.c.Beta.Messages.New(ctx, p, option.WithRequestTimeout(s.timeout))
}

// NewMessages returns the Anthropic API client for cfg. The key comes only
// from the config (never from other environment variables).
func NewMessages(cfg config.AIConfig) Messages {
	c := anthropic.NewClient(option.WithAPIKey(cfg.APIKey), option.WithMaxRetries(2))
	return sdkMessages{c: c, timeout: cfg.Timeout.Std()}
}

// Client holds the request settings shared by summaries and questions.
type Client struct {
	msgs      Messages
	model     string
	effort    string
	maxTokens int64
}

// NewClient wraps msgs with the configured model, effort and output cap.
func NewClient(msgs Messages, cfg config.AIConfig) *Client {
	return &Client{msgs: msgs, model: cfg.Model, effort: cfg.Effort, maxTokens: int64(cfg.MaxTokens)}
}

// Model is the configured model id.
func (c *Client) Model() string { return c.model }

// fallbackModels accept the server-side refusal fallback ("fallbacks":
// "default"), which re-serves a request a safety classifier declined on a
// suitable model instead of failing it.
var fallbackModels = map[string]bool{
	"claude-opus-5-5": true, "claude-opus-5": true, "claude-sonnet-5-5": true,
	"claude-fable-5-1": true, "claude-fable-5-2": true,
}

// params builds a request. The system prompt is constant per feature so it
// (and the tool list before it) is served from the prompt cache.
func (c *Client) params(system string, msgs []anthropic.BetaMessageParam) anthropic.BetaMessageNewParams {
	p := anthropic.BetaMessageNewParams{
		Model:     c.model,
		MaxTokens: c.maxTokens,
		Messages:  msgs,
		System:    []anthropic.BetaTextBlockParam{{Text: system, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()}},
	}
	if c.effort != "" {
		p.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(c.effort)
	}
	if fallbackModels[c.model] {
		p.Betas = append(p.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		p.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	return p
}

// Errors reported to users. They never include API keys or response bodies.
var (
	ErrRefused  = errors.New("the model declined to answer")
	ErrTooLong  = errors.New("the model ran out of output tokens; raise server.ai.max_tokens")
	ErrNoAnswer = errors.New("the model returned no answer")
)

// describe turns an SDK error into a short message that is safe to show and
// log: status and type only.
func describe(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *anthropic.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("the request to the Claude API timed out")
	case errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &apiErr):
		switch code := apiErr.StatusCode; {
		case code == 401 || code == 403:
			return fmt.Errorf("the Claude API rejected the API key (HTTP %d)", code)
		case code == 429:
			return errors.New("rate limited by the Claude API; try again later")
		case code == 400 || code == 404 || code == 413:
			return fmt.Errorf("the Claude API rejected the request (HTTP %d); check server.ai.model", code)
		case code >= 500:
			return fmt.Errorf("the Claude API is unavailable (HTTP %d)", code)
		default:
			return fmt.Errorf("the Claude API returned HTTP %d", code)
		}
	}
	return errors.New("could not reach the Claude API")
}

// text returns the message's text blocks joined, ignoring thinking.
func text(m *anthropic.BetaMessage) string {
	var b strings.Builder
	for _, block := range m.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(t.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

// spent is the tokens a response cost, cached input included.
func spent(m *anthropic.BetaMessage) int64 {
	u := m.Usage
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens + u.OutputTokens
}

// clean makes untrusted text safe to embed in a prompt: valid UTF-8, no
// control characters except newlines and tabs, no tags that could close the
// data block, and at most n bytes.
func clean(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f:
			return ' '
		case r == '<':
			return '‹'
		case r == '>':
			return '›'
		}
		return r
	}, s)
	return cut(s, n)
}

// cut truncates s to at most n bytes on a rune boundary.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
