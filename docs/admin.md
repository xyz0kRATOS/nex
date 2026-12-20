# Administration: users, tokens, audit log, settings

Admins manage nex from the **Admin** section of the dashboard sidebar (only
admins see it) or with `nexctl` on the server host. Both write to the same
`meta.db`, and both record their changes in the audit log.

| Page | What you can do |
|---|---|
| **Users** | Create users (with a password you choose, or a generated one shown once), change roles, reset a password (generates a new one, shown once), sign a user out of every session, delete users. |
| **API tokens** | Create ingest, read and browser tokens (the secret is shown once, with a copy button), set an ingest token's rate limits, revoke tokens. |
| **Audit log** | Who did what, from which address, and whether it worked. Filter by actor, action, outcome and time; export CSV. |
| **Settings** | The running configuration with every secret redacted, build information and server status. Read-only: settings come from `nex.yaml` and `NEX_*` variables. |

## Roles and guards

- **viewer**: reads everything in the dashboard and acts on incidents
  (acknowledge, assign, notes).
- **admin**: also changes configuration (alert rules, channels, SLOs, shared
  dashboards...), resolves and reopens incidents, and uses the admin pages.

The server enforces these rules whatever the client:

- The last admin can't be deleted or made a viewer. The check and the change
  are one database statement, so two admins demoting each other at the same
  time still leave one.
- An admin can't delete their own account (another admin can).
- A role change applies on the user's next request; resetting a password or
  deleting a user signs out all of their sessions.
- Deleting a user leaves objects they owned (private saved searches and
  dashboards) in place.
- Admin endpoints need an admin **session**. API tokens get `403`, even read
  tokens, so a leaked token can't mint more tokens or users. Writes with the
  session cookie must send `Content-Type: application/json` (CSRF protection).

## API tokens

| Kind | Prefix | Used by |
|---|---|---|
| ingest | `nexi_` | agents and SDKs sending OTLP, deploy events |
| read | `nexr_` | scripts reading the REST and Prometheus APIs |
| browser | `nexb_` | the browser monitoring script; public by design ([browser.md](browser.md)) |

Only a SHA-256 of each secret is stored: if you lose one, revoke it and create
another. Ingest tokens can override the per-second limits of `server.limits`
for logs, spans, metric points and bytes: blank (or `default`) uses the
server-wide limit, `unlimited` lifts it ([scaling.md](scaling.md)). Revoking a
token or changing its limits takes effect on other servers sharing the data
directory within 30 seconds, and at once on the server that made the change.

## Audit log

nex records:

| Action | When |
|---|---|
| `auth.login` | Every sign-in, password or single sign-on (`"method": "oidc"` in the details), successful or not, including password attempts refused because `password_login` is off. A failure records the email that was tried (never a password) as an anonymous actor, and the reason. Attempts refused by the login rate limit are not recorded. |
| `auth.logout` | Signing out. |
| `user.create`, `user.delete`, `user.role`, `user.password_reset`, `user.sessions_revoke` | User changes, from the dashboard or nexctl, including refused ones (for example demoting the last admin), with the reason. |
| `token.create`, `token.revoke`, `token.rates` | Token changes. The token's name, kind and prefix are recorded, never its secret. |
| `admin.request` | Every other change an admin makes through the API (`POST`, `PUT`, `PATCH`, `DELETE` on an admin-only route): method, route pattern (for example `DELETE /api/v1/slos/{id}`), the id or name in the path and the response status. Request bodies are never recorded, since they can hold secrets such as webhook URLs. A viewer's attempt at an admin-only change is recorded with outcome `denied`. |

Each entry has a time, the actor (`user` with an email, `cli` for nexctl with
the operating-system user, or `anonymous`), the client IP address, the
action, a target (`user 3`, `token 7`, `slos 2`), JSON details and an outcome
(`success`, `failure` or `denied`). The IP is the connection's address, or the
client named in `X-Forwarded-For` when the connection comes from one of
`server.http.trusted_proxies`, the same rule the login rate limit uses
([security.md](security.md)).

Details never hold secrets. Before an entry is stored, values under keys that
look secret (`password`, `token`, `secret`, `api_key`, `authorization`,
`cookie`, `session`, ...) are replaced with `<redacted>`, and any nex token
secret inside a value is masked.

Entries are kept for `server.audit.retention` (default `365d`, at least
`1d`) and pruned by the server's maintenance job, which runs every few
minutes. The log lives in `meta.db` in the data directory.

### Reading it

In the dashboard: **Admin, Audit log**. The CSV button downloads every entry
matching the current filters.

From the API (admin session):

```
GET /api/v1/admin/audit?actor=alice&action=user&since=now-7d&limit=100
```

| Parameter | Meaning |
|---|---|
| `actor` | Entries whose actor contains this text (case-insensitive). |
| `action` | An action (`auth.login`) or a prefix (`user`, `token`, `auth`). |
| `outcome` | `success`, `failure` or `denied`. |
| `since`, `until` | RFC 3339, unix seconds or `now-<duration>`; `until` is exclusive. |
| `limit` | Entries per page, default 100, at most 1000. |
| `cursor` | The `next_cursor` of the previous page. |
| `format` | `csv` or `json` downloads every matching entry (up to 100,000) instead of one page. |

The response is `{"entries": [...], "next_cursor": N}`, newest first;
`next_cursor` is absent on the last page.

On the server host:

```
nexctl audit list --since 7d --action user
nexctl audit list --actor alice --limit 200
```

## Admin API

All under `/api/v1/admin`, admin session only. Writes need
`Content-Type: application/json`.

| Method and path | Body | Returns |
|---|---|---|
| `GET /users` | | `{"users": [{id, email, role, created_at, sessions}]}` |
| `POST /users` | `{"email", "role"?: "viewer"\|"admin", "password"?}` | `201 {"user", "password"?}`; `password` is present only when generated. `409` if the email exists. |
| `PUT /users/{id}/role` | `{"role"}` | The user. `409` for the last admin. |
| `POST /users/{id}/reset-password` | `{}` | `{"user", "password"}`, shown once; the user's sessions end. |
| `POST /users/{id}/revoke-sessions` | `{}` | `{"revoked": N}` |
| `DELETE /users/{id}` | `{}` | `204`. `400` for yourself, `409` for the last admin. |
| `GET /tokens` | | `{"tokens": [{id, name, kind, prefix, created_at, last_used_at, revoked, rates, service?, origins?}]}` |
| `POST /tokens` | `{"name", "kind": "ingest"\|"read"\|"browser"\|"backup", "rates"?, "service"?, "origins"?}` | `201 {"token", "secret"}`. `rates` ({logs, spans, points, bytes}: 0 default, -1 unlimited) is for ingest tokens; `service` and `origins` for browser tokens. |
| `PUT /tokens/{id}/rates` | `{"logs", "spans", "points", "bytes"}` | The token. Ingest tokens only. |
| `DELETE /tokens/{id}` | `{}` | `204`; `409` if already revoked. |
| `GET /audit` | see above | A page of entries, or a download. |
| `GET /settings` | | `{"config": {"log", "server"}, "config_file", "build", "status"}` with secrets as `<redacted>`. |

## nexctl

`nexctl` works directly on the data directory, so it needs no session and is
the way back in if every admin password is lost:

```
nexctl user create --email alice@example.com --role admin   # prints a generated password
nexctl user passwd --email alice@example.com                 # new generated password
nexctl token create --kind read --name grafana
nexctl token list
nexctl token revoke nexr_AbCd
nexctl audit list --since 24h
```

Its changes are recorded with actor `nexctl (<os user>)`.

All commands (`nexctl --help` prints the same). Global flags:
`--config FILE` (the server's `nex.yaml`) and `--data-dir DIR` (overrides
`server.data_dir`, which also reads `$NEX_SERVER_DATA_DIR`).

| Command | What it does |
|---|---|
| `token create --kind ingest\|read\|backup --name NAME [--rate RATES]` | Create a token; the secret is printed once. `--rate` is for ingest tokens ([scaling.md](scaling.md#ingest-quotas)). |
| `token create --kind browser --name NAME [--service SVC] [--origin URL]...` | Create a browser (RUM) token ([browser.md](browser.md)). |
| `token update ID\|PREFIX --rate RATES` | Change an ingest token's rate limits. |
| `token list` | List tokens (id, prefix, kind, rates, last use). |
| `token revoke ID\|PREFIX` | Revoke a token (running servers notice within 30s). |
| `user create --email EMAIL [--role admin\|viewer] [--password PW]` | Create a user; the password is generated if omitted. |
| `user passwd --email EMAIL [--password PW]` | Set a password (generated if omitted). |
| `audit list [--actor TEXT] [--action ACTION] [--since 7d\|TIME] [--limit N]` | Audit entries, newest first (default 50). |
| `backup --out FILE\|- [--server URL] [--token T\|--token-file F] [--meta-only] [--since T] [--until T]` | Download and verify a backup from a running server over HTTP; the only command that doesn't open the data directory ([backup.md](backup.md)). |
| `version` | Build info. |

Token prefixes: `nexi_` ingest, `nexr_` read, `nexb_` browser, `nexk_`
backup. `ID|PREFIX` is the numeric id or the first nine characters shown by
`token list` (for example `nexi_AbCd`).
