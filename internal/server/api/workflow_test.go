package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/ai"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

type fakeAsker struct{ calls int }

func (f *fakeAsker) Ask(_ context.Context, q string) (ai.Answer, error) {
	f.calls++
	if q == "fail" {
		return ai.Answer{}, errors.New("the Claude API is unavailable (HTTP 529)")
	}
	return ai.Answer{Answer: "because " + q, ToolCalls: []ai.ToolCall{}}, nil
}

type fakeSummarizer struct{}

func (fakeSummarizer) Summarize(_ context.Context, inc incidents.Incident) (string, error) {
	return "**What happened.** " + inc.Title, nil
}

type testEnv struct {
	mux                  *http.ServeMux
	admin, viewer, token string
	incID                int64
	asker                *fakeAsker
}

func newTestEnv(t *testing.T, withAI bool) *testEnv {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	au := auth.New(st.Meta)
	env := &testEnv{mux: http.NewServeMux(), asker: &fakeAsker{}}
	for _, u := range []struct {
		email, role string
		out         *string
	}{{"root@x.io", auth.RoleAdmin, &env.admin}, {"vic@x.io", auth.RoleViewer, &env.viewer}} {
		user, err := au.CreateUser(ctx, u.email, "correct horse battery", u.role)
		if err != nil {
			t.Fatal(err)
		}
		if *u.out, _, err = au.CreateSession(ctx, user.ID, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if env.token, _, err = au.CreateToken(ctx, "ci", auth.KindRead); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := incidents.NewManager(st.Meta, st, query.NewEngine(st), config.Default().Server.Incidents, nil, log)
	now := time.Now().UTC().Truncate(time.Second)
	inc := &incidents.Incident{
		Status: incidents.StatusOpen, Severity: "warning", Title: "pay broke",
		StartedAt: now, DetectedAt: now, LastActivity: now, UpdatedAt: now, Services: []string{"pay"}, Signals: []incidents.Signal{},
	}
	if err := mgr.Repo().Save(ctx, inc); err != nil {
		t.Fatal(err)
	}
	env.incID = inc.ID
	a := &API{Auth: au, Store: st, Incidents: mgr.Repo(), IncidentMgr: mgr, Log: log, AIRequestsPerHour: 3}
	if withAI {
		a.AI = AIInfo{Enabled: true, Model: "m", AutoSummaries: true}
		a.Summarizer, a.Asker = fakeSummarizer{}, env.asker
	}
	a.Register(env.mux)
	return env
}

type creds struct{ cookie, bearer string }

func (e *testEnv) do(t *testing.T, method, path string, who creds, body string, ct string) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	r.RemoteAddr = "192.0.2.1:1234"
	if ct != "" {
		r.Header.Set("Content-Type", ct)
	}
	if who.cookie != "" {
		r.AddCookie(&http.Cookie{Name: SessionCookie, Value: who.cookie})
	}
	if who.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+who.bearer)
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

const jsonCT = "application/json"

func TestIncidentWorkflowPermissions(t *testing.T) {
	e := newTestEnv(t, false)
	admin, viewer, token := creds{cookie: e.admin}, creds{cookie: e.viewer}, creds{bearer: e.token}
	base := "/api/v1/incidents/" + jsonNum(e.incID)

	cases := []struct {
		name   string
		who    creds
		path   string
		body   string
		ct     string
		status int
	}{
		{"anonymous", creds{}, base + "/ack", `{}`, jsonCT, 401},
		{"read token can't write", token, base + "/ack", `{}`, jsonCT, 403},
		{"form post refused", viewer, base + "/ack", `{}`, "application/x-www-form-urlencoded", 415},
		{"viewer acks", viewer, base + "/ack", `{}`, jsonCT, 200},
		{"double ack", admin, base + "/ack", `{}`, jsonCT, 409},
		{"viewer notes", viewer, base + "/notes", `{"text":"<script>x</script> looking"}`, jsonCT, 200},
		{"empty note", viewer, base + "/notes", `{"text":""}`, jsonCT, 400},
		{"bad json", viewer, base + "/notes", `{`, jsonCT, 400},
		{"assign unknown user", viewer, base + "/assign", `{"user_id":99}`, jsonCT, 400},
		{"assign", viewer, base + "/assign", `{"user_id":1}`, jsonCT, 200},
		{"unassign", viewer, base + "/assign", `{"user_id":null}`, jsonCT, 200},
		{"bad postmortem", viewer, base + "/postmortem", `{"url":"javascript:alert(1)"}`, jsonCT, 400},
		{"postmortem", viewer, base + "/postmortem", `{"url":"https://wiki.example.com/pm"}`, jsonCT, 200},
		{"viewer can't resolve", viewer, base + "/resolve", `{}`, jsonCT, 403},
		{"admin resolves", admin, base + "/resolve", `{"note":"rolled back"}`, jsonCT, 200},
		{"resolve again", admin, base + "/resolve", `{}`, jsonCT, 409},
		{"viewer can't reopen", viewer, base + "/reopen", `{}`, jsonCT, 403},
		{"admin reopens", admin, base + "/reopen", `{}`, jsonCT, 200},
		{"unknown incident", admin, "/api/v1/incidents/999/ack", `{}`, jsonCT, 404},
		{"bad id", admin, "/api/v1/incidents/x/ack", `{}`, jsonCT, 400},
		{"summary disabled", viewer, base + "/summary", `{}`, jsonCT, 404},
	}
	for _, c := range cases {
		if got, body := e.do(t, http.MethodPost, c.path, c.who, c.body, c.ct); got != c.status {
			t.Errorf("%s: status %d, want %d (%v)", c.name, got, c.status, body)
		}
	}

	code, inc := e.do(t, http.MethodGet, base, token, "", "")
	if code != 200 {
		t.Fatalf("get: %d", code)
	}
	acts, _ := inc["actions"].([]any)
	var kinds []string
	for _, a := range acts {
		m := a.(map[string]any)
		kinds = append(kinds, m["kind"].(string))
		if m["kind"] == "note" && m["body"] != "<script>x</script> looking" {
			t.Errorf("note stored as %q", m["body"])
		}
		if m["kind"] == "ack" && m["actor"] != "vic@x.io" {
			t.Errorf("actor = %v", m["actor"])
		}
	}
	if strings.Join(kinds, ",") != "ack,note,assign,unassign,postmortem,resolve,reopen" {
		t.Errorf("actions = %v", kinds)
	}
	if inc["status"] != "open" || inc["held_open"] != true || inc["postmortem_url"] != "https://wiki.example.com/pm" || inc["acknowledged_by"] != "vic@x.io" {
		t.Errorf("incident = %v", inc)
	}

	if code, out := e.do(t, http.MethodGet, "/api/v1/users", viewer, "", ""); code != 200 || len(out["users"].([]any)) != 2 {
		t.Errorf("users: %d %v", code, out)
	}
	if code, _ := e.do(t, http.MethodGet, "/api/v1/users", token, "", ""); code != 403 {
		t.Errorf("users with token: %d", code)
	}
	if code, out := e.do(t, http.MethodGet, "/api/v1/ai", token, "", ""); code != 200 || out["enabled"] != false {
		t.Errorf("ai info: %d %v", code, out)
	}
	if code, _ := e.do(t, http.MethodPost, "/api/v1/ask", token, `{"question":"q"}`, jsonCT); code != 404 {
		t.Errorf("ask disabled: %d", code)
	}
}

func TestAskAndSummaryEndpoints(t *testing.T) {
	e := newTestEnv(t, true)
	viewer, token := creds{cookie: e.viewer}, creds{bearer: e.token}

	if code, _ := e.do(t, http.MethodPost, "/api/v1/ask", creds{}, `{"question":"q"}`, jsonCT); code != 401 {
		t.Errorf("anonymous ask: %d", code)
	}
	if code, _ := e.do(t, http.MethodPost, "/api/v1/ask", viewer, `{"question":"q"}`, "text/plain"); code != 415 {
		t.Errorf("non-JSON ask: %d", code)
	}
	if code, _ := e.do(t, http.MethodPost, "/api/v1/ask", viewer, `{"question":"  "}`, jsonCT); code != 400 {
		t.Errorf("empty question: %d", code)
	}
	code, out := e.do(t, http.MethodPost, "/api/v1/ask", token, `{"question":"why"}`, jsonCT)
	if code != 200 || out["answer"] != "because why" {
		t.Fatalf("ask: %d %v", code, out)
	}
	if code, out := e.do(t, http.MethodPost, "/api/v1/ask", viewer, `{"question":"fail"}`, jsonCT); code != 502 || !strings.Contains(out["error"].(string), "unavailable") {
		t.Errorf("ask failure: %d %v", code, out)
	}

	// Summary: once per incident per minute, and it counts toward the user's limit.
	base := "/api/v1/incidents/" + jsonNum(e.incID)
	code, out = e.do(t, http.MethodPost, base+"/summary", viewer, `{}`, jsonCT)
	if code != 200 || out["ai_summary"].(map[string]any)["text"] != "**What happened.** pay broke" {
		t.Fatalf("summary: %d %v", code, out)
	}
	if code, _ := e.do(t, http.MethodPost, base+"/summary", viewer, `{}`, jsonCT); code != 429 {
		t.Errorf("summary rate limit: %d", code)
	}
	if code, _ := e.do(t, http.MethodPost, base+"/summary", token, `{}`, jsonCT); code != 403 {
		t.Errorf("summary with token: %d", code)
	}
	// The viewer has used 2 of 3 requests per hour (a question and a summary).
	if code, _ := e.do(t, http.MethodPost, "/api/v1/ask", viewer, `{"question":"again"}`, jsonCT); code != 200 {
		t.Errorf("third request: %d", code)
	}
	if code, _ := e.do(t, http.MethodPost, "/api/v1/ask", viewer, `{"question":"more"}`, jsonCT); code != 429 {
		t.Errorf("user limit: %d", code)
	}
	if e.asker.calls != 3 {
		t.Errorf("asker calls = %d", e.asker.calls)
	}
}

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }
