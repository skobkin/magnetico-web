# `magnetico web` — configuration, database and reverse-proxy notes (W1–W9)

Normative behaviour is in `docs/specs/web-v1.md`; this page is the operator's quick reference. Running the service from the container image (`docker.io/skobkin/magnetico-web`, user `10001:10001`, the Compose example, the `/healthz` and `/readyz` healthchecks, shutdown and the resource limits) is covered in [`container.md`](container.md). The service itself is covered by real-binary tests (see `docs/wip/07J-web-integration-security-report.md`). Of the reverse proxies, only **Traefik 3.8.0** was exercised (timeouts and the access log, in the RC0 acceptance); Nginx and Caddy were not, so check their option names and defaults below against the version you run. Migrating from the legacy PHP version, including its accounts, is described in [`migration_0.8.0.md`](migration_0.8.0.md). The application is meant to run behind a TLS-terminating reverse proxy; it has no TLS of its own and none is planned.

## 1. Configuration

Precedence: **command line > `MAGNETICO_WEB_*` environment > YAML file > defaults.** The recommended (container) deployment is **environment-based**; the YAML file is optional and is selected with the global `--config-file-path` (before the subcommand) or `MAGNETICO_CONFIG_FILE_PATH`. The file is decoded strictly: unknown keys are errors, and a missing or unreadable file is an error, never ignored. Existing files without a `web:` section are unaffected, and a `web:` section is accepted (and not used) by the other commands.

| Environment variable | `web:` YAML key | Default |
|---|---|---|
| `MAGNETICO_WEB_PUBLIC_URL` | `publicURL` | **required** (`https://…`, or loopback `http://` for development) |
| `MAGNETICO_WEB_LISTEN` | `listen` | `127.0.0.1:8081` |
| `MAGNETICO_WEB_SITE_TITLE` | `siteTitle` | `Magnetico` (site name in the header, page titles and footer; 1–40 characters) |
| `MAGNETICO_WEB_DATABASE` | `databaseURL` | development default as `ingest` |
| `MAGNETICO_WEB_POOL_MAX_CONNS` | `poolMaxConns` | `10` |
| `MAGNETICO_WEB_TRUSTED_PROXIES` | `trustedProxies` (string or list) | empty |
| `MAGNETICO_WEB_SESSION_IDLE_TIMEOUT` / `_ABSOLUTE_LIFETIME` / `_REMEMBER_LIFETIME` | `sessionIdleTimeout` / `sessionAbsoluteLifetime` / `sessionRememberLifetime` | `12h` / `168h` / `2160h` |
| `MAGNETICO_WEB_SEARCH_TIMEOUT` | `searchTimeout` | `60s` |
| `MAGNETICO_WEB_SEARCH_CONCURRENCY` | `searchConcurrency` | `4` |
| `MAGNETICO_WEB_SEARCH_WALK_BUDGET` | `searchWalkBudget` | `50ms` (`1ms`–`10s`, whole milliseconds; `0` turns the second run off, §7) |
| `MAGNETICO_WEB_REQUEST_TIMEOUT` | `requestTimeout` | `30s` |
| `MAGNETICO_WEB_SHUTDOWN_TIMEOUT` | `shutdownTimeout` | `30s` (1s–10m) |
| `MAGNETICO_WEB_INVITE_QUOTA` | `inviteQuota` | `0` (invitations a user receives when the account is created or registers; users cannot create more, §8) |
| `MAGNETICO_WEB_TRACKER_CACHE_TTL` | `trackerCacheTTL` | `60s` (how often the public tracker list is re-read, §9) |
| `MAGNETICO_WEB_TRACKER_CHECK_ENABLED` | `trackerCheckEnabled` (boolean) | `true` (check the availability of the public trackers on a schedule and show it on `/admin/trackers`; the web service then connects to every tracker, §9; `false` also refuses checks asked for there) |
| `MAGNETICO_WEB_TRACKER_CHECK_INTERVAL` | `trackerCheckInterval` | `24h` (1h–168h) |
| `MAGNETICO_WEB_SMTP_HOST` / `_PORT` / `_SECURITY` / `_USERNAME` / `_FROM` | `smtpHost` / `smtpPort` / `smtpSecurity` / `smtpUsername` / `smtpFrom` | unset (email features off; §8) |
| `MAGNETICO_WEB_LOG_LEVEL` / `_LOG_FORMAT` | `logLevel` / `logFormat` | `info` / `text` |
| `MAGNETICO_WEB_RSS_V1_ENABLED` | `rssV1Enabled` (boolean) | `true` (serve the deprecated RSS v1 feed; `false` makes its path answer `404` without reading any credential, §9) |

Durations use Go syntax (`30s`, `12h`; there is no `d` unit). Each setting also has a long flag (`--request-timeout`, …; the booleans take a value: `--rss-v1-enabled=false`, `--tracker-check-enabled=false`).

**Log levels and volume.** Every request is one access-log line at `INFO` (probes at `DEBUG`). A `503` that carries a `Retry-After` header — deliberate backpressure from a saturated resource gate, a search or statement deadline, or a file index that changed under the request — is logged at `WARN`. A handler that recognises an infrastructure fault (the database failing a search, a file-list read or an RSS feed) still answers `503` with `Retry-After`, but marks the request as a fault: both its access line and its own diagnostic (`search storage error`, `file list storage error`, `rss feed storage error`) are `ERROR`. Any other status of 500 or above is `ERROR` as well, so an alert on `ERROR` means a fault, not load shedding, and a database outage cannot hide among the shed-request warnings. Under sustained overload the service sheds one request per log line (about 1,000 per second in the W9 overload runs); set `MAGNETICO_WEB_LOG_LEVEL=warn` to keep only warnings and errors.

**Secrets are environment-only.** The SMTP password is `MAGNETICO_WEB_SMTP_PASSWORD` (no flag, no file key). A database URL **containing a password** is refused on `--database` (process listings) and in the file (`databaseURL`); put it in `MAGNETICO_WEB_DATABASE`.

```yaml
# optional; ENV remains the recommended way in containers
web:
  publicURL: https://magnet.example.org
  listen: 0.0.0.0:8081
  trustedProxies: [172.18.0.0/16]
  requestTimeout: 30s
```

## 2. Trusted proxies and client addresses

The service listens on plain HTTP behind a TLS-terminating proxy. Only **`X-Forwarded-For`** is read, and **only when the direct TCP peer is inside `trustedProxies`**; otherwise the header is ignored and the peer address is the client (so a client cannot choose its rate-limit identity). With a trusted peer the chain is walked from the right, skipping trusted hops; the first untrusted address is the client. A malformed or over-long chain falls back to the peer address. `Forwarded`, `X-Real-IP`, `X-Forwarded-Proto` and `X-Forwarded-Host` are not used; absolute URLs always come from `PUBLIC_URL`.

**The `Host` header is not validated.** Route only the configured public host name to the service (a catch-all route, or reaching the port directly, lets a client choose any `Host`). The cross-origin protection counts a request whose `Origin` equals its own `Host` as same-origin, which a proxy that rewrites `Host` relies on; what protects state changes against a host an attacker controls is the CSRF token (only the real host's pages carry it) and the host-bound session cookie (`__Host-…`, never sent to another host). Neither depends on the `Host` header, and no link, cookie attribute or redirect is derived from it.

Configure `trustedProxies` with the **narrowest** set of addresses your proxy connects from (for example the proxy container's network or a single address), never `0.0.0.0/0`. Make sure the proxy **appends** the real peer to `X-Forwarded-For` (Traefik, Nginx with `$proxy_add_x_forwarded_for`, and Caddy's `reverse_proxy` do so), and that the service port is reachable **only** from the proxy: a client that can reach the port directly is simply treated by its own address. If you leave `trustedProxies` empty every request is attributed to the proxy's address, which is safe but merges all clients into one rate-limit bucket.

## 3. Reverse-proxy timeouts

Searches may legitimately run for `SEARCH_TIMEOUT` (60 s) and the service may still write the response for 10 s after that, so the search **write deadline is 70 s** with the defaults (ordinary requests: `REQUEST_TIMEOUT` + 5 s = 35 s). The proxy must not give up on the upstream before that, and must not cut an idle keep-alive earlier than it can recover from. **Recommendation: allow at least 90 s (about 20 s above 70 s) for the upstream response/idle timeouts**, and recompute as `SEARCH_TIMEOUT + 10 s + 20 s` if you change the search timeout. The handler context is cancelled exactly at `SEARCH_TIMEOUT`, so a stuck query is always stopped by the application, not by the proxy.

**Except for Traefik 3.8.0, the option names below were not verified against specific proxy versions, and neither were the proxies' defaults** — check the documentation of the version you run. Note that proxy defaults (for example a 30 s upstream response limit in some products) may be lower than 70 s, so set the values explicitly.

- **Traefik (default deployment).** Static configuration: the entry point's `transport.respondingTimeouts` (`readTimeout`, `writeTimeout`, `idleTimeout`) govern the client side; set `writeTimeout` (or leave it unlimited) and `idleTimeout` above 90 s. For the upstream side, a `serversTransport` with `forwardingTimeouts.responseHeaderTimeout` above 90 s (and a sensible `idleConnTimeout`) applies to the web service. Client-IP trust is configured on the entry point (`forwardedHeaders.trustedIPs`). Verified with Traefik 3.8.0 in the RC0 acceptance (`writeTimeout: 120s`, `idleTimeout: 180s`, `responseHeaderTimeout: 100s`): a search held for 60 s was cut by the service at its deadline (`503` with `Retry-After`), not by the proxy.
- **Nginx.** `proxy_read_timeout 90s;` (or more) and `send_timeout`/`proxy_send_timeout` accordingly; `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`.
- **Caddy.** In `reverse_proxy`, `transport http { response_header_timeout 90s }` (and a read timeout if you set one); trusted proxies for Caddy's own client-IP handling are configured with `trusted_proxies` in the server options.

The service logs the effective deadlines and this requirement at startup.

### Proxy access logs

Several URLs and headers carry credentials or private data, and a proxy that logs them stores them:

| Where | What |
|---|---|
| query string | RSS tokens (`feed_token` of the v2 feed, `api-token` of the deprecated v1 feed), search terms (`q`) |
| path segment | invitation codes (`/register/{code}`), password setup and reset links (`/password/setup/{token}`, `/password/reset/{token}`), email verification links (`/email/verify/{token}`), for `GET` and `POST` alike |
| request headers | `Authorization` (API tokens of `/api/v2`, the ingest credential of `/api/ingest/v1`), `Cookie` (the session, a v1 `api-token` cookie), the v1 `api-token` header, `Referer` |
| response headers | `Location`: a sign-in redirect repeats the requested URL, query string included (`/login?next=…`); `Set-Cookie`: the session and pre-session cookies the service issues |

**The service's own access log needs no proxy log.** It writes one line per request with the matched route pattern
(`GET /password/reset/{token}`), status, size, duration, client address, request id and user id, and nothing taken from
the URL, headers or cookies. The `X-Request-Id` response header carries the same request id. Traefik's access log is
**off by default**, and leaving it off is the simplest safe choice.

**If you enable Traefik's access log**, drop the request path and every header. Tested with Traefik 3.8.0 in the RC0
acceptance (`docs/wip/rc0-measurements/raw/traefik-log-check/`):

```yaml
# Traefik static configuration
accessLog:
  format: json              # common/genericCLF behave the same with these settings
  fields:
    defaultMode: keep
    names:
      RequestPath: drop     # path and query string: feed tokens, link codes, search terms
    headers:
      defaultMode: drop     # Authorization, Cookie, api-token, Referer, Location, X-Request-Id, …
```

The probes put fake credentials in every place listed in the table: the v1 and v2 feed query strings, the v1
`api-token` header and cookie, the invitation, setup, reset and verification paths (`GET` and `POST`), `Authorization`
for `/api/v2` and for ingest, the session cookie, a search term, the sign-in redirect's `Location`, a `Referer`
carrying a reset link and a client-supplied `X-Request-Id`. With this configuration none of them appeared in the access
log or in Traefik's own log (also at `log.level: DEBUG`), and no header name appears in the log at all, so the
`Set-Cookie` of a response is not logged either. The tests also showed:

* **`redact` does not work for fields.** Field names accept only `keep` and `drop`; Traefik 3.8.0 silently treats
  `RequestPath: redact` as `keep` and logs the whole path and query string. `redact` exists for headers only.
* **The default format logs everything in the URL.** `accessLog: {}` (the `common` format) writes the full request line,
  query string included. With `RequestPath: drop` the request line becomes `"GET - HTTP/1.1"`. In JSON there is no
  separate `RequestLine` field: the path appears only as `RequestPath`.
* **Headers are a second leak.** With `headers.defaultMode: keep`, `Authorization`, `Cookie`, `api-token` and the
  responses' `Set-Cookie` are logged in full unless each is set to `redact`, and redacting them is not enough. The
  `Location` header of a sign-in redirect
  (`downstream_Location`, `origin_Location`) still carries the original URL, and `request_Referer` carries whatever
  link the browser came from (a reset link, for example). The `common` format's `Referer` and `User-Agent` columns come
  from the headers too (`-` when they are dropped).
* **Do not keep `X-Request-Id` either.** A header name in `headers.names` applies to the request and to both response
  copies: `X-Request-Id: keep` logs the service's own id (`origin_X-Request-Id`, `downstream_X-Request-Id`) **and**
  whatever the client sent in its own `X-Request-Id` header (`request_X-Request-Id`), verbatim. The service ignores an
  incoming request id, but Traefik logs it, so any client can write arbitrary text, a credential included, into the
  log. Traefik cannot keep one copy without the other.
* **What you lose.** Traefik cannot mask a query parameter or a path segment selectively, so its log shows no path at
  all. Each line keeps the method, host, router and service names, status, sizes, durations and client address. Use
  the router name and the timestamp to find the matching line in the service's log.
* **Not tested:** other Traefik versions, Traefik's tracing and metrics (an OpenTelemetry exporter records request URLs;
  keep it off for these routers or check what it exports), and other proxies. Nginx's `$request`, `$request_uri` and
  `$args`, and Caddy's default access log, include the query string.

Access logs also hold client IP addresses, which are personal data: keep their retention short.

## 4. Database schema and roles (W2)

Order of operations on a fresh database (all explicit; the web service never creates or migrates anything):

1. `magnetico migrate schema-init` — the torrent schema (`magneticod`).
2. `magnetico migrate web-schema-init` — the `magnetico_web` schema: accounts, sessions, invitations, API and RSS tokens, one-time links, trackers, settings, and the `web_version` table. It also seeds the approved historical tracker list **once** (never again, so later operator edits are kept). It is non-destructive and idempotent: an already initialized, structurally identical schema is accepted; **anything else (a different version, a missing constraint or index, an extra column or trigger, …) is refused without any change** — there is no automatic repair. The target database comes from `--database`, `MAGNETICO_MIGRATE_DATABASE` or the `migrateDatabaseURL` file key (the same as the other `migrate` commands) and needs a role that may create schemas.
3. Start `magnetico web` with `MAGNETICO_WEB_DATABASE`.

**Default deployment: one PostgreSQL account.** The account that owns the database runs the init commands, the migration (`docs/migration_0.8.0.md`), `ingest`, `web` and every administrator command (`web user …`, `web tracker …`, `ingest crawler …`). It owns every schema and table, so it needs no `GRANT` statement. Creating it is shown in [`migration_0.8.0.md`](migration_0.8.0.md) §4.2.

At every start the service verifies the torrent schema, the exact `magnetico_web` structure and its own privileges, and refuses to start (exit status 1, with the missing privilege named) if anything is off. The version table is deliberately named `web_version`: the torrent-schema verification treats a table called `schema_version` in *any* schema as one of its own markers.

### Optional hardening: restricted web roles

This is for administrators who want the web service to run without DDL rights; a normal installation does not need it. A **runtime role** (`magnetico_web_rt` below) runs `web`: it reads the torrent schema (including `magneticod.schema_version`, which the startup verification reads) and has DML, but no DDL, on `magnetico_web`. An **operator role** (`magnetico_web_op`) runs the `web user …` and `web tracker …` commands and can also edit the tracker list. The owner account still runs the init commands, the migration (the user import must run as the owner of the `magnetico_web` tables) and `ingest`; running `ingest` as another role is not a documented configuration.

| Statements | Run them as |
|---|---|
| `CREATE ROLE …` | a superuser, or a role with `CREATEROLE` |
| the grants below (object privileges) | the owner account (the owner of the schemas) or a superuser, after `web-schema-init` (and, for the statistics grants, after `ingest-schema-init` and `stats-schema-init`) |
| `GRANT magnetico_web_rt TO magnetico_web_op`, if you prefer role membership to the direct grants below | on PostgreSQL 16 and newer, a superuser or a role with `ADMIN OPTION` on `magnetico_web_rt` (a `CREATEROLE` role has it for the roles it created); the database owner alone gets `permission denied to grant role` |

```sql
-- as a superuser or a CREATEROLE role; \password asks without echo
CREATE ROLE magnetico_web_rt LOGIN;
\password magnetico_web_rt
CREATE ROLE magnetico_web_op LOGIN;
\password magnetico_web_op
```

If `CONNECT` on the database was revoked from `PUBLIC`, also grant it to both roles. Then, as the owner account:

<!-- grants:begin -->
```sql
-- the torrent schema, read-only (the startup check also reads schema_version and the migration history)
GRANT USAGE ON SCHEMA magneticod TO magnetico_web_rt, magnetico_web_op;
GRANT SELECT ON magneticod.torrents, magneticod.torrent_file_blobs, magneticod.schema_version,
      magneticod.schema_migrations TO magnetico_web_rt, magnetico_web_op;
-- magnetico_web: DML, no DDL (the startup check reads the migration history)
GRANT USAGE ON SCHEMA magnetico_web TO magnetico_web_rt, magnetico_web_op;
GRANT SELECT ON magnetico_web.web_version, magnetico_web.schema_migrations, magnetico_web.settings,
      magnetico_web.trackers TO magnetico_web_rt, magnetico_web_op;
GRANT SELECT, INSERT, UPDATE ON magnetico_web.users, magnetico_web.api_tokens,
      magnetico_web.rss_tokens, magnetico_web.invites TO magnetico_web_rt, magnetico_web_op;
GRANT SELECT, INSERT, UPDATE, DELETE ON magnetico_web.sessions, magnetico_web.one_time_tokens TO magnetico_web_rt, magnetico_web_op;
-- the tracker availability check records its results (the scheduled check and `web tracker check`)
GRANT SELECT, INSERT, UPDATE ON magnetico_web.tracker_status TO magnetico_web_rt, magnetico_web_op;

-- the operator role (administrator commands) also edits the tracker list
GRANT INSERT, UPDATE, DELETE ON magnetico_web.trackers TO magnetico_web_op;
```
<!-- grants:end -->

These statements are executed verbatim by the integration tests, which start the real service as the restricted role, run the administrator commands as the operator role, and check that revoking any of them (for example `SELECT` on `magneticod.schema_version`) makes startup fail with a controlled message. With these roles, `MAGNETICO_WEB_DATABASE` of the service names the runtime role and that of the administrator commands the operator role.

**Schema migrations with the restricted roles.** The web service applies the pending schema migrations of
`magnetico_web` at start (`MAGNETICO_WEB_SCHEMA_AUTO_MIGRATE`, default `true`; the first start on an 0.8.0-rc2 schema adopts
it once). That needs `CREATE` on the schema and ownership of its tables, which the runtime role does not have: with it, start
the service with `MAGNETICO_WEB_SCHEMA_AUTO_MIGRATE=false` and apply a release's migrations with the owner account first
(`magnetico migrate schema up`). With automatic migration on, the runtime role gets a controlled refusal naming that command
as soon as a migration is pending. The runtime role reads the migration histories (`SELECT` on the two `schema_migrations`
tables in the block above) at every start. `magneticod` belongs to ingest: the web service waits for it (exit 1 and a restart)
while it is behind. See `UPGRADE.md` for upgrades and rollbacks.

### Optional: ingestion statistics and the administrator pages (`magnetico_stats`)

The administrator section reads the optional `magnetico_stats` schema (created once by
`magnetico migrate stats-schema-init`; non-destructive, idempotent, refuses a structurally different schema and never repairs
one — statistics are disposable: `DROP SCHEMA magnetico_stats CASCADE;` and initialise again). `ingest` and `web` **start without
it**; the dashboard then says "statistics schema not initialised". With the default single account no grant is needed. With the
restricted runtime role, run these as the owner account after `ingest-schema-init` and `stats-schema-init`:

<!-- stats-grants:begin -->
```sql
-- the web runtime role reads statistics, and only the safe columns of the crawler registry and the quarantine
GRANT USAGE ON SCHEMA magnetico_stats TO magnetico_web_rt;
GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_stats TO magnetico_web_rt;
GRANT USAGE ON SCHEMA magnetico_ingest TO magnetico_web_rt;
GRANT SELECT (crawler_id, name, enabled, created_at, token_rotated_at, disabled_at) ON magnetico_ingest.crawlers TO magnetico_web_rt;
GRANT SELECT (id, reason_code, detail, attempts, payload_bytes, received_at, quarantined_at) ON magnetico_ingest.quarantine TO magnetico_web_rt;
```
<!-- stats-grants:end -->

`ingest` writes the statistics as the owner account. After a reinitialisation of `magnetico_stats` run the grants again
(`ON ALL TABLES` covers only the tables that exist at that moment, including `magnetico_stats.schema_migrations`, which the
reader's status check needs; a later schema migration that adds a statistics table needs the grant again).

**Crawler telemetry (#72).** The migration `2026_11_29_043454__add_crawler_telemetry`, which ingest applies at start, adds the
six `crawler_telemetry_*` tables. Run the `GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_stats` line above again after it, or
cover future tables in advance (as the owner account):
`ALTER DEFAULT PRIVILEGES IN SCHEMA magnetico_stats GRANT SELECT ON TABLES TO magnetico_web_rt;`. Without the grant only the
telemetry parts of the crawler pages say *unavailable* and name the missing privilege; the statistics and every other page are
unaffected.

The Users and Invitations pages read `magnetico_web.users` and `invites` with explicit column lists (no `password_hash`, no invitation `code`), using the table grants of §4 that the service needs anyway; the tests run them through a role that holds only the safe columns, so the guarantee does not depend on the grant.

The pages are `/admin` (overview and charts), `/admin/crawlers` (and one page per crawler, `/admin/crawlers/<id>`, with its telemetry), `/admin/quarantine`, `/admin/users` (and one page per account), `/admin/invitations` and `/admin/trackers`; they are visible to accounts whose role is `admin` (`magnetico web user set-role <username> admin`) and to nobody else. Behind a reverse proxy nothing special is needed: they are ordinary session-cookie routes with `Cache-Control: no-store`; reads are `GET` and changes are same-origin `POST` forms with a CSRF token. How to read the statistics is in [`docs/operator-statistics.md`](operator-statistics.md).

The web role never needs to read `token_hash` (crawler credential digests) or the quarantine `payload` and `info_hash` columns; a missing grant, a
missing or incompatible ingest schema, or a missing statistics schema degrades only the affected administrator page — the web
service always starts.

### Managing from the administrator pages

Accounts, invitations and tokens are managed (`/admin/users`) with the grants the service needs anyway. Two kinds of change need more, which is optional: without it the service starts, the controls are off and the page says why. With the default single account nothing is needed. With the restricted runtime role, run as the owner account, after `web-schema-init` and `ingest-schema-init`, what you want to allow:

<!-- manage-grants:begin -->
```sql
-- add, edit and remove public trackers on /admin/trackers
GRANT INSERT, UPDATE, DELETE ON magnetico_web.trackers TO magnetico_web_rt;
-- add crawlers, rotate their tokens, disable and enable them (needs the statistics grants above);
-- token_hash is written, never read
GRANT INSERT (crawler_id, name, token_hash) ON magnetico_ingest.crawlers TO magnetico_web_rt;
GRANT UPDATE (token_hash, token_rotated_at, enabled, disabled_at) ON magnetico_ingest.crawlers TO magnetico_web_rt;
```
<!-- manage-grants:end -->

Crawlers can be managed here only when the ingest schema is in the web database; with a separate queue database use `magnetico ingest crawler …`. Running `ingest` instances apply a disable or rotation within 60 seconds. A crawler token, or a password link, is shown once, by the answer to the request that created it. An invitation created for an account is shown only to that account, on its `/account` page. Each change writes one `admin action` log line (administrator id, action, target id, outcome).

## 5. Administrator commands (W2)

`magnetico web user …` and `magnetico web tracker …` administer accounts, invitations and the public tracker list. They use the same database settings as the service (`--database` without a password, or `MAGNETICO_WEB_DATABASE`, or the `web:` file section), open two connections, and refuse to run unless the `magnetico_web` schema is exactly the supported version and the role may do what the commands need (the owner account of the default deployment can; with the optional restricted roles of §4, use the operator role). Most of these changes can also be made on the administrator pages (§4); roles and passwords are set with the commands only. Commands that print absolute links (`user add`, `user reset-password`, `user invite add|list`) also need the public URL (`MAGNETICO_WEB_PUBLIC_URL`); the other commands validate only what they use. Results and requested links go to stdout, failures to stderr with exit status 1; nothing secret is printed except the link you asked for.

| Command | Effect |
|---|---|
| `web user add <username> [--email E] [--invites N]` | Enabled account without a password; prints a single-use setup link (72 h). `--invites` defaults to `invite-quota`. |
| `web user list` | id, username, role, active, password state (`none`/`current`/`legacy`/`needs-reset`), email state, created, last login. |
| `web user set-role <username> <user\|admin>` | Sets the role. |
| `web user disable <username>` / `enable <username>` | Disable deletes the account's sessions and suspends its API/RSS tokens and invitations; enable restores them (revoked and expired ones stay dead, sessions do not return). |
| `web user reset-password <username>` | Issues a setup link (account has no password, 72 h) or a reset link (1 h) and replaces any earlier link. **Completing a reset signs the user out everywhere and permanently revokes all their API and RSS tokens**; clients must be updated. Completing it (like any password change) also cancels a pending email confirmation link; the stored email address and its verification status stay as they are. |
| `web user set-password <username>` | Reads the password from a no-echo terminal prompt (asked twice) or from one line of piped standard input — never from arguments. Same revocations as a completed reset, including the cancellation of a pending email confirmation link (the stored address is unchanged); prints how many links were cancelled. |
| `web user revoke-tokens <username>` | Permanently revokes all API and RSS tokens. |
| `web user invite add <username> [--count N] [--expires-in D]` / `invite list <username>` / `invite revoke <id>` | Invitation links; revocation is by id so codes stay out of shell history. |
| `web tracker list` / `add <url> [--position N]` / `remove <url\|id>` / `move <url\|id> <position>` | Edits the public tracker list (positions stay 1..n). Running services pick the change up within `tracker-cache-ttl`. |
| `web tracker check [--attempts N]` | Checks now whether every tracker answers (§9), records the results for `/admin/trackers` and prints `position  id  outcome  attempts  latency  url  detail` (tab-separated); progress goes to stderr. A failure that may be transient is probed again after 30 s and 2 min (`--attempts 1` for one quick pass). Dead trackers are a result, not an error (exit 0). Refused while another check runs. Works whatever `MAGNETICO_WEB_TRACKER_CHECK_ENABLED` says (the checks asked for on `/admin/trackers` are off with it). |

## 6. Sign-in, sessions and rate limits (W3)

**Routes.** `GET/POST /login` and `POST /logout`; the root `/` is the search landing page (search form and a link to the latest torrents; it runs no torrent query), also the destination after sign-in (§7). Legacy PHP routes are 404. Sign-out is `POST` only.

**Cookies.** Production (https public URL): `__Host-magnetico_session` (`Secure`, `HttpOnly`, `SameSite=Lax`, `Path=/`, no `Domain`). An ordinary session is a browser-session cookie; a "keep me signed in" session carries `Expires`/`Max-Age` equal to the server-side absolute expiry and is never extended by activity. Before sign-in the login form is bound to a one-hour `__Host-magnetico_presession` cookie (`SameSite=Strict`). **Development mode** (loopback `http://` public URL only) uses the names `magnetico_session` / `magnetico_presession` without the prefix and without `Secure`, and logs a warning at startup. The `__Host-` prefix requires the browser to see `https://`, so the reverse proxy must terminate TLS for the public URL.

**Session lifetimes** are `MAGNETICO_WEB_SESSION_IDLE_TIMEOUT` (12h), `…_ABSOLUTE_LIFETIME` (168h) and `…_REMEMBER_LIFETIME` (2160h), validated at startup. All expiry decisions use the **database clock**. To avoid a write per request, `last_seen_at` is updated at most every `min(5m, idle/10)`, so an ordinary session can expire up to that much earlier than the nominal idle timeout.

**Revocation visibility.** There is no authentication cache: every request on a private route resolves its session, the owner's `active` flag and the role in one query. `web user disable` therefore takes effect on the next request; `enable` never brings sessions back (the user signs in again).

**CSRF.** In addition to the standard library's cross-origin check, every POST carries a `csrf_token` form field derived from an HttpOnly cookie (the session cookie, or the pre-session cookie for forms shown before sign-in). A missing or wrong token is a 403 page.

**Rate limiting (per process).** Failed or attempted sign-ins are limited per client address (burst 20, one more every 30 s; IPv6 per /64) and per case-folded username (burst 5, one more every 60 s; a successful sign-in refunds its unit). Exhaustion returns `429` with `Retry-After` and the same page whether or not the username exists; there is no lockout. The client address comes from `X-Forwarded-For` only when the TCP peer is inside `--trusted-proxies` (§2). With the default of one web instance this is sufficient; several instances would each keep their own counters.

**Password hashing capacity.** Verification and hashing share the process-wide limiter (§W2). When it stays saturated beyond its wait, sign-in answers `503` with `Retry-After: 5` (never a wrong-password message). A correct legacy password whose upgrade hash cannot be computed because of that saturation still signs in; the hash is upgraded at a later sign-in.

**Housekeeping.** A background task deletes expired sessions and expired one-time links about every 15 minutes (first run one minute after start). It is stopped, and awaited, before the database pool is closed at shutdown. Expired rows are ignored by every lookup whether or not they were purged yet.

**Privileges.** The documented runtime role (§4) is sufficient; sign-in uses `UPDATE users`, `INSERT/DELETE sessions` and the purge uses `DELETE one_time_tokens`.

## 7. Search, torrent details and the file browser (W4, reworked in W5)

Routes: `GET /torrents` (search, a *search* route with the search deadline), `GET /torrents/{id}` (metadata; reads at most the blob's first 12 bytes to choose the browsing mode, never decodes it) and the two JSON endpoints behind the details page's file browser, `GET /torrents/{id}/files/tree` and `GET /torrents/{id}/files?dir=&offset=&limit=` (W5; they replace the W4 HTML directory pages). `GET /` is the search landing page: the search form and a **Latest torrents** link to `/torrents`, without a torrent query; an empty search still lists the latest torrents. All need a session; the JSON endpoints answer `401` `application/problem+json` instead of redirecting. `/api/v2` is described in §9.

**Fixed limits (constants, not configuration):** file-list decode admission **192 MiB** of estimated working set (bounded queue: 32 waiters, 5 s), file-index cache **128 MiB** (LRU, entries revalidated against the database on every request and expired after 10 min), directory pages of at most 1,000 entries and 1 MiB (the UI asks for 160), search queue 4 × `SEARCH_CONCURRENCY` waiters / 5 s. A saturated decode queue or search queue answers **503 with `Retry-After`**, never a partial or empty list.

**Expected PostgreSQL log noise (#57):** a search with words, sorted by date or size, may use the ordered index for 50 ms (`MAGNETICO_WEB_SEARCH_WALK_BUDGET`) and is then cancelled and run again from the trigram index (web-v1 §6.2.7). PostgreSQL logs each such cancellation as `ERROR:  canceling statement due to statement timeout`, followed by the statement with placeholders (`$1`, `$2`), not the search words, under the default `log_min_error_statement` and `log_parameter_max_length_on_error`. If the cancelled search ran as a parallel plan, each of its parallel workers also logs a line with the same statement, typically `FATAL:  terminating background worker "parallel worker" due to administrator command`, and the server logs `LOG:  background worker "parallel worker" (PID …) exited with exit code 1`. Such a `FATAL` ends only that worker, not the web service's connection; allow for it in alerts on `FATAL`. These lines are not failures; a search that really times out is reported by the web service.

**Calibration (#57):** a cut-off first run must not be confused with a statement that someone else cancelled (for example `pg_cancel_backend`): both have SQLSTATE 57014, and only the message, in the server's language, tells them apart. So each new database connection of the web service first learns that message: twice, in a read-only transaction, it lets `SELECT pg_sleep(1)` run into a 1 ms statement timeout, and keeps the message if both say the same.

- **Cost:** about 3 ms per new connection with the database on the same host (8 round trips and the two timers; more over a network). A request that has to open a connection waits for it. Connections are replaced as they age (by default after an hour, or 30 minutes idle).
- **Log lines:** two `ERROR:  canceling statement due to statement timeout` with `STATEMENT:  SELECT pg_sleep(1)` per new connection. They are expected.
- **Privileges:** none beyond the §4 role. `pg_sleep` is executable by `PUBLIC` by default.
- **When it fails** (for example `EXECUTE` on `pg_sleep` was revoked, the timeout did not fire, or the two messages differ): searches on that connection run once, with the ordered index available, as with a budget of `0`. The web service does not report this; the PostgreSQL log shows why the probe ended.
- **Changing `lc_messages` while the web service runs:** a reload also changes the language of open connections, whose cut-off searches are then not recognised and report a search timeout. Restart the web service after such a change.
- A walk budget of `0` skips the calibration.

**Walk budget (#57):** 50 ms was chosen on a 10 % sample of a real database; full size, load and cold storage were not measured. A search whose first run would have finished just after the budget spends the budget for nothing and then does the whole second run, which for a very common word is far more work; so if searches for common words became slower, try a longer budget. `MAGNETICO_WEB_SEARCH_WALK_BUDGET=0` turns the second run off: searches for words that rarely occur together may then take seconds again, and the log lines above, the calibration's included, stop. The value is read at startup. A budget that leaves no time for a second statement before `MAGNETICO_WEB_SEARCH_TIMEOUT` has the same effect as `0` for that search.

**File-view limits (W5, constants, not configuration; rationale in `docs/wip/07F-web-ui-report.md`):** a complete tree is offered for torrents of at most **4,000 files** whose estimated JSON size is at most **1 MiB** and is refused (`422`, the browser then pages directory by directory) if the exact document would exceed **4 MiB**; serialization has its own budget of **8 concurrent responses × 4 MiB** (up to 32 MiB of buffers, separate from the 192 MiB decode gate), with a bounded 32-request queue and a 2 s wait, then `503`; the index refuses hierarchies of more than **250,000 directories or 256 levels** (`422 index-too-complex`; such torrents stay searchable and their details render; the refusal is remembered for at most 5 minutes, 1,024 entries, per blob version, so repeated requests do not repeat the decode). Neither the tree nor directory pages may be cached by a proxy (`Cache-Control: private, no-store`); only `/static/*` is immutable.

**Reverse proxy:** unchanged from §3 — the proxy's upstream timeouts must exceed the search write deadline (`SEARCH_TIMEOUT` + 10 s; with the default 60 s, allow ≥ 90 s). A cold file-list build takes 0.2–1.1 s uncontended and up to a few seconds when queued behind other builds, well below `REQUEST_TIMEOUT` (30 s), so file pages need no special proxy settings. Do not enable proxy response caching for these routes: pages and file-view JSON are per-user. `/static/*` files carry content-hashed names and `immutable` caching and may be cached freely. The UI makes no requests to any third-party host (no fonts, scripts or analytics); the Content-Security-Policy is unchanged (`default-src 'self'`, no inline scripts or styles). The file browser needs JavaScript in the browser; everything else works without it.

**Memory — recommendation for a container of about 1 GiB with 2 vCPU** (measured, see `docs/wip/07E-web-search-details-report.md` §7; verified in a real 1 GiB cgroup with swap disabled and a 200 % CPU quota):

- Set a hard container memory limit of **1 GiB** and `GOMEMLIMIT=768MiB` (about 75 % of the limit). Under a deliberately cold-heavy mixed workload (32 file clients + 4 searchers + logins) the process peaked at **≈ 750 MiB cgroup memory** (RSS ≤ 740 MiB), with no OOM kill, in every `GOMEMLIMIT` setting tested (unset, 640, 768, 896 MiB). `GOMEMLIMIT` changed the peak by only tens of MiB because the live heap is already bounded by the decode gate and the cache; its job is to make the collector work harder before the hard limit, not to shrink the budgets. Treat it as a safety margin, not as a proof against OOM: pathological blobs can exceed the weight estimate (measured up to 2.1× for trie-encoded long paths), and one process-wide limit cannot protect against that.
- Allow for PostgreSQL connections: `POOL_MAX_CONNS` (default 10) with `SEARCH_CONCURRENCY` ≤ pool − 2 keeps login and details responsive during heavy searches and decodes.
- The target "peak RSS ≤ 640 MiB at 32 concurrent clients" was **not met** in the worst mixed workload (≤ 740 MiB); plan for ≥ 1 GiB, not 768 MiB.
- On shutdown the file-index cache stops after in-flight requests drain and before the database pool closes; the stop is logged with the cache counters (`file index cache stopped`).
- **Directory addressing (W5).** Directories are addressed by short positional paths (at most 256 numeric components, under 2 KB), so the W4 limitation for very long directory URLs no longer exists and the 16 KiB request-header limit is no longer a concern for the file browser. A hierarchy beyond the index limits is the only case in which a valid torrent cannot be browsed.

### Capacity and memory (measured, W9)

Measured on one host with synthetic data (3.5 million torrents, about 20,000 with file blobs); see `docs/wip/07J-web-integration-security-report.md` for the method and its limits. These are observations, not guarantees for another deployment.

* **Search slots.** Searches share `MAGNETICO_WEB_SEARCH_CONCURRENCY` slots (default 4); a request that cannot get a slot within a few seconds is answered `503` with `Retry-After`. That is the capacity limit: with the default, interactive users (about one request per second each, no result paging) were served within a 5 % busy share up to about 150 simultaneous users and exceeded it at 400; when a third of the searches also continue to two further result pages, 150 users already saw about 8 % busy answers on the benchmark host; with 8 slots the bound held at 400. Raise it only together with `MAGNETICO_WEB_POOL_MAX_CONNS` (slots must stay at most the pool size minus 2); the right value depends on the database and CPUs.
* **Overload is safe.** Far above capacity the service sheds with bounded `503`s, every other outcome stayed clean, and it was back to normal latency immediately after the load stopped.
* **Memory.** Recommended for the web container: a **1 GiB** limit with **`GOMEMLIMIT=768MiB`** (a soft limit on the Go heap, a different number from the container limit). Observed peaks on typical file lists were about 630 MiB resident and 660–730 MiB of container memory including page cache; the bounded structures that set it are the 128 MiB file-index cache, the 192 MiB decode budget and about 25 MiB of cached feed pages. 512–640 MiB containers also survived the typical-shape test but leave no margin for adversarial file lists and are not recommended. Ingest: 1 GiB with `GOMEMLIMIT=256MiB` (observed 139 MiB at 20 records per second).

## 8. Accounts, email and credentials (W6)

**Routes.** `GET /account?tab=profile|invitations|rss|api` and the `POST` actions below it (password, email, email/resend, email/remove, API and RSS tokens, token and invitation revocation); public `/register/{code}`, `/password/forgot`, `/password/setup/{token}`, `/password/reset/{token}`, `/email/verify/{token}`. Every `POST` carries the CSRF token (session-bound on the account page, pre-session-bound on public forms). Pages that show or are reached through a credential send `Referrer-Policy: no-referrer` and `Cache-Control: private, no-store`.

**Invitations.** A user sees and revokes only their own pre-minted invitations (`INVITE_QUOTA` at account creation or registration); there is no self-service creation. Further invitations: `web user invite add`.

**Tokens.** At most 50 unrevoked API tokens and 50 unrevoked RSS tokens per user; creation is limited to a burst of 10 and one more every 6 minutes per account and type. Plaintext is shown once; only SHA-256 is stored. **Revoked rows are kept** (no database role may delete token rows) and there is no lifetime cap on them: with the creation limit this grows slowly, but operators who care should watch `magnetico_web.api_tokens` and `rss_tokens`, and a future operator command may prune old revoked rows.

**Removing an address.** The account page can remove an account's email address (verified or not) with the current password, also without SMTP. Removing a verified address, or replacing it with a different verified one, **deletes every outstanding password setup/reset link of that account**, including one an administrator issued with `web user reset-password` (links carry no origin); re-issue it afterwards.

**Passwords and pending confirmations.** Every password write (the account page's password change, a completed reset or setup link, `web user set-password`) deletes the account's outstanding email confirmation links in the same transaction. This is separate from the address itself: a verified address stays verified (and stays the recovery channel) and an unverified one stays stored and unverified; only the link that was waiting is cancelled, so a pending *replacement* address must be requested again afterwards. A request that was authorized before the change cannot create a new pending link after it. Sessions, API tokens and RSS tokens follow the unchanged revocation rules above.

**Email is optional.** Without `MAGNETICO_WEB_SMTP_HOST` the profile page says email is unavailable, `/password/forgot` says recovery is not available, and sign-in, tokens, password change and administrator-issued links work as before. Users then get no prompt to verify their address, and administrators see a diagnostic on the admin overview (`/admin`) saying that SMTP is not configured ([`operator-statistics.md`](operator-statistics.md), "Diagnostics"). With SMTP configured:

* A signed-in user whose stored address is unverified sees a warning asking to verify or remove it.
* `MAGNETICO_WEB_SMTP_SECURITY` is `starttls` (submission, usually port 587) or `tls` (implicit TLS, usually 465). There is **no plaintext mode and no fallback, loopback included**: if STARTTLS is not offered, or the certificate does not verify (system root certificates, the configured host name as the expected name, TLS 1.2 or newer), nothing is sent and no credential is transmitted. There is no option to skip verification. To trust a private CA, point `SSL_CERT_FILE` (or `SSL_CERT_DIR`) at it in the service's environment; that replaces the system roots for the whole process.
* The username and `MAGNETICO_WEB_SMTP_PASSWORD` are optional but must be given together; the password is environment-only and is never logged.
* Mail is queued in memory (capacity 32 messages queued or in flight, two workers, 30 s per message, jobs older than 15 minutes are dropped unsent). Nothing is persisted: a restart loses queued mail, and a user can request a verification email again from the account page. A password-recovery message that cannot be queued is silently dropped (the page answer never depends on it). The logs carry only the failure category (for example `tls`, `starttls-missing`, `auth`, `rejected`, `timeout`), never an address or a link.
* Password-reset and setup emails state that completing them signs the user out everywhere, revokes **all API tokens and all RSS tokens and feed URLs** and cancels any email confirmation link that is still waiting (the stored address does not change). The confirmation email says its link stops working if the password is changed or reset first.

**Privileges.** The documented runtime role (§4) is sufficient: token creation and `last_used_at` use `INSERT`/`UPDATE`, one-time links and sessions use `DELETE`, the tracker list uses `SELECT` on `trackers`. The real-binary test runs the whole feature set under exactly those grants.

## 9. API v2, RSS feeds, magnet links and documentation (W7)

| Path | Credential | Notes |
|---|---|---|
| `GET /api/v2/torrents`, `/torrents/{id}`, `/torrents/{id}/files/tree`, `/torrents/{id}/files` | API token (`mgt_…`) in `Authorization: Bearer` only | JSON, `private, no-store`; same limits as the web file browser (§7) |
| `GET /api/v2/feeds/latest.rss?feed_token=` | RSS token (`mgf_…`, or a migrated legacy token) in `feed_token` only | RSS 2.0, newest 1,000 per page, `page` 1–10; `atom:link` `first`/`previous`/`next` (RFC 5005, page number only, append your token) |
| `GET /api/v1/feed/rss/last` (deprecated; on unless `MAGNETICO_WEB_RSS_V1_ENABLED=false`) | RSS token in the `api-token` header, cookie or query | same items, no paging links; failures use the legacy JSON envelope; `page=1` is now the newest 1,000 (clients may see up to 1,000 recent items they have never seen once after the upgrade; GUIDs are info hashes) |
| `GET /magnet/{infohash}` | none | `307` to `magnet:?xt=urn:btih:…&tr=…` with the configured trackers, no name; never looks the torrent up |
| `GET /api`, `/api/v1`, `/api/v2`, `/api/{v1,v2}/openapi.yaml` | session cookie (anonymous requests are redirected to `/login`) | `noindex`, `private`; interactive documentation (Swagger UI, vendored; "Try it out" is `GET` only and uses a token the user pastes in) |

* **Credentials are separate.** API tokens never open a feed and RSS tokens never open the JSON API; a revoked, expired or suspended (owner disabled) token fails on its very next request, and `disable`/`enable` leave token rows untouched. A password reset revokes both types.
* **Feed URLs and feed requests carry a credential.** The v2 feed takes `feed_token` in the query string; the deprecated v1 feed takes the RSS token in the query (`api-token`), **or in the `api-token` request header or cookie**. The service never logs query strings, headers or cookies, never echoes the token, sends `Referrer-Policy: no-referrer` and `Cache-Control: private, no-store`. **Keep the reverse proxy's access log off, or drop the request path and all headers from it** (§3, "Proxy access logs": the tested Traefik configuration; Traefik cannot mask a query parameter, and `redact` is ignored for the path), and do not enable response caching for these paths (a cache key that includes the query would store a per-user URL; the pages are cheap and the service caches the rendered page for 60 s itself, after checking the token). Failures are rate limited per client address (burst 20, one more every 10 s) and successes per token.
* **Switching the v1 feed off.** `MAGNETICO_WEB_RSS_V1_ENABLED=false` (file key `rssV1Enabled: false`, flag `--rss-v1-enabled=false`) leaves `/api/v1/feed/rss/last` unregistered: it answers `404` like any unknown path, for every transport, and nothing sent to it is read as a credential, rate limited, looked up or marked as used. The v2 feed is unaffected, and migrated legacy tokens keep working there (`/api/v2/feeds/latest.rss?feed_token=<legacy token>`). The account page's RSS section then tells users that the old address is switched off; the `/api/v1` documentation page stays available. The service logs `rss v1 feed disabled` at startup. Default `true`, so existing torrent-client URLs keep working after the upgrade unless the operator decides otherwise.
* **Tracker list.** Loaded from `magnetico_web.trackers` at startup (startup fails if it cannot be read), refreshed at most every `TRACKER_CACHE_TTL` by one background task, last good list kept if a refresh fails (a warning is logged). Edits made with `web tracker …` appear within the TTL. `/magnet` and every magnet link use this snapshot and never wait for the database.
* **Tracker availability check (#74).** To help prune dead trackers, the web service checks every tracker once per `TRACKER_CHECK_INTERVAL` (default 24 h, first run a few minutes after start, counted from the oldest of the latest results so that restarts do not repeat it) and `/admin/trackers` shows the result and lets an administrator check one tracker or all at once: status, time of the check, time of the last answer, number of consecutive failed runs and latency. The check is a handshake only: the BEP 15 connect request for `udp://` trackers (to the first IPv6 and the first IPv4 address), a `GET` of the announce URL without announce parameters for `http(s)://` trackers (an `info_hash`, `peer_id`, `port` and the like in the stored URL or a redirect target is removed, while the path and other query components such as a passkey are kept; an empty query, `?`, is sent when none is left; any bencoded dictionary counts, even a `failure reason`); `ws(s)://` trackers are not checked. No info hash is sent, so the server never joins a swarm. The stored detail is classified text only, never the URL or what the tracker answered. A failure that may be transient is probed again after 30 s and after 2 min, so one lost datagram does not mark a tracker dead. Trackers that resolve to private, loopback or other non-global addresses are refused without a packet. **Egress:** with the check on, the web container makes outbound UDP and HTTP(S) connections to the trackers' hosts (a dozen small exchanges a day with the seeded list); turn it off with `MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false` (which also turns off the checks on `/admin/trackers`) if the web host must not reach the Internet, and use `magnetico web tracker check` from a host that may. Results are written as the runtime role (`SELECT, INSERT, UPDATE` on `magnetico_web.tracker_status`, §4). A run holds one more database connection, besides the pool (`POOL_MAX_CONNS`), for its run lock.
* **Documentation pages and CSP.** The interactive pages use the normal policy plus `img-src 'self' data:` (the renderer's stylesheet uses inline `data:` icons) — no inline script or style, no `eval`, no other origin; the relaxation applies to `/api/v1` and `/api/v2` only. Whether the renderer runs cleanly under this policy in real browsers has **not** been verified on the development VM.
* **Reverse proxy timeouts** are unchanged (§3): `/api/v2/torrents` is a search route (`SEARCH_TIMEOUT` + 10 s write deadline); every other new route is an ordinary request (`REQUEST_TIMEOUT` + 5 s).


## 10. Migrating the legacy PHP accounts

The procedure, including `magnetico migrate users`, its verification and the first administrator, is in
[`migration_0.8.0.md`](migration_0.8.0.md) (§§4.5, 4.7 and 8). In short: the import copies users, invitations and
password hashes (rehashed at the first sign-in) and turns every legacy API token into a legacy RSS token, in one target
transaction, as the owner of the `magnetico_web` tables; the legacy source is set with
`MAGNETICO_MIGRATION_USERS_SOURCE_DSN` only and is never written; `migrate users verify` runs right after the import,
before any account is changed. The design record is `docs/wip/07H-user-migration-plan.md`.
