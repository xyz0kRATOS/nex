package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// colors per state/severity (hex RGB).
func color(ev Event) int {
	switch {
	case ev.Kind == KindTest:
		return 0x4f7cff
	case !ev.Firing():
		return 0x2eb67d
	case ev.Severity == SeverityCritical:
		return 0xe01e5a
	case ev.Severity == SeverityWarning:
		return 0xecb22e
	}
	return 0x36c5f0
}

func hexColor(ev Event) string { return "#" + strconv.FormatInt(int64(color(ev))|1<<24, 16)[1:] }

// truncate cuts s to at most n runes, marking the cut.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// fields lists the event's details, including severity and services.
func fields(ev Event) []Field {
	out := make([]Field, 0, len(ev.Fields)+2)
	if ev.Severity != "" {
		out = append(out, Field{"Severity", ev.Severity})
	}
	if len(ev.Services) > 0 {
		out = append(out, Field{"Services", strings.Join(ev.Services, ", ")})
	}
	return append(out, ev.Fields...)
}

// ------------------------------------------------------------------ Slack ---

// slackEscape escapes Slack's control characters so text from telemetry
// (service names, log messages) can't produce @channel mentions or links.
func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func slackPayload(ev Event) map[string]any {
	att := map[string]any{
		"color":    hexColor(ev),
		"title":    slackEscape(truncate(ev.heading(), 250)),
		"fallback": slackEscape(truncate(ev.heading(), 250)),
		"ts":       ev.Time.Unix(),
		"footer":   "nex",
	}
	if ev.URL != "" {
		att["title_link"] = ev.URL
	}
	if ev.Summary != "" {
		att["text"] = slackEscape(truncate(ev.Summary, 3000))
	}
	var fs []map[string]any
	for _, f := range fields(ev) {
		fs = append(fs, map[string]any{"title": slackEscape(f.Name), "value": slackEscape(truncate(f.Value, 500)), "short": len(f.Value) < 40})
	}
	if fs != nil {
		att["fields"] = fs
	}
	return map[string]any{"text": slackEscape(truncate(ev.heading(), 250)), "attachments": []any{att}}
}

// ---------------------------------------------------------------- Discord ---

func discordPayload(ev Event) map[string]any {
	embed := map[string]any{
		"title":     truncate(ev.heading(), 256),
		"color":     color(ev),
		"timestamp": ev.Time.UTC().Format(time.RFC3339),
		"footer":    map[string]any{"text": "nex"},
	}
	if ev.URL != "" {
		embed["url"] = ev.URL
	}
	if ev.Summary != "" {
		embed["description"] = truncate(ev.Summary, 4000)
	}
	var fs []map[string]any
	for i, f := range fields(ev) {
		if i == 25 { // Discord's limit
			break
		}
		fs = append(fs, map[string]any{"name": truncate(f.Name, 256), "value": truncate(f.Value, 1024), "inline": len(f.Value) < 40})
	}
	if fs != nil {
		embed["fields"] = fs
	}
	return map[string]any{
		"username": "nex",
		"embeds":   []any{embed},
		// Never ping anyone from telemetry-derived text (@everyone, roles).
		"allowed_mentions": map[string]any{"parse": []string{}},
	}
}

// ------------------------------------------------------------------ Teams ---

// teamsPayload is an Adaptive Card message, accepted by Teams Workflows
// ("When a Teams webhook request is received") and legacy incoming webhooks.
func teamsPayload(ev Event) map[string]any {
	tone := "Good"
	if ev.Firing() && ev.Kind != KindTest {
		tone = "Attention"
	}
	body := []any{
		map[string]any{"type": "TextBlock", "text": truncate(ev.heading(), 300), "weight": "Bolder", "size": "Medium", "wrap": true, "color": tone},
	}
	if ev.Summary != "" {
		body = append(body, map[string]any{"type": "TextBlock", "text": truncate(ev.Summary, 3000), "wrap": true})
	}
	var facts []map[string]string
	for _, f := range fields(ev) {
		facts = append(facts, map[string]string{"title": f.Name, "value": truncate(f.Value, 500)})
	}
	if facts != nil {
		body = append(body, map[string]any{"type": "FactSet", "facts": facts})
	}
	card := map[string]any{
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":    "AdaptiveCard",
		"version": "1.4",
		"body":    body,
	}
	if ev.URL != "" {
		card["actions"] = []any{map[string]any{"type": "Action.OpenUrl", "title": "Open in nex", "url": ev.URL}}
	}
	return map[string]any{
		"type": "message",
		"attachments": []any{map[string]any{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"content":     card,
		}},
	}
}

// -------------------------------------------------------------- PagerDuty ---

func pagerDutyPayload(routingKey string, ev Event) map[string]any {
	// Dedup keys are at most 255 characters.
	dedup := truncate("nex:"+ev.Key, 255)
	if ev.Kind == KindTest {
		dedup = "nex:test:" + strconv.FormatInt(ev.Time.UnixNano(), 36)
	}
	if !ev.Firing() {
		return map[string]any{"routing_key": routingKey, "event_action": "resolve", "dedup_key": dedup}
	}
	sev := ev.Severity
	if sev != SeverityCritical && sev != SeverityWarning {
		sev = SeverityInfo
	}
	details := map[string]string{}
	for _, f := range fields(ev) {
		details[f.Name] = f.Value
	}
	if ev.Summary != "" {
		details["Summary"] = ev.Summary
	}
	payload := map[string]any{
		"summary":        truncate(ev.Title, 1024),
		"source":         "nex",
		"severity":       sev,
		"timestamp":      ev.Time.UTC().Format(time.RFC3339),
		"class":          ev.Kind,
		"custom_details": details,
	}
	if len(ev.Services) > 0 {
		payload["component"] = ev.Services[0]
	}
	out := map[string]any{
		"routing_key": routingKey, "event_action": "trigger", "dedup_key": dedup,
		"payload": payload, "client": "nex",
	}
	if ev.URL != "" {
		out["client_url"] = ev.URL
		out["links"] = []any{map[string]string{"href": ev.URL, "text": "Open in nex"}}
	}
	return out
}

// ---------------------------------------------------------------- Webhook ---

// WebhookBody is the generic webhook's JSON document.
type WebhookBody struct {
	Version int `json:"version"`
	Event
}

// Webhook signature headers.
const (
	HeaderTimestamp = "X-Nex-Timestamp"
	HeaderSignature = "X-Nex-Signature"
)

// webhookRequest returns the body and headers. With a secret, the signature
// is "sha256=" + hex(HMAC-SHA256(secret, timestamp + "." + body)); the
// receiver should recompute it and reject old timestamps (replays).
func webhookRequest(secret string, ev Event, now time.Time) ([]byte, http.Header) {
	body, _ := json.Marshal(WebhookBody{Version: 1, Event: ev})
	hdr := http.Header{}
	hdr.Set("X-Nex-Event", ev.Kind+"."+ev.State)
	if secret != "" {
		ts := strconv.FormatInt(now.Unix(), 10)
		hdr.Set(HeaderTimestamp, ts)
		hdr.Set(HeaderSignature, Sign(secret, ts, body))
	}
	return body, hdr
}

// Sign computes a webhook signature.
func Sign(secret, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp))
	m.Write([]byte{'.'})
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}
