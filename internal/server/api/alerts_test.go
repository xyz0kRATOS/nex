package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/alerts"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
	"github.com/xyz0kRATOS/nex/internal/server/uptime"
)

type alertsEnv struct {
	mux                  *http.ServeMux
	admin, viewer, token string
	hits                 *atomic.Int32
}

func newAlertsEnv(t *testing.T) *alertsEnv {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	au := auth.New(st.Meta)
	session := func(email, role string) string {
		u, err := au.CreateUser(ctx, email, "a-long-password", role)
		if err != nil {
			t.Fatal(err)
		}
		s, _, err := au.CreateSession(ctx, u.ID, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	env := &alertsEnv{admin: session("admin@x", auth.RoleAdmin), viewer: session("viewer@x", auth.RoleViewer), hits: &atomic.Int32{}}
	env.token, _, err = au.CreateToken(ctx, "ci", auth.KindRead)
	if err != nil {
		t.Fatal(err)
	}
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { env.hits.Add(1) }))
	t.Cleanup(hook.Close)

	engine := query.NewEngine(st)
	al := alerts.New(st.Meta, engine, alerts.Options{Config: config.AlertsConfig{
		NotifyTimeout: config.Duration(2 * time.Second),
		Channels:      map[string]config.ChannelConfig{"yaml": {Type: config.ChannelWebhook, URL: hook.URL + "/secret-path"}},
	}})
	a := &API{Auth: au, Alerts: al, Uptime: uptime.New(st.Meta, al, time.Hour, nil), Log: slog.New(slog.DiscardHandler)}
	env.mux = http.NewServeMux()
	a.Register(env.mux)
	return env
}

func (e *alertsEnv) do(t *testing.T, method, path, session, body string, v any) int {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != "" || method != http.MethodGet {
		// Session writes, DELETE included, must be JSON (CSRF).
		r.Header.Set("Content-Type", "application/json")
	}
	switch {
	case strings.HasPrefix(session, "nexr_"):
		r.Header.Set("Authorization", "Bearer "+session)
	case session != "":
		r.AddCookie(&http.Cookie{Name: SessionCookie, Value: session})
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	if v != nil {
		_ = json.Unmarshal(w.Body.Bytes(), v)
	}
	return w.Code
}

func TestAlertsAuthorization(t *testing.T) {
	e := newAlertsEnv(t)
	channel := `{"name":"ops","type":"slack","url":"https://hooks.slack.com/services/T/B/x"}`
	cases := []struct {
		name, method, path, session, body string
		want                              int
	}{
		{"anonymous read", "GET", "/api/v1/alerts/rules", "", "", 401},
		{"token read", "GET", "/api/v1/alerts/rules", e.token, "", 200},
		{"viewer read", "GET", "/api/v1/uptime/checks", e.viewer, "", 200},
		{"token write", "POST", "/api/v1/alerts/channels", e.token, channel, 401},
		{"viewer write", "POST", "/api/v1/alerts/channels", e.viewer, channel, 403},
		{"viewer delete", "DELETE", "/api/v1/alerts/rules/1", e.viewer, "", 403},
		{"admin write", "POST", "/api/v1/alerts/channels", e.admin, channel, 201},
	}
	for _, c := range cases {
		if got := e.do(t, c.method, c.path, c.session, c.body, nil); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	// Cookie-authenticated writes must be JSON (CSRF).
	r := httptest.NewRequest(http.MethodPost, "/api/v1/alerts/silences", strings.NewReader(`{}`))
	r.Header.Set("Content-Type", "text/plain")
	r.AddCookie(&http.Cookie{Name: SessionCookie, Value: e.admin})
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain write: %d", w.Code)
	}
}

func TestAlertsEndpoints(t *testing.T) {
	e := newAlertsEnv(t)
	var ch alerts.Channel
	if code := e.do(t, "POST", "/api/v1/alerts/channels", e.admin, `{"name":"ops","type":"webhook","url":"https://example.com/hook","secret":"s"}`, &ch); code != 201 {
		t.Fatalf("create channel: %d", code)
	}
	if ch.URL != config.RedactedValue || ch.Secret != config.RedactedValue || !ch.Enabled {
		t.Errorf("channel = %+v", ch)
	}
	var list struct{ Channels []alerts.Channel }
	e.do(t, "GET", "/api/v1/alerts/channels", e.viewer, "", &list)
	if len(list.Channels) != 2 || strings.Contains(list.Channels[1].URL, "secret-path") || strings.Contains(list.Channels[0].URL, "secret-path") {
		t.Fatalf("channels = %+v", list.Channels)
	}
	if code := e.do(t, "POST", "/api/v1/alerts/channels", e.admin, `{"name":"ops","type":"webhook","url":"https://example.com/x"}`, nil); code != 409 {
		t.Errorf("duplicate channel: %d", code)
	}
	if code := e.do(t, "PUT", "/api/v1/alerts/channels/yaml", e.admin, `{"type":"webhook","url":"https://example.com/x"}`, nil); code != 400 {
		t.Errorf("edit config channel: %d", code)
	}

	// Test notification: the config channel posts to the local hook. The
	// service isn't running, but tests are sent synchronously.
	var res struct {
		OK    bool
		Error string
	}
	if code := e.do(t, "POST", "/api/v1/alerts/channels/yaml/test", e.admin, `{}`, &res); code != 200 || !res.OK || e.hits.Load() != 1 {
		t.Fatalf("test channel: %d %+v hits=%d", code, res, e.hits.Load())
	}
	if code := e.do(t, "POST", "/api/v1/alerts/channels/nope/test", e.admin, `{}`, nil); code != 404 {
		t.Errorf("test unknown channel: %d", code)
	}

	var rule alerts.RuleView
	body := `{"name":"slow checkout","kind":"red","service":"checkout","signal":"p95","op":">","threshold":500,"window":"5m","for":"2m","channels":["ops"]}`
	if code := e.do(t, "POST", "/api/v1/alerts/rules", e.admin, body, &rule); code != 201 {
		t.Fatalf("create rule: %d", code)
	}
	if !rule.Enabled || rule.Condition != "p95 of checkout > 500 ms over 5m" || rule.For.Std() != 2*time.Minute {
		t.Errorf("rule = %+v", rule)
	}
	var errBody struct{ Error string }
	if code := e.do(t, "POST", "/api/v1/alerts/rules", e.admin, `{"name":"x","kind":"red","signal":"p95","op":">","channels":["missing"]}`, &errBody); code != 400 || !strings.Contains(errBody.Error, "missing") {
		t.Errorf("unknown channel: %d %q", code, errBody.Error)
	}
	if code := e.do(t, "PUT", "/api/v1/alerts/rules/"+itoa(rule.ID), e.admin, strings.Replace(body, `"threshold":500`, `"threshold":800,"enabled":false`, 1), &rule); code != 200 || rule.Enabled || rule.Threshold != 800 {
		t.Errorf("update rule: %d %+v", code, rule)
	}
	var preview struct {
		Samples   []alerts.Sample
		Condition string
	}
	if code := e.do(t, "POST", "/api/v1/alerts/rules/preview", e.admin, `{"name":"p","kind":"log","query":"level:error","op":">","threshold":0}`, &preview); code != 200 || len(preview.Samples) != 1 {
		t.Errorf("preview: %d %+v", code, preview)
	}
	if code := e.do(t, "GET", "/api/v1/alerts/rules/abc", e.admin, "", nil); code != 400 {
		t.Errorf("bad id: %d", code)
	}
	if code := e.do(t, "DELETE", "/api/v1/alerts/rules/"+itoa(rule.ID), e.admin, "", nil); code != 204 {
		t.Errorf("delete rule: %d", code)
	}
	if code := e.do(t, "GET", "/api/v1/alerts/rules/"+itoa(rule.ID), e.admin, "", nil); code != 404 {
		t.Errorf("deleted rule: %d", code)
	}

	var sil alerts.Silence
	if code := e.do(t, "POST", "/api/v1/alerts/silences", e.admin, `{"comment":"deploy","service":"checkout","ends_at":"2099-01-01T00:00:00Z"}`, &sil); code != 201 || sil.CreatedBy != "admin@x" {
		t.Fatalf("create silence: %d %+v", code, sil)
	}
	var sils struct {
		Silences []struct {
			ID     int64
			Active bool
		}
	}
	e.do(t, "GET", "/api/v1/alerts/silences", e.viewer, "", &sils)
	if len(sils.Silences) != 1 || !sils.Silences[0].Active {
		t.Errorf("silences = %+v", sils)
	}
	if code := e.do(t, "DELETE", "/api/v1/alerts/silences/"+itoa(sil.ID), e.admin, "", nil); code != 204 {
		t.Errorf("delete silence: %d", code)
	}

	var chk uptime.CheckView
	if code := e.do(t, "POST", "/api/v1/uptime/checks", e.admin, `{"name":"db","type":"tcp","target":"127.0.0.1:1","channels":["ops"]}`, &chk); code != 201 || chk.Status != uptime.StatusPending {
		t.Fatalf("create check: %d %+v", code, chk)
	}
	var hist struct{ Points, Failures []any }
	if code := e.do(t, "GET", "/api/v1/uptime/checks/"+itoa(chk.ID)+"/results", e.viewer, "", &hist); code != 200 || hist.Points == nil {
		t.Errorf("results: %d %+v", code, hist)
	}
	var firing struct {
		Rules  []any
		Uptime []any
	}
	if code := e.do(t, "GET", "/api/v1/alerts/firing", e.viewer, "", &firing); code != 200 || firing.Rules == nil || firing.Uptime == nil {
		t.Errorf("firing: %d %+v", code, firing)
	}
	var log struct{ Notifications []alerts.Notification }
	e.do(t, "GET", "/api/v1/alerts/notifications", e.viewer, "", &log)
	if len(log.Notifications) != 1 || log.Notifications[0].Status != alerts.StatusSent {
		t.Errorf("log = %+v", log)
	}
	if code := e.do(t, "DELETE", "/api/v1/uptime/checks/"+itoa(chk.ID), e.admin, "", nil); code != 204 {
		t.Errorf("delete check: %d", code)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
