package sqlite

// Schemas are append-only lists of migration steps per file kind. Never edit
// a released step; add a new one. Each file records its version in
// PRAGMA user_version.

var metaSchema = []string{
	`
CREATE TABLE resources (
	id             INTEGER PRIMARY KEY,
	fp             INTEGER NOT NULL UNIQUE,
	service        TEXT NOT NULL,
	namespace      TEXT NOT NULL DEFAULT '',
	host           TEXT NOT NULL DEFAULT '',
	container_id   TEXT NOT NULL DEFAULT '',
	container_name TEXT NOT NULL DEFAULT '',
	attrs          TEXT NOT NULL,
	first_seen     INTEGER NOT NULL,
	last_seen      INTEGER NOT NULL
);
CREATE INDEX resources_service ON resources(service);

CREATE TABLE services (
	name       TEXT PRIMARY KEY,
	namespace  TEXT NOT NULL DEFAULT '',
	first_seen INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE metric_series (
	id          INTEGER PRIMARY KEY,
	hash        INTEGER NOT NULL UNIQUE,
	name        TEXT NOT NULL,
	type        INTEGER NOT NULL,
	temporality INTEGER NOT NULL DEFAULT 0,
	monotonic   INTEGER NOT NULL DEFAULT 0,
	unit        TEXT NOT NULL DEFAULT '',
	resource_id INTEGER NOT NULL,
	service     TEXT NOT NULL DEFAULT '',
	labels      TEXT NOT NULL,
	first_seen  INTEGER NOT NULL,
	last_seen   INTEGER NOT NULL
);
CREATE INDEX metric_series_name ON metric_series(name, service);

CREATE TABLE log_fingerprints (
	fp         INTEGER NOT NULL,
	service    TEXT NOT NULL,
	template   TEXT NOT NULL,
	sev        INTEGER NOT NULL,
	first_seen INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL,
	count      INTEGER NOT NULL,
	PRIMARY KEY (fp, service)
) WITHOUT ROWID;
CREATE INDEX log_fingerprints_last ON log_fingerprints(last_seen);

CREATE TABLE events (
	id          INTEGER PRIMARY KEY,
	ts          INTEGER NOT NULL,
	kind        TEXT NOT NULL,
	service     TEXT NOT NULL DEFAULT '',
	resource_id INTEGER NOT NULL DEFAULT 0,
	title       TEXT NOT NULL,
	attrs       TEXT
);
CREATE INDEX events_ts ON events(ts);

CREATE TABLE users (
	id            INTEGER PRIMARY KEY,
	email         TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	role          TEXT NOT NULL,
	created_at    INTEGER NOT NULL
);

CREATE TABLE sessions (
	token_hash BLOB PRIMARY KEY,
	user_id    INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE api_tokens (
	id           INTEGER PRIMARY KEY,
	name         TEXT NOT NULL,
	kind         TEXT NOT NULL,
	prefix       TEXT NOT NULL,
	token_hash   BLOB NOT NULL UNIQUE,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER NOT NULL DEFAULT 0,
	revoked_at   INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE kv (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
) WITHOUT ROWID`,
	// 2: incidents (M7). services/signals/analysis are JSON documents.
	`CREATE TABLE incidents (
	id            INTEGER PRIMARY KEY,
	status        TEXT NOT NULL,
	severity      TEXT NOT NULL,
	title         TEXT NOT NULL,
	started_at    INTEGER NOT NULL,
	detected_at   INTEGER NOT NULL,
	last_activity INTEGER NOT NULL,
	resolved_at   INTEGER NOT NULL DEFAULT 0,
	services      TEXT NOT NULL,
	signals       TEXT NOT NULL,
	analysis      TEXT NOT NULL,
	updated_at    INTEGER NOT NULL
);
CREATE INDEX incidents_started ON incidents(started_at);
CREATE INDEX incidents_status ON incidents(status)`,
	// saved searches, custom dashboards, SLOs and log-based metrics.
	// owner_id is a users.id; shared objects are visible to everyone.
	`CREATE TABLE saved_searches (
	id         INTEGER PRIMARY KEY,
	owner_id   INTEGER NOT NULL,
	name       TEXT NOT NULL,
	query      TEXT NOT NULL,
	range_rel  TEXT NOT NULL DEFAULT '',
	from_ms    INTEGER NOT NULL DEFAULT 0,
	to_ms      INTEGER NOT NULL DEFAULT 0,
	shared     INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX saved_searches_owner ON saved_searches(owner_id);
CREATE TABLE dashboards (
	id         INTEGER PRIMARY KEY,
	owner_id   INTEGER NOT NULL,
	name       TEXT NOT NULL,
	shared     INTEGER NOT NULL DEFAULT 0,
	spec       TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX dashboards_owner ON dashboards(owner_id);
CREATE TABLE slos (
	id           INTEGER PRIMARY KEY,
	name         TEXT NOT NULL,
	service      TEXT NOT NULL,
	operation    TEXT NOT NULL DEFAULT '',
	kind         TEXT NOT NULL,
	target       REAL NOT NULL,
	threshold_ms REAL NOT NULL DEFAULT 0,
	window_days  INTEGER NOT NULL,
	created_by   INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
);
CREATE TABLE log_metrics (
	id               INTEGER PRIMARY KEY,
	name             TEXT NOT NULL UNIQUE,
	query            TEXT NOT NULL,
	group_by_service INTEGER NOT NULL DEFAULT 0,
	description      TEXT NOT NULL DEFAULT '',
	created_by       INTEGER NOT NULL DEFAULT 0,
	created_at       INTEGER NOT NULL,
	updated_at       INTEGER NOT NULL
)`,
	// incident workflow (acknowledge, assign, resolve/reopen by hand,
	// postmortem link), the AI summary, and the action log shown in the
	// incident timeline.
	`ALTER TABLE incidents ADD COLUMN ack_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE incidents ADD COLUMN ack_by TEXT NOT NULL DEFAULT '';
ALTER TABLE incidents ADD COLUMN assignee_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE incidents ADD COLUMN assignee TEXT NOT NULL DEFAULT '';
ALTER TABLE incidents ADD COLUMN postmortem_url TEXT NOT NULL DEFAULT '';
ALTER TABLE incidents ADD COLUMN resolved_by TEXT NOT NULL DEFAULT '';
ALTER TABLE incidents ADD COLUMN hold_open INTEGER NOT NULL DEFAULT 0;
ALTER TABLE incidents ADD COLUMN ai_summary TEXT NOT NULL DEFAULT '';
ALTER TABLE incidents ADD COLUMN ai_model TEXT NOT NULL DEFAULT '';
ALTER TABLE incidents ADD COLUMN ai_summary_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE incidents ADD COLUMN ai_error TEXT NOT NULL DEFAULT '';
CREATE TABLE incident_actions (
	id          INTEGER PRIMARY KEY,
	incident_id INTEGER NOT NULL,
	ts          INTEGER NOT NULL,
	actor       TEXT NOT NULL,
	kind        TEXT NOT NULL,
	body        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX incident_actions_incident ON incident_actions(incident_id, id)`,
	// alerting: notification channels managed via the API (channels from
	// nex.yaml live only in memory), custom alert rules with their per-series
	// state, silences, the notification log, and uptime checks with results.
	// JSON columns hold settings, label filters and channel name lists.
	`CREATE TABLE alert_channels (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	type       TEXT NOT NULL,
	settings   TEXT NOT NULL,
	incidents  INTEGER NOT NULL DEFAULT 1,
	enabled    INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE alert_rules (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	spec       TEXT NOT NULL,
	enabled    INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE alert_rule_state (
	rule_id    INTEGER NOT NULL,
	key        TEXT NOT NULL,
	labels     TEXT NOT NULL DEFAULT '{}',
	state      TEXT NOT NULL,
	since      INTEGER NOT NULL,
	value      REAL NOT NULL,
	fired_at   INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (rule_id, key)
) WITHOUT ROWID;
CREATE TABLE alert_silences (
	id         INTEGER PRIMARY KEY,
	spec       TEXT NOT NULL,
	starts_at  INTEGER NOT NULL,
	ends_at    INTEGER NOT NULL,
	created_by TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE TABLE alert_notifications (
	id      INTEGER PRIMARY KEY,
	ts      INTEGER NOT NULL,
	channel TEXT NOT NULL,
	kind    TEXT NOT NULL,
	key     TEXT NOT NULL,
	state   TEXT NOT NULL,
	title   TEXT NOT NULL,
	status  TEXT NOT NULL,
	error   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX alert_notifications_ts ON alert_notifications(ts);
CREATE TABLE uptime_checks (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	spec       TEXT NOT NULL,
	enabled    INTEGER NOT NULL DEFAULT 1,
	status     TEXT NOT NULL DEFAULT 'pending',
	status_since INTEGER NOT NULL DEFAULT 0,
	failures   INTEGER NOT NULL DEFAULT 0,
	last_check INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	cert_expiry INTEGER NOT NULL DEFAULT 0,
	cert_alert INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE uptime_results (
	check_id   INTEGER NOT NULL,
	ts         INTEGER NOT NULL,
	ok         INTEGER NOT NULL,
	latency_ms REAL NOT NULL,
	status     INTEGER NOT NULL DEFAULT 0,
	error      TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (check_id, ts)
) WITHOUT ROWID;
CREATE INDEX uptime_results_ts ON uptime_results(ts)`,
	// per-token ingest rate overrides (records or bytes per second):
	// 0 = the server.limits default, negative = unlimited.
	`ALTER TABLE api_tokens ADD COLUMN rate_logs INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_tokens ADD COLUMN rate_spans INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_tokens ADD COLUMN rate_points INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_tokens ADD COLUMN rate_bytes INTEGER NOT NULL DEFAULT 0`,
	// browser (RUM) tokens: the page origins allowed to use one (JSON array,
	// empty = any) and the service its data is recorded under.
	`ALTER TABLE api_tokens ADD COLUMN allowed_origins TEXT NOT NULL DEFAULT '';
ALTER TABLE api_tokens ADD COLUMN browser_service TEXT NOT NULL DEFAULT ''`,
	// single sign-on (docs/sso.md): how an account was created ('local' or
	// 'oidc') and the OIDC identity linked to it ("<issuer> <sub>", empty =
	// none). SSO-only accounts have an empty password_hash.
	`ALTER TABLE users ADD COLUMN auth_source TEXT NOT NULL DEFAULT 'local';
ALTER TABLE users ADD COLUMN oidc_subject TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX users_oidc_subject ON users(oidc_subject) WHERE oidc_subject != ''`,
	// audit log (docs/admin.md): sign-ins, user and token changes and every
	// admin change. actor is an email, token prefix or "nexctl"; details is
	// a JSON object that never holds secrets.
	`CREATE TABLE audit_log (
	id          INTEGER PRIMARY KEY,
	ts          INTEGER NOT NULL,
	actor_kind  TEXT NOT NULL,
	actor_id    INTEGER NOT NULL DEFAULT 0,
	actor       TEXT NOT NULL DEFAULT '',
	ip          TEXT NOT NULL DEFAULT '',
	action      TEXT NOT NULL,
	target_type TEXT NOT NULL DEFAULT '',
	target_id   TEXT NOT NULL DEFAULT '',
	details     TEXT NOT NULL DEFAULT '',
	outcome     TEXT NOT NULL
);
CREATE INDEX audit_log_ts ON audit_log(ts)`,
}

var logsSchema = []string{
	`
CREATE TABLE logs (
	id          INTEGER PRIMARY KEY,
	ts          INTEGER NOT NULL,
	observed    INTEGER NOT NULL,
	resource_id INTEGER NOT NULL,
	service     TEXT NOT NULL,
	sev         INTEGER NOT NULL,
	sev_text    TEXT NOT NULL,
	body        TEXT NOT NULL,
	fp          INTEGER NOT NULL,
	trace_id    BLOB,
	span_id     BLOB,
	attrs       TEXT
);
CREATE INDEX logs_ts ON logs(ts);
CREATE INDEX logs_service_ts ON logs(service, ts);
CREATE INDEX logs_fp_ts ON logs(fp, ts);
CREATE INDEX logs_trace ON logs(trace_id) WHERE trace_id IS NOT NULL;
CREATE VIRTUAL TABLE logs_fts USING fts5(body, content='logs', content_rowid='id', tokenize='unicode61 remove_diacritics 2')`,
	// 2: only warning+ records carry a fingerprint; index just those.
	`DROP INDEX logs_fp_ts;
CREATE INDEX logs_fp_ts ON logs(fp, ts) WHERE fp <> 0`,
}

var spansSchema = []string{`
CREATE TABLE spans (
	trace_id       BLOB NOT NULL,
	span_id        BLOB NOT NULL,
	parent_span_id BLOB,
	service        TEXT NOT NULL,
	name           TEXT NOT NULL,
	kind           INTEGER NOT NULL,
	start          INTEGER NOT NULL,
	dur            INTEGER NOT NULL,
	status         INTEGER NOT NULL,
	status_msg     TEXT NOT NULL DEFAULT '',
	http_status    INTEGER NOT NULL DEFAULT 0,
	peer           TEXT NOT NULL DEFAULT '',
	resource_id    INTEGER NOT NULL,
	attrs          TEXT,
	events         TEXT,
	PRIMARY KEY (trace_id, span_id)
) WITHOUT ROWID;
CREATE INDEX spans_service_start ON spans(service, start);

CREATE TABLE traces (
	trace_id     BLOB PRIMARY KEY,
	start        INTEGER NOT NULL,
	end          INTEGER NOT NULL,
	root_service TEXT NOT NULL DEFAULT '',
	root_name    TEXT NOT NULL DEFAULT '',
	spans        INTEGER NOT NULL,
	errors       INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX traces_start ON traces(start);
CREATE INDEX traces_root_start ON traces(root_service, start)`}

var metricsSchema = []string{`
CREATE TABLE points (
	series_id INTEGER NOT NULL,
	ts        INTEGER NOT NULL,
	value     REAL NOT NULL,
	PRIMARY KEY (series_id, ts)
) WITHOUT ROWID;
CREATE TABLE hist_points (
	series_id INTEGER NOT NULL,
	ts        INTEGER NOT NULL,
	count     INTEGER NOT NULL,
	sum       REAL NOT NULL,
	bounds    TEXT NOT NULL,
	counts    TEXT NOT NULL,
	PRIMARY KEY (series_id, ts)
) WITHOUT ROWID`}

// rollupSchema is shared by the 1-minute and 1-hour rollup files.
var rollupSchema = []string{
	`
CREATE TABLE metric_rollup (
	series_id INTEGER NOT NULL,
	ts        INTEGER NOT NULL,
	min       REAL NOT NULL,
	max       REAL NOT NULL,
	sum       REAL NOT NULL,
	count     INTEGER NOT NULL,
	last      REAL NOT NULL,
	PRIMARY KEY (series_id, ts)
) WITHOUT ROWID;
CREATE INDEX metric_rollup_ts ON metric_rollup(ts);
CREATE TABLE service_red (
	ts        INTEGER NOT NULL,
	service   TEXT NOT NULL,
	operation TEXT NOT NULL,
	calls     INTEGER NOT NULL,
	errors    INTEGER NOT NULL,
	dur_sum   REAL NOT NULL,
	sketch    BLOB NOT NULL,
	PRIMARY KEY (service, operation, ts)
) WITHOUT ROWID;
CREATE INDEX service_red_ts ON service_red(ts);
CREATE TABLE service_edges (
	ts      INTEGER NOT NULL,
	parent  TEXT NOT NULL,
	child   TEXT NOT NULL,
	calls   INTEGER NOT NULL,
	errors  INTEGER NOT NULL,
	dur_sum REAL NOT NULL,
	sketch  BLOB NOT NULL,
	PRIMARY KEY (parent, child, ts)
) WITHOUT ROWID;
CREATE INDEX service_edges_ts ON service_edges(ts)`,
	// 2: per-minute counts of each error signature (top errors, spike detection).
	`CREATE TABLE error_counts (
	ts      INTEGER NOT NULL,
	service TEXT NOT NULL,
	fp      INTEGER NOT NULL,
	sev     INTEGER NOT NULL,
	count   INTEGER NOT NULL,
	PRIMARY KEY (service, fp, ts)
) WITHOUT ROWID;
CREATE INDEX error_counts_ts ON error_counts(ts)`,
}
