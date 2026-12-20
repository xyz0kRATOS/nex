package api

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

type adminEnv struct {
	*testEnv
	au      *auth.Auth
	audit   *audit.Log
	rootID  int64
	vicID   int64
	ingest  string
	metaRaw func(t *testing.T) string // every audit_log row as text
}

const (
	cfgAPIKey  = "sk-ant-api-key-value-0000"
	cfgHook    = "https://hooks.slack.com/services/T000/B000/hook-secret-1111"
	cfgSMTP    = "smtp-password-2222"
	cfgBootPW  = "bootstrap-password-3333"
	cfgWHSign  = "webhook-signing-4444"
	cfgPDRoute = "pagerduty-routing-5555"
)

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	au := auth.New(st.Meta)
	env := &adminEnv{testEnv: &testEnv{mux: http.NewServeMux()}, au: au, audit: audit.New(st.Meta)}
	for _, u := range []struct {
		email, role string
		out         *string
		id          *int64
	}{{"root@x.io", auth.RoleAdmin, &env.admin, &env.rootID}, {"vic@x.io", auth.RoleViewer, &env.viewer, &env.vicID}} {
		user, err := au.CreateUser(ctx, u.email, "correct horse battery", u.role)
		if err != nil {
			t.Fatal(err)
		}
		*u.id = user.ID
		if *u.out, _, err = au.CreateSession(ctx, user.ID, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if env.token, _, err = au.CreateToken(ctx, "ci", auth.KindRead); err != nil {
		t.Fatal(err)
	}
	if env.ingest, _, err = au.CreateToken(ctx, "agent", auth.KindIngest); err != nil {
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

	cfg := config.Default()
	cfg.Server.AI.APIKey = cfgAPIKey
	cfg.Server.Auth.OIDC.ClientSecret = "oidc-client-secret-0000"
	cfg.Server.Auth.BootstrapAdminPassword = cfgBootPW
	cfg.Server.Alerts.Channels = map[string]config.ChannelConfig{
		"ops":  {Type: config.ChannelSlack, URL: cfgHook},
		"mail": {Type: config.ChannelEmail, SMTPHost: "smtp.x.io", Password: cfgSMTP},
		"hook": {Type: config.ChannelWebhook, URL: "https://example.com/in", Secret: cfgWHSign},
		"pd":   {Type: config.ChannelPagerDuty, RoutingKey: cfgPDRoute},
	}
	a := &API{
		Auth: au, Store: st, Incidents: mgr.Repo(), IncidentMgr: mgr, Log: log, Audit: env.audit,
		Config: cfg, ConfigSource: "/etc/nex/nex.yaml",
		Status: func() map[string]any { return map[string]any{"uptime_seconds": 5} },
	}
	a.Register(env.mux)
	env.metaRaw = func(t *testing.T) string {
		t.Helper()
		rows, err := st.Meta.Query(`SELECT actor_kind, actor, ip, action, target_type, target_id, details, outcome FROM audit_log`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			cols := make([]string, 8)
			ptrs := make([]any, 8)
			for i := range cols {
				ptrs[i] = &cols[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			b.WriteString(strings.Join(cols, "|") + "\n")
		}
		return b.String()
	}
	return env
}

func (e *adminEnv) entries(t *testing.T, f audit.Filter) []audit.Entry {
	t.Helper()
	p, err := e.audit.List(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	return p.Entries
}

func TestAdminAuthz(t *testing.T) {
	e := newAdminEnv(t)
	admin, viewer := creds{cookie: e.admin}, creds{cookie: e.viewer}
	read, ingest := creds{bearer: e.token}, creds{bearer: e.ingest}
	routes := []struct{ method, path, body string }{
		{"GET", "/api/v1/admin/users", ""},
		{"POST", "/api/v1/admin/users", `{"email":"n@x.io"}`},
		{"DELETE", "/api/v1/admin/users/2", `{}`},
		{"PUT", "/api/v1/admin/users/2/role", `{"role":"admin"}`},
		{"POST", "/api/v1/admin/users/2/reset-password", `{}`},
		{"POST", "/api/v1/admin/users/2/revoke-sessions", `{}`},
		{"GET", "/api/v1/admin/tokens", ""},
		{"POST", "/api/v1/admin/tokens", `{"name":"x","kind":"read"}`},
		{"PUT", "/api/v1/admin/tokens/2/rates", `{"logs":5}`},
		{"DELETE", "/api/v1/admin/tokens/1", `{}`},
		{"GET", "/api/v1/admin/audit", ""},
		{"GET", "/api/v1/admin/settings", ""},
	}
	for _, rt := range routes {
		name := rt.method + " " + rt.path
		if code, _ := e.do(t, rt.method, rt.path, creds{}, rt.body, jsonCT); code != 401 {
			t.Errorf("%s anonymous: %d, want 401", name, code)
		}
		if code, _ := e.do(t, rt.method, rt.path, viewer, rt.body, jsonCT); code != 403 {
			t.Errorf("%s viewer: %d, want 403", name, code)
		}
		if code, _ := e.do(t, rt.method, rt.path, read, rt.body, jsonCT); code != 403 {
			t.Errorf("%s read token: %d, want 403", name, code)
		}
		if code, _ := e.do(t, rt.method, rt.path, ingest, rt.body, jsonCT); code != 403 {
			t.Errorf("%s ingest token: %d, want 403", name, code)
		}
		if rt.method != "GET" {
			// Cookie writes without a JSON content type are refused (CSRF).
			for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
				if code, _ := e.do(t, rt.method, rt.path, admin, rt.body, ct); code != 415 {
					t.Errorf("%s admin with Content-Type %q: %d, want 415", name, ct, code)
				}
			}
		}
	}
	// Nothing changed: still two users, the read token still works.
	if us, _ := e.au.ListUsers(context.Background()); len(us) != 2 {
		t.Errorf("users changed: %v", us)
	}
	if code, _ := e.do(t, "GET", "/api/v1/auth/me", read, "", ""); code != 200 {
		t.Errorf("read token revoked by a refused request: %d", code)
	}
	// The viewer's attempts were recorded as denied; GETs are not recorded.
	denied := e.entries(t, audit.Filter{Outcome: audit.OutcomeDenied})
	if len(denied) != 8 {
		t.Errorf("%d denied entries, want 8 (one per write route)", len(denied))
	}
	for _, d := range denied {
		if d.Actor != "vic@x.io" || d.Action != audit.ActionAdminRequest || d.IP != "192.0.2.1" {
			t.Errorf("denied entry: %+v", d)
		}
	}
}

func TestAdminUsers(t *testing.T) {
	e := newAdminEnv(t)
	admin := creds{cookie: e.admin}

	code, out := e.do(t, "GET", "/api/v1/admin/users", admin, "", "")
	if code != 200 || len(out["users"].([]any)) != 2 {
		t.Fatalf("list: %d %v", code, out)
	}
	first := out["users"].([]any)[0].(map[string]any)
	if first["email"] != "root@x.io" || first["sessions"] != float64(1) || first["created_at"] == nil {
		t.Errorf("user row: %v", first)
	}

	// Create with a generated password; it is returned once and works.
	code, out = e.do(t, "POST", "/api/v1/admin/users", admin, `{"email":"New@X.io","role":"viewer"}`, jsonCT)
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	pw, _ := out["password"].(string)
	newID := int64(out["user"].(map[string]any)["id"].(float64))
	if len(pw) != 20 {
		t.Fatalf("generated password %q", pw)
	}
	if _, err := e.au.Login(context.Background(), "new@x.io", pw); err != nil {
		t.Fatal("generated password doesn't work")
	}
	if code, _ := e.do(t, "POST", "/api/v1/admin/users", admin, `{"email":"new@x.io"}`, jsonCT); code != 409 {
		t.Errorf("duplicate email: %d", code)
	}
	if code, _ := e.do(t, "POST", "/api/v1/admin/users", admin, `{"email":"p@x.io","password":"short"}`, jsonCT); code != 400 {
		t.Errorf("short password: %d", code)
	}
	code, out = e.do(t, "POST", "/api/v1/admin/users", admin, `{"email":"p@x.io","password":"a chosen password"}`, jsonCT)
	if code != 201 || out["password"] != nil {
		t.Errorf("chosen password echoed or refused: %d %v", code, out)
	}

	idPath := func(id int64, suffix string) string {
		return "/api/v1/admin/users/" + strconv.FormatInt(id, 10) + suffix
	}
	// Guards: no self-deletion, last admin stays.
	if code, _ := e.do(t, "DELETE", idPath(e.rootID, ""), admin, `{}`, jsonCT); code != 400 {
		t.Errorf("self delete: %d", code)
	}
	if code, out := e.do(t, "PUT", idPath(e.rootID, "/role"), admin, `{"role":"viewer"}`, jsonCT); code != 409 {
		t.Errorf("demote last admin: %d %v", code, out)
	}
	if code, _ := e.do(t, "PUT", idPath(e.vicID, "/role"), admin, `{"role":"root"}`, jsonCT); code != 400 {
		t.Errorf("bad role: %d", code)
	}
	if code, _ := e.do(t, "DELETE", idPath(999, ""), admin, `{}`, jsonCT); code != 404 {
		t.Errorf("unknown user: %d", code)
	}
	if code, _ := e.do(t, "DELETE", "/api/v1/admin/users/abc", admin, `{}`, jsonCT); code != 400 {
		t.Errorf("bad id: %d", code)
	}

	// Promote vic, who can now act as admin; root can then be demoted.
	if code, out := e.do(t, "PUT", idPath(e.vicID, "/role"), admin, `{"role":"admin"}`, jsonCT); code != 200 || out["role"] != "admin" {
		t.Fatalf("promote: %d %v", code, out)
	}
	if code, _ := e.do(t, "GET", "/api/v1/admin/users", creds{cookie: e.viewer}, "", ""); code != 200 {
		t.Errorf("promoted session not admin: %d", code)
	}

	// Revoke sessions and reset password.
	code, out = e.do(t, "POST", idPath(e.vicID, "/revoke-sessions"), admin, `{}`, jsonCT)
	if code != 200 || out["revoked"] != float64(1) {
		t.Errorf("revoke sessions: %d %v", code, out)
	}
	if code, _ := e.do(t, "GET", "/api/v1/admin/users", creds{cookie: e.viewer}, "", ""); code != 401 {
		t.Errorf("revoked session still works: %d", code)
	}
	code, out = e.do(t, "POST", idPath(newID, "/reset-password"), admin, `{}`, jsonCT)
	newPW, _ := out["password"].(string)
	if code != 200 || len(newPW) != 20 || newPW == pw {
		t.Fatalf("reset: %d %v", code, out)
	}
	if code, _ := e.do(t, "DELETE", idPath(newID, ""), admin, `{}`, jsonCT); code != 204 {
		t.Errorf("delete: %d", code)
	}

	// The audit log has the specific actions, no generic duplicates, and
	// none of the passwords.
	want := map[string]int{
		audit.ActionUserCreate: 4, audit.ActionUserDelete: 2, audit.ActionUserRole: 2,
		audit.ActionUserSessionsRevoke: 1, audit.ActionUserPasswordReset: 1,
		// Refused before the handler knew the user: bad role, unknown user, bad id.
		audit.ActionAdminRequest: 3,
	}
	got := map[string]int{}
	for _, en := range e.entries(t, audit.Filter{}) {
		got[en.Action]++
		if en.ActorKind != audit.ActorUser || en.Actor != "root@x.io" {
			t.Errorf("actor: %+v", en)
		}
		if en.Action == audit.ActionAdminRequest && en.Outcome != audit.OutcomeFailure {
			t.Errorf("refused request recorded as %s", en.Outcome)
		}
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s recorded %d times, want %d (all: %v)", k, got[k], n, got)
		}
	}
	raw := e.metaRaw(t)
	for _, s := range []string{pw, newPW, "a chosen password"} {
		if strings.Contains(raw, s) {
			t.Errorf("password %q in the audit log:\n%s", s, raw)
		}
	}
	last := e.entries(t, audit.Filter{Action: audit.ActionUserRole, Outcome: audit.OutcomeFailure})
	if len(last) != 1 || last[0].Details["error"] != auth.ErrLastAdmin.Error() {
		t.Errorf("last-admin refusal not recorded: %+v", last)
	}
}

func TestAdminTokens(t *testing.T) {
	e := newAdminEnv(t)
	admin := creds{cookie: e.admin}

	var secrets []string
	for _, body := range []string{
		`{"name":"web","kind":"ingest","rates":{"logs":100,"spans":0,"points":-1,"bytes":0}}`,
		`{"name":"grafana","kind":"read"}`,
		`{"name":"shop","kind":"browser","service":"shop-web","origins":["https://shop.example.com"]}`,
	} {
		code, out := e.do(t, "POST", "/api/v1/admin/tokens", admin, body, jsonCT)
		if code != 201 {
			t.Fatalf("create %s: %d %v", body, code, out)
		}
		secrets = append(secrets, out["secret"].(string))
	}
	if !strings.HasPrefix(secrets[0], "nexi_") || !strings.HasPrefix(secrets[1], "nexr_") || !strings.HasPrefix(secrets[2], "nexb_") {
		t.Fatalf("secrets %v", secrets)
	}
	for _, bad := range []string{
		`{"name":"x","kind":"admin"}`,
		`{"name":"","kind":"read"}`,
		`{"name":"x","kind":"read","rates":{"logs":5}}`,
		`{"name":"x","kind":"ingest","rates":{"logs":-5}}`,
		`{"name":"x","kind":"ingest","origins":["https://a.io"]}`,
		`{"name":"x","kind":"browser","origins":["not a url"]}`,
	} {
		if code, _ := e.do(t, "POST", "/api/v1/admin/tokens", admin, bad, jsonCT); code != 400 {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}

	code, out := e.do(t, "GET", "/api/v1/admin/tokens", admin, "", "")
	toks := out["tokens"].([]any)
	if code != 200 || len(toks) != 5 {
		t.Fatalf("list: %d %v", code, out)
	}
	web := toks[2].(map[string]any) // newest first: shop, grafana, web, agent, ci
	if web["name"] != "web" || web["rates"].(map[string]any)["logs"] != float64(100) {
		t.Errorf("web token: %v", web)
	}
	webID := strconv.FormatInt(int64(web["id"].(float64)), 10)
	shopID := strconv.FormatInt(int64(toks[0].(map[string]any)["id"].(float64)), 10)
	if strings.Contains(e.bodyOf(t, "GET", "/api/v1/admin/tokens", admin), secrets[0]) {
		t.Error("list shows a secret")
	}

	if code, out := e.do(t, "PUT", "/api/v1/admin/tokens/"+webID+"/rates", admin, `{"logs":-1,"spans":50,"points":0,"bytes":1048576}`, jsonCT); code != 200 ||
		out["rates"].(map[string]any)["spans"] != float64(50) {
		t.Errorf("set rates: %d %v", code, out)
	}
	if code, _ := e.do(t, "PUT", "/api/v1/admin/tokens/"+shopID+"/rates", admin, `{"logs":5}`, jsonCT); code != 400 {
		t.Errorf("rates on a browser token: %d", code)
	}
	if code, _ := e.do(t, "PUT", "/api/v1/admin/tokens/99/rates", admin, `{"logs":5}`, jsonCT); code != 404 {
		t.Errorf("rates on unknown token: %d", code)
	}

	if code, _ := e.do(t, "DELETE", "/api/v1/admin/tokens/"+webID, admin, `{}`, jsonCT); code != 204 {
		t.Errorf("revoke: %d", code)
	}
	if code, _ := e.do(t, "DELETE", "/api/v1/admin/tokens/"+webID, admin, `{}`, jsonCT); code != 409 {
		t.Errorf("revoke twice: %d", code)
	}
	if code, _ := e.do(t, "PUT", "/api/v1/admin/tokens/"+webID+"/rates", admin, `{"logs":5}`, jsonCT); code != 409 {
		t.Errorf("rates on revoked token: %d", code)
	}
	// Revocation applies at once on this server (the verify cache is cleared).
	if _, err := e.au.Verify(context.Background(), secrets[0], auth.KindIngest); err == nil {
		t.Error("revoked token still verifies")
	}

	got := map[string]int{}
	for _, en := range e.entries(t, audit.Filter{Outcome: audit.OutcomeSuccess}) {
		got[en.Action]++
	}
	if got[audit.ActionTokenCreate] != 3 || got[audit.ActionTokenRates] != 1 || got[audit.ActionTokenRevoke] != 1 {
		t.Errorf("token audit entries: %v", got)
	}
	raw := e.metaRaw(t)
	for _, s := range secrets {
		if strings.Contains(raw, s) || strings.Contains(raw, s[9:]) {
			t.Errorf("token secret in the audit log:\n%s", raw)
		}
	}
	if !strings.Contains(raw, secrets[0][:9]) {
		t.Errorf("token prefix not recorded:\n%s", raw)
	}
}

func (e *adminEnv) bodyOf(t *testing.T, method, path string, who creds) string {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = "192.0.2.1:1234"
	if who.cookie != "" {
		r.AddCookie(&http.Cookie{Name: SessionCookie, Value: who.cookie})
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	return w.Body.String()
}

func TestAuditLoginLogoutAndGenericHook(t *testing.T) {
	e := newAdminEnv(t)
	admin := creds{cookie: e.admin}

	if code, _ := e.do(t, "POST", "/api/v1/auth/login", creds{}, `{"email":"root@x.io","password":"wrong password 123"}`, jsonCT); code != 401 {
		t.Fatalf("bad login: %d", code)
	}
	if code, _ := e.do(t, "POST", "/api/v1/auth/login", creds{}, `{"email":"Root@x.io","password":"correct horse battery"}`, jsonCT); code != 200 {
		t.Fatalf("login: %d", code)
	}
	if code, _ := e.do(t, "POST", "/api/v1/auth/logout", creds{cookie: e.viewer}, ``, ""); code != 204 {
		t.Fatalf("logout: %d", code)
	}

	// A mutating admin route without its own audit entry is recorded
	// generically, without the body.
	path := "/api/v1/incidents/" + strconv.FormatInt(e.incID, 10) + "/resolve"
	body := `{"note":"done","password":"body-secret-9999","token":"nexr_abcdefghijklmnopqrstuvwxyzABCDEF"}`
	if code, out := e.do(t, "POST", path, admin, body, jsonCT); code != 200 {
		t.Fatalf("resolve: %d %v", code, out)
	}
	if code, _ := e.do(t, "POST", path, admin, `{}`, jsonCT); code != 409 {
		t.Fatalf("resolve twice: want 409, got %d", code)
	}

	logins := e.entries(t, audit.Filter{Action: audit.ActionLogin})
	if len(logins) != 2 {
		t.Fatalf("login entries: %+v", logins)
	}
	ok, bad := logins[0], logins[1]
	if ok.Outcome != audit.OutcomeSuccess || ok.ActorKind != audit.ActorUser || ok.Actor != "root@x.io" || ok.ActorID != e.rootID || ok.IP != "192.0.2.1" {
		t.Errorf("login success: %+v", ok)
	}
	if bad.Outcome != audit.OutcomeFailure || bad.ActorKind != audit.ActorAnonymous || bad.Actor != "root@x.io" {
		t.Errorf("login failure: %+v", bad)
	}
	if out := e.entries(t, audit.Filter{Action: audit.ActionLogout}); len(out) != 1 || out[0].Actor != "vic@x.io" {
		t.Errorf("logout: %+v", out)
	}

	gen := e.entries(t, audit.Filter{Action: audit.ActionAdminRequest})
	if len(gen) != 2 {
		t.Fatalf("generic entries: %+v", gen)
	}
	g := gen[1]
	if g.Details["method"] != "POST" || g.Details["route"] != "POST /api/v1/incidents/{id}/resolve" || g.Details["status"] != float64(200) ||
		g.TargetType != "incidents" || g.TargetID != strconv.FormatInt(e.incID, 10) || g.Outcome != audit.OutcomeSuccess {
		t.Errorf("generic entry: %+v", g)
	}
	if gen[0].Outcome != audit.OutcomeFailure || gen[0].Details["status"] != float64(409) {
		t.Errorf("failed request entry: %+v", gen[0])
	}
	raw := e.metaRaw(t)
	for _, s := range []string{"wrong password", "correct horse", "body-secret", "nexr_abcdef", `"note"`} {
		if strings.Contains(raw, s) {
			t.Errorf("%q in the audit log:\n%s", s, raw)
		}
	}
}

func TestAdminAuditAPI(t *testing.T) {
	e := newAdminEnv(t)
	admin := creds{cookie: e.admin}
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	for i := range 25 {
		action := audit.ActionTokenCreate
		if i%5 == 0 {
			action = audit.ActionUserDelete
		}
		if err := e.audit.Record(ctx, audit.Entry{
			TS: base.Add(time.Duration(i) * time.Minute), ActorKind: audit.ActorUser,
			Actor: "root@x.io", Action: action, TargetID: "=cmd|' /C calc'!A0", Details: map[string]any{"n": i},
		}); err != nil {
			t.Fatal(err)
		}
	}
	code, out := e.do(t, "GET", "/api/v1/admin/audit?limit=10", admin, "", "")
	if code != 200 || len(out["entries"].([]any)) != 10 || out["next_cursor"] == nil {
		t.Fatalf("page 1: %d %v", code, out)
	}
	cur := strconv.FormatInt(int64(out["next_cursor"].(float64)), 10)
	_, out = e.do(t, "GET", "/api/v1/admin/audit?limit=10&cursor="+cur, admin, "", "")
	if n := len(out["entries"].([]any)); n != 10 {
		t.Errorf("page 2: %d entries", n)
	}
	_, out = e.do(t, "GET", "/api/v1/admin/audit?action=user", admin, "", "")
	if n := len(out["entries"].([]any)); n != 5 {
		t.Errorf("action filter: %d entries", n)
	}
	// Entries are 60..36 minutes old.
	_, out = e.do(t, "GET", "/api/v1/admin/audit?since=now-45m&actor=ROOT", admin, "", "")
	if n := len(out["entries"].([]any)); n < 9 || n > 10 { // minute boundaries
		t.Errorf("since filter: %d entries", n)
	}
	_, out = e.do(t, "GET", "/api/v1/admin/audit?actor=nobody", admin, "", "")
	if n := len(out["entries"].([]any)); n != 0 {
		t.Errorf("actor filter: %d entries", n)
	}
	for _, q := range []string{"since=yesterday", "until=x", "cursor=-1", "format=xml"} {
		if code, _ := e.do(t, "GET", "/api/v1/admin/audit?"+q, admin, "", ""); code != 400 {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}

	csvBody := e.bodyOf(t, "GET", "/api/v1/admin/audit?format=csv&action=token", admin)
	recs, err := csv.NewReader(strings.NewReader(csvBody)).ReadAll()
	if err != nil {
		t.Fatalf("csv: %v\n%s", err, csvBody)
	}
	if len(recs) != 21 || recs[0][6] != "action" || recs[1][6] != audit.ActionTokenCreate {
		t.Fatalf("csv rows %d: %v", len(recs), recs[:2])
	}
	if recs[1][8] != "'=cmd|' /C calc'!A0" {
		t.Errorf("formula not neutralised: %q", recs[1][8])
	}
	jsonBody := e.bodyOf(t, "GET", "/api/v1/admin/audit?format=json", admin)
	var arr []audit.Entry
	if err := json.Unmarshal([]byte(jsonBody), &arr); err != nil || len(arr) != 25 {
		t.Fatalf("json export: %v %d\n%s", err, len(arr), jsonBody[:min(200, len(jsonBody))])
	}
}

func TestAdminSettingsRedacted(t *testing.T) {
	e := newAdminEnv(t)
	body := e.bodyOf(t, "GET", "/api/v1/admin/settings", creds{cookie: e.admin})
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{cfgAPIKey, "oidc-client-secret-0000", cfgHook, "hook-secret", cfgSMTP, cfgBootPW, cfgWHSign, cfgPDRoute} {
		if strings.Contains(body, s) {
			t.Errorf("secret %q in settings", s)
		}
	}
	srv := out["config"].(map[string]any)["server"].(map[string]any)
	if srv["ai"].(map[string]any)["api_key"] != config.RedactedValue {
		t.Errorf("ai: %v", srv["ai"])
	}
	if srv["audit"].(map[string]any)["retention"] != "365d" {
		t.Errorf("audit: %v", srv["audit"])
	}
	if _, ok := out["config"].(map[string]any)["agent"]; ok {
		t.Error("agent section served")
	}
	if out["config_file"] != "/etc/nex/nex.yaml" || out["build"].(map[string]any)["version"] == nil || out["status"] == nil {
		t.Errorf("settings: %v", out)
	}
}

func TestRedactByName(t *testing.T) {
	m := map[string]any{
		"client_secret": "x", "token": "y", "agent_token_file": "/f", "max_tokens": 5,
		"token_requests_per_minute": 6000, "nested": []any{map[string]any{"password": "p", "user": "u"}}, "api_key": "",
	}
	redactByName(m)
	if m["client_secret"] != config.RedactedValue || m["token"] != config.RedactedValue ||
		m["nested"].([]any)[0].(map[string]any)["password"] != config.RedactedValue {
		t.Errorf("secrets left: %v", m)
	}
	if m["agent_token_file"] != "/f" || m["max_tokens"] != 5 || m["token_requests_per_minute"] != 6000 || m["api_key"] != "" ||
		m["nested"].([]any)[0].(map[string]any)["user"] != "u" {
		t.Errorf("non-secrets changed: %v", m)
	}
}
