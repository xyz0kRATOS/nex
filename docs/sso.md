# Single sign-on (OpenID Connect)

nex can sign dashboard users in through any OpenID Connect provider: Google,
Microsoft Entra ID, Okta, Keycloak, Authentik, Dex, Zitadel and so on. It is
off by default; local email/password accounts keep working alongside it
unless you turn password sign-in off.

SSO is for people using the dashboard. Scripts and agents keep using API
tokens (`nexctl token create`).

## How it works

1. The login page shows **Sign in with &lt;display_name&gt;**. It links to
   `GET /api/v1/auth/oidc/login?next=<path>`.
2. nex redirects the browser to the provider (Authorization Code flow with
   PKCE, `S256`), with a random `state` and `nonce`. Those, the PKCE verifier
   and `next` are kept in a short-lived cookie (`nex_oidc`, 10 minutes,
   HttpOnly, SameSite=Lax, Secure over HTTPS, scoped to
   `/api/v1/auth/oidc/`), encrypted and authenticated with AES-GCM under a key
   that only lives in the server's memory. Nothing is stored server-side.
3. The provider sends the browser back to `GET /api/v1/auth/oidc/callback`.
   nex checks `state`, redeems the code with the PKCE verifier and the client
   secret, and verifies the ID token: signature against the provider's JWKS,
   issuer, audience (`client_id`), expiry and `nonce`.
4. The sign-in policy is applied (verified email, allowed domains, group to
   role mapping), the account is found or created, and the usual dashboard
   session cookie is set. The browser goes to `next` (only a same-origin
   path; anything else becomes `/services`).

Any failure sends the browser to `/login?error=sso` with a generic message.
Which check failed (bad state, expired token, unverified email, domain not
allowed...) is only written to the server log (`sso sign-in failed`, with
the reason, the email if known and the client address), so the error page
can't be used to probe the policy.

Restarting nex-server invalidates sign-ins in progress (the cookie key is
per process); users just click the button again.

**Sign out** ends the nex session only, not the session at the provider: the
next click on **Sign in with ...** usually goes straight through without a
password prompt. Sign out at the provider too on a shared computer.

## Configuration

```yaml
server:
  http:
    public_url: https://nex.example.com   # the address users browse to
  auth:
    oidc:
      enabled: true
      issuer: https://idp.example.com
      client_id: nex
      # client_secret: prefer NEX_OIDC_CLIENT_SECRET
      display_name: Example ID
      allowed_email_domains: [example.com]
      admin_groups: [nex-admins]
```

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Turn SSO on. |
| `issuer` | | The provider's issuer URL. Discovery is read from `<issuer>/.well-known/openid-configuration` at the first sign-in (a provider that is down doesn't stop nex from starting; failed discovery is retried after 10s). Must be `https` (plain `http` only for `localhost`). |
| `client_id` | | The OAuth client (application) ID. |
| `client_secret` | | The client secret. Set it with `NEX_OIDC_CLIENT_SECRET` (or `NEX_SERVER_AUTH_OIDC_CLIENT_SECRET`, which wins if both are set). Never logged, shown as `<redacted>` by `config print`, never returned by the API. Empty for public clients (PKCE only). |
| `redirect_url` | `<public_url>/api/v1/auth/oidc/callback` | The callback URL to register with the provider. Set `server.http.public_url` or this. |
| `scopes` | `[openid, email, profile]` | Requested scopes; must include `openid`. Add `groups` if your provider needs it for the groups claim. |
| `display_name` | `SSO` | Button label: "Sign in with &lt;display_name&gt;". |
| `allowed_email_domains` | `[]` | Only admit emails in these domains (exact match, lower case; `example.com` does not admit `x.example.com`). Empty: any. |
| `require_email_verified` | `true` | Refuse identities whose `email_verified` claim isn't `true`. |
| `email_claim` | `email` | ID token claim holding the email (e.g. `preferred_username` for Entra ID). `email_verified` only vouches for the `email` claim: with another claim, the identity counts as verified only if that claim equals a verified `email`, so you usually need `require_email_verified: false` too. |
| `groups_claim` | `groups` | ID token claim listing groups or roles. |
| `admin_groups` | `[]` | Members of any of these groups become admins, everyone else gets `default_role`. When set, the role is re-synced at every SSO sign-in (removing someone from the group demotes them at their next sign-in). Empty: new accounts get `default_role` and roles are then managed in nex. |
| `default_role` | `viewer` | `viewer` or `admin`. |
| `auto_create` | `true` | Create an account at the first SSO sign-in (just-in-time provisioning). Off: only identities already linked to an account can sign in. |
| `link_by_email` | `false` | Let an SSO identity sign in to an existing local account with the same email. See [Account linking](#account-linking). |
| `password_login` | `true` | `false`: refuse email/password sign-in while SSO is enabled. Ignored when SSO is off, so it can't lock everyone out. See [Break glass](#break-glass). |

Register this callback URL with the provider (adjust the host):

```
https://nex.example.com/api/v1/auth/oidc/callback
```

`public_url` must be the address people actually use: the flow cookie is set
on the host that served the login button and must come back on the callback.
If people browse to `http://localhost:8080` while the callback is
`https://nex.example.com/...`, every sign-in fails with a state error.

The issuer URL must also be the same for the browser and for nex-server: the
browser is sent to the authorization endpoint from the discovery document,
nex-server fetches discovery, keys and tokens itself, and the issuer inside
the ID token must equal `issuer`. Use a name both can resolve, typically the
provider's public DNS name. Watch out with containers: `http://localhost:...`
is allowed for testing, but inside the nex-server container `localhost` is
the container itself, so a provider running elsewhere on your machine needs a
name that both the browser and the container reach (and then `https`).

A provider with a certificate from a private CA: give nex-server a PEM bundle
that includes the CA with `SSL_CERT_FILE` (Linux, including the container
image; e.g. mount it and set `SSL_CERT_FILE=/certs/ca.pem`). Better, append
your CA to a copy of the system bundle, so public endpoints such as Slack
webhooks keep working whatever the platform does with the variable. On
Windows and macOS, add the CA to the system trust store instead.

Behind a reverse proxy, forward `X-Forwarded-Proto: https` so the cookies are
`Secure`, and list the proxy in `server.http.trusted_proxies` so rate
limiting sees client addresses. SSO callbacks share the password login's
limit (10 a minute per client address), so without `trusted_proxies` every
user behind the proxy shares one budget.

## Accounts

Accounts are matched by the provider's subject (`iss` + `sub`), which never
changes, not by email. The email is recorded when the account is created.

- First sign-in, `auto_create: true`: an account is created with the
  identity's email and the role from the policy. It has no password, so it
  can only sign in through SSO (unless an admin sets one with
  `nexctl user passwd`).
- An email that already belongs to a local account is refused, unless
  `link_by_email` is on (below).
- Removing a user at the provider stops new sign-ins; existing nex sessions
  last until `server.auth.session_ttl`. Delete the account in nex (or wait
  for the session to expire) to cut access immediately.

### Account linking

With `link_by_email: true`, an SSO identity whose **verified** email matches
an unlinked local account is linked to it and signs in as that account
(keeping its role and its password). Linking never happens on an unverified
email, even with `require_email_verified: false`, and an account linked to
one identity can't be taken by another.

It is off by default because it trusts the provider to own every email
address it vouches for. With a multi-tenant provider, a social login, or a
provider where users can set their own email, someone could register
`admin@localhost` or a colleague's address and take over that local account,
admin role included. Turn it on only when the provider is authoritative for
the email domains of your local accounts, e.g. a single Google Workspace or
Entra tenant for `example.com`.

## Break glass

`password_login: false` hides the password form and refuses
`POST /api/v1/auth/login` with 403. If the provider is down or
misconfigured, get back in from the server host:

```sh
# Re-enable password sign-in for this run (or set password_login: true):
NEX_SERVER_AUTH_OIDC_PASSWORD_LOGIN=true nex-server
# Reset a local admin's password, or create one:
nexctl user passwd --email admin@localhost
nexctl user create --email ops@example.com --role admin
```

Keep the bootstrap admin (`admin@localhost`) with a strong password stored
offline for this. Setting `server.auth.oidc.enabled: false` also brings the
password form back.

## Providers

The examples set the secret through the environment:
`NEX_OIDC_CLIENT_SECRET=...`.

### Google

Google Cloud console, APIs & Services, Credentials: create an OAuth client
ID of type "Web application" with the callback above as an authorized
redirect URI.

```yaml
oidc:
  enabled: true
  issuer: https://accounts.google.com
  client_id: 1234567890-abc.apps.googleusercontent.com
  display_name: Google
  allowed_email_domains: [example.com]   # your Workspace domain(s)
```

Google ID tokens carry no groups claim; manage roles in nex (leave
`admin_groups` empty) and promote admins with the dashboard or `nexctl`.
Without `allowed_email_domains` any Google account can sign in as a viewer
(with `auto_create`): always set it, or set the OAuth consent screen to
"Internal".

### Microsoft Entra ID

App registrations, New registration, platform "Web" with the callback above.
Create a client secret under Certificates & secrets. Under Token
configuration, add the optional claim `email` (or use `preferred_username`)
and a groups claim ("Security groups", emitted as group object IDs).

```yaml
oidc:
  enabled: true
  issuer: https://login.microsoftonline.com/<tenant-id>/v2.0
  client_id: <application-client-id>
  display_name: Microsoft
  email_claim: preferred_username
  require_email_verified: false
  allowed_email_domains: [example.com]
  admin_groups: [<group-object-id>]
```

Use the tenant-specific issuer: the `common` and `organizations` endpoints
publish a templated issuer that does not validate. Entra doesn't send
`email_verified` (and it would not vouch for `preferred_username` anyway),
so `require_email_verified: false` is needed; that is
acceptable with a single-tenant app (only your directory's accounts can sign
in), but keep `link_by_email` off, since the `email` claim is editable by
users in some tenants. Users in more than 200 groups get a "groups overage"
instead of the list; assign app roles and set `groups_claim: roles` with
`admin_groups: [<app-role-value>]` in that case.

### Okta

Applications, Create App Integration, OIDC, Web Application. Sign-in
redirect URI: the callback above. On the Sign On tab, add a groups claim
filter (e.g. name `groups`, matches regex `nex-.*`).

```yaml
oidc:
  enabled: true
  issuer: https://example.okta.com   # or your custom authorization server
  client_id: 0oa1b2c3d4e5f6g7h8i9
  display_name: Okta
  scopes: [openid, email, profile, groups]
  admin_groups: [nex-admins]
```

### Keycloak

In your realm: Clients, Create client, OpenID Connect, client authentication
on, standard flow on, valid redirect URI the callback above. Copy the secret
from the client's Credentials tab. Optionally, under Advanced, set "Proof Key
for Code Exchange Code Challenge Method" to S256 (nex always sends PKCE).
Then in the client's Client scopes tab, open `nex-dedicated`, Configure a new
mapper, "Group Membership": token claim name `groups`, "Full group path" off,
"Add to ID token" on. With "Full group path" on (the default in recent
Keycloak versions) groups arrive as `/nex-admins`, and `admin_groups` must
say so.

```yaml
oidc:
  enabled: true
  issuer: https://keycloak.example.com/realms/example
  client_id: nex
  display_name: Keycloak
  admin_groups: [nex-admins]
```

Users need a verified email in Keycloak (or set
`require_email_verified: false` if your realm doesn't verify emails and you
trust its administrators).

### Authentik

Applications, Providers, Create, OAuth2/OpenID Provider: client type
confidential, redirect URI the callback above, signing key set (RS256). Then
create an Application using that provider. Authentik's default `profile`
scope includes a `groups` claim.

```yaml
oidc:
  enabled: true
  issuer: https://authentik.example.com/application/o/nex/
  client_id: <client-id>
  display_name: Authentik
  admin_groups: [nex Admins]
```

The issuer is the application's slug URL, with the trailing slash.

## Audit

Every SSO sign-in attempt is recorded in the [audit log](admin.md#audit-log)
as `auth.login` with `"method": "oidc"` in the details: successes with the
account as actor, failures with the email tried (when the provider got that
far) and the reason, e.g. `sso: email carol@example.com is not verified`.
Find them on **Admin, Audit log** (action `auth.login`, outcome `failure`).
Like password attempts, attempts refused by the rate limit are not recorded.
The server log has the same: `sso sign-in failed` at `warn` (`error` for
internal errors such as a database failure) and `sso sign-in`
at `info`.
