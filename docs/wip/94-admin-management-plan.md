# Task 94: Admin UI management capabilities (#94), implementation plan

**Status:** approved by the owner (2026-12-05). **Branch:** `feat/94-admin-management` from `origin/master` `f9b966b8`. Related: #95 (audit log, 0.10.0).

## Context

The administrator section (`/admin`) is read-only: every route is `GET`, and users, invitations, trackers and crawler credentials change only through the operator CLI (web-v1 §1.4, §6.1.2, AGENTS.md "Statistics, telemetry and the administrator section"). Issue #94 (milestone 0.9.0, spec changes pre-approved by the owner) adds management from the UI:
- **Crawlers:** add, rotate the token, disable (and enable).
- **Users:** a user page; enable/disable; reset password; revoke API tokens; revoke RSS tokens; add invites (a popup asking for the count, plus confirmation); revoke unused invites; an invite graph placeholder (disabled).
- **Trackers:** add, remove, edit; check one or all.

#95 (admin audit log, 0.10.0) must be easy to add later. Every action already has an actor (the guard's `access.Principal`), and every write runs as one transaction where the audit row can later go.

**Owner decisions (this session):**
1. Move the crawler registry out of `internal/ingest` into a neutral package.
2. The admin never sees invitation codes. Invites created for a user appear on that user's `/account`.
3. Confirmation uses a modal `<dialog>` (admin.js). Without JS, the trigger is a link to a GET confirmation page with the same form.
4. A reset/setup link is shown once to the admin (no-store), as `web user reset-password` prints it.

## Workspace

- Branch `feat/94-admin-management` in its own worktree.
- Nothing is pushed and no PR is opened unless asked.
- The first commit is this plan, plus a row in `docs/wip/README.md`.

## Design

### Routing and security
- **New access class `AdminForm`** in `internal/web/server/server.go`. It is `POST`-only and enforced at registration, like `Session`. Its guard is `adminGuard`, which already runs the session CSRF check before the role check (`internal/web/auth/guards.go:114`, `auth/admin.go:15`).
- **`Admin`/`AdminJSON` stay GET-only.** "No mutation through `Admin`" still holds. Install the new guard next to the others in `internal/web/auth/auth.go:136`.
- **One URL per action.**
  - `GET /admin/<resource>/{id}/<action>` (Admin class) renders the no-JS confirmation page.
  - `POST` on the same path (AdminForm) performs the action.
  - Success redirects 303 to the resource page with `?done=<slug>`. The page maps the slug to a fixed success callout, like `account/page.go:23` `notices`.
  - Errors re-render the page with an error callout and 400/404/409.
- **Secret responses** (crawler token, reset link) render 200 directly. They are `private, no-store` with `Referrer-Policy: no-referrer`, other callouts are suppressed, and the page has a copy button. This follows `account.go:192` `secretPage` and `page.go:437` `postCreateToken`.
- **Self-protection:** an admin cannot disable their own account. The action is refused with 409 and the control is not offered. `set-role` stays CLI-only, because the issue does not list it.
- **Missing database grants:** each action probes its privilege with `has_table_privilege` or `has_column_privilege`, the same way `admin/stats/ingest.go:46-100` probes. Without the privilege, the control is rendered disabled with a short explanation. A 42501 error at write time maps to an error callout.
- **Interim audit trail, ready for #95:** one structured log line per action: `admin action` with the actor user id, the action, the target kind and id, and the outcome. It never carries a secret, a URL token or a code. Mutations run through one place, `internal/web/admin/manage` (new). Its functions take the `access.Principal` and call `p.Check()`. Each store write is a single transaction, so #95 only adds an insert inside it.

### Confirmation UI
- **Template partial `confirm`:** a trigger `<a href="…/action" data-confirm="dlg-id">` and a `<dialog id="dlg-id">` holding the real `POST` form with CSRF, any input (for example the invite count) and Confirm/Cancel buttons.
- **`admin.js`** (static, so the CSP allows it) intercepts clicks on `a[data-confirm]`, calls `showModal()` and closes on Cancel or Escape. Without JS the link opens the GET confirmation page, which renders the same form.
- **Plain POST buttons** without confirmation: enable a user or crawler, check one tracker, check all trackers.

### Crawlers
- **Move `internal/ingest/crawlers`** (`name.go`, `store.go`, `token.go`, tests) to `internal/crawlercred` with `git mv`, because `internal/ingest/crawlerauth` already uses the obvious name. Update the importers: `internal/app/ingest_crawler.go`, `internal/ingest/crawlercli`, `internal/ingest/crawlerauth`, `internal/ingest/server/service.go` and the tests. The boundary test (`internal/web/boundary_test.go`) stays unchanged, because only `internal/ingest/...` is forbidden.
- **No `token_hash` in what the web role reads back.** Check that the `RETURNING` and `WHERE` clauses of `Add`, `RotateToken` and `SetEnabled` never read `token_hash`; adjust them if they do. `LookupDigest` stays ingest-only.
- **UI:**
  - An "Add crawler" form (name) on `/admin/crawlers` posts to `POST /admin/crawlers` and shows the secret page with the id and the `mgc_` token. The page says the token is shown once and how to set `MAGNETICO_CRAWL_INGEST_TOKEN`.
  - On `/admin/crawlers/{id}`: rotate token (confirm, then secret page), disable (confirm), enable.
  - Every page notes that changes reach a running ingest within 60 s (crawler-ingest-delivery-v1 §5).
- **Availability:** only when `magnetico_ingest` is in the web database and the role has the grants. Otherwise the controls are disabled with an explanation, like the stats pages.
- **Caches:** add `Service.Invalidate()` to `internal/web/admin/stats/service.go`. It drops the overview, crawlers and crawler snapshot entries, and it runs after each crawler mutation.
- Error messages reuse the wording of `crawlerErrorDetail` (`internal/app/ingest_crawler.go:23`). Move that wording into `crawlercred` if both callers need it.

### Users and invitations
- **`GET /admin/users/{id}`** (new data function `data.Store.User(p, id)`, explicit column lists, no secrets):
  - profile: role, state, email state, created, last sign-in, invited by;
  - API and RSS tokens: name, created, last used, expires, revoked or suspended; no hash, legacy tokens masked;
  - invitations: id, status, used by, created, expires, revoked; never `code`;
  - a disabled "Invite graph" control (reserved).
- Usernames on `/admin/users` and the "used by" and "invited by" cells link to this page.
- **Actions**, each keyed by user id:

| Action | Store method |
|---|---|
| disable / enable | `Disable` / `Enable` |
| reset password | `IssuePasswordLink`: secret page with the link and the §4.9.6 warning |
| revoke API tokens | new `RevokeAPITokens` on `revokeAPITokensTx` (`accounts/store.go:161`) |
| revoke RSS tokens | new `RevokeRSSTokens` on `revokeRSSTokensTx` |
| add invites (count 1–1000, in the dialog) | `CreateInvites`; codes discarded, success callout says the user sees them on `/account` |
| revoke all unused invites | new `RevokeUnusedInvites` |
| revoke one invite | `RevokeInvite`, from the user page and `/admin/invitations` |

- **Id-based operations.** The store methods are keyed by username today, and they lock with `lockUserByName … FOR UPDATE` (`accounts/store.go:127`). Add a `lockUserByID` and let the CLI (name) and the web (id) share one transaction body through a small internal user reference. The CLI behaviour does not change. Every new store method is one `inTx`, so #95 adds its insert there.
- All of these writes are already covered by the runtime role's grants (`internal/web/webschema/privileges.go:39-51`).

### Trackers
- **Move `TrackerStore`** from `internal/web/admincli/trackers.go` into `internal/web/trackers` as an editor with typed errors. The CLI maps those errors to its `CommandError`. Add `Update(ref, url)`: validate with `accounts.ValidateTrackerURL`, keep it unique, and delete that tracker's `tracker_status` row in the same transaction under `advisory.TrackersWrite`. Position changes reuse `Move`.
- **Pages on `/admin/trackers`:**
  - an add form (URL, optional position);
  - per row: edit (`GET /admin/trackers/{id}/edit` is a form with URL and position, `POST` saves), remove (confirm), check;
  - a "Check all" button.
  - After each write, refresh the in-process tracker snapshot cache (`webtrackers` cache created in `assemble.go:169`). Add a `Refresh` method if none exists (§8.3.5 explicit invalidation).
- **Grants:** move `INSERT, UPDATE, DELETE ON magnetico_web.trackers` from the operator extra (`privileges.go:53-55`) to the runtime role.
- **Manual check (asynchronous):** a new `trackercheck.Manual` added through `srv.AddBackground`, so its runs get the server lifetime context and are cancelled at shutdown.
  - The request takes the run lock synchronously with `Store.Lock`, a try-lock that answers at once. `ErrBusy` maps to the callout "A check is already running".
  - Probing and `Record` then run in a goroutine. The request redirects with `done=check-started`.
  - The page shows "check running" while an in-process run is active.
  - A one-tracker check calls `Runner.Check` with one `Target`.
- **Controls when the scheduled check is off:** if `MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false`, the check controls are disabled. Turning it off means the web host must not reach the Internet (`docs/web-deployment.md:343`). The explanation points to `magnetico web tracker check`.
- **Scheduling fix:** `Job.untilDue` (`trackercheck/job.go:118`) counts from the newest stored result, so a one-tracker check would postpone the full run. Change `NewestCheck` to the **oldest** latest result among trackers that have one. A full run gives every tracker the same `checked_at`, so restart behaviour is unchanged, a one-tracker check no longer moves the schedule, and new unchecked trackers are ignored. This changes §8.3.6, and the change is part of the spec amendments.

## Spec and docs (web-v1 revision 14, approved by the owner in #94)

- **web-v1 sections:**
  - §1.4: remove "administration mutations" from the non-goals.
  - §2.7: runtime grants for `trackers` and the optional crawler writes.
  - §4.2.3: what `admin` grants.
  - §4.10: the tracker CLI is no longer "interim"; add `edit`, which follows the store.
  - §6.1: route table.
  - §6.1.2: rewrite. `Admin`/`AdminJSON` stay GET; `AdminForm` is POST with CSRF; confirmation, secret display, self-disable refused, log line.
  - §8.3.2 and §8.3.5: the Admin UI now exists.
  - §8.3.6: manual check, schedule from the oldest result, controls disabled when the check is off.
  - §11: the confirmation pattern.
  - §12: acceptance rows.
  - New §14.15 "Revision 14 (#94)".
- **Other specs:**
  - crawler-ingest-delivery-v1: the grant sentence at about :366.
  - crawler-telemetry-v1: "read-only" at about :902.
- **Grants:** `docs/web-deployment.md`:
  - §4 grants blocks, which tests execute verbatim: move the trackers DML to `_rt`; add the optional column-level crawler `INSERT`/`UPDATE` to the stats-grants block;
  - the read-only sentence at :225;
  - §5;
  - §9 about manual checks.
  - Also `UPGRADE.md`, for the grant change.
- **Docs that describe the section as read-only:** AGENTS.md:46-47 (keep the privacy rule and drop "read-only, no mutation"), README.md:46, docs/operator-statistics.md:15-17, docs/crawler.md:73-84, `internal/web/admin/admin.go:1-6` and the `data` package doc comments.
- **`docs/projects_differences.md`:** table, trade-offs, Mermaid edges labelled "read-only", non-goals, last-updated date.

## Steps (one commit or a few per step; each builds and brings its tests)

1. Plan doc and the wip README row.
2. Move the crawler registry to `internal/crawlercred`. A pure move plus import updates; tests unchanged.
3. Add the `AdminForm` access class and router check. Replace the assertions of `TestAdminRoutesAreGetOnlyAndInTheAdminClasses` and `TestMutatingMethodsAreRefusedAndRunNoHandler` (`internal/web/admin/admin_test.go:50,89`): Admin/AdminJSON stay GET-only, and every non-GET `/admin` route is AdminForm. Extend `TestEveryAdministratorRouteIsInTheWebSpec` (`internal/repocheck/statistics_docs_test.go:167`) to POST and to the new files. Keep `TestOnlyTheGuardGrantsAPrincipal`.
4. Store work:
   - accounts: id-based variants, `RevokeAPITokens`, `RevokeRSSTokens`, `RevokeUnusedInvites`;
   - the tracker editor move and `Update`;
   - `trackercheck.Manual` and the oldest-result schedule;
   - `stats.Service.Invalidate`;
   - runtime grants in `privileges.go`.
5. UI framework: the `confirm` partial, the admin.js dialog, the secret page, `done` callouts, and `manage` with the action log line.
6. User page and user and invitation actions.
7. Crawler actions.
8. Tracker actions and checks.
9. Spec revision 14 and every doc listed above.
10. End-to-end tests in `internal/e2e/cli` and the report `docs/wip/94-admin-management-report.md`.

## Tests

- **Router and auth:**
  - Each POST route: anonymous → `/login`; `user` role → 403; missing or wrong CSRF → 403; cross-origin → refused.
  - A disabled admin is refused on the next request.
  - AdminForm registration of `GET` panics.
- **accounts (pgtest):**
  - API revocation leaves RSS tokens and sessions alone, and RSS revocation leaves API tokens alone (§4.7.0).
  - `RevokeUnusedInvites` leaves used and revoked invites as they are.
  - The id-based variants have the same semantics as the name-based ones, including the concurrent disable versus registration race (§12.4b).
- **crawlercred:** the existing tests, plus "the web runtime role can add, rotate and disable with the documented grants and still cannot SELECT `token_hash`".
- **trackers:** `Update` validation, uniqueness, status row cleared, positions; the runtime role can now write.
- **trackercheck:**
  - Manual busy and lock behaviour against fake loopback trackers only (§12.13).
  - Shutdown cancels a run.
  - The schedule ignores a single-tracker check.
- **admin handlers:**
  - Each action runs, then redirects with its callout, or renders its error.
  - Self-disable is refused.
  - Secret pages carry `no-store` and `no-referrer` and render nothing else secret.
  - The user page never renders a code or hash. The repocheck credential-column test still passes.
  - Controls are disabled when a grant is missing or the check is off.
- **UI:** accessibility test of the dialog and confirmation pages; jstest for the admin.js dialog (the existing Node self-tests).
- **e2e (`internal/e2e/cli`):**
  - Real binary: add a crawler through the web, then ingest accepts the token. Rotate it, then the old token is refused within 60 s. Disable it, then it is refused.
  - Reset link works from the web.
  - The restricted-role grant blocks from `docs/web-deployment.md` let every action succeed.

## Verification

From the worktree (`TMPDIR`/`GOCACHE` under `/home/herdr/tmp/94-admin-management`; disposable PostgreSQL 17 only):

```sh
go build ./... && go build -o magnetico ./cmd/magnetico
go vet ./... && go vet -tags loadtest,diag ./...
golangci-lint fmt --diff ./... && golangci-lint run ./...        # 0 issues
MAGNETICO_TEST_POSTGRES_DSN=… MAGNETICO_TEST_REQUIRE_POSTGRES=1 go test -count=1 \
  ./internal/web/... ./internal/crawlercred ./internal/ingest/... ./internal/repocheck    # narrow first
MAGNETICO_TEST_POSTGRES_DSN=… MAGNETICO_TEST_REQUIRE_POSTGRES=1 go test -p 3 ./...       # full
```

- **Manual check:** run `magnetico web` against a disposable seeded database (`magnetico dev seed-torrents`, an admin created through the CLI) and use every action, with and without JS. Tracker checks run only against loopback fakes.
- A real-browser check of the dialog needs the owner's permission first, so it is asked for at the end.
- Remove the temporary directories and containers afterwards.
