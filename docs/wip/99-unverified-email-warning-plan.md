# Task 99: universal callouts and the unverified-email warning (#99), implementation plan

**Status:** approved by the owner; **implemented**, awaiting review. The owner approved the web-v1 amendments on
2026-12-02; the "proposal" marking described below has been removed. Related issues: #100 (administrator diagnostics component, part of this task) and #101
(follow-up: more diagnostics checks).

**Branch:** `feat/99-unverified-email-callouts` from `origin/master` `4899504f`. The branch stays open for later
changes; a pull request is opened only when asked.

## Context

Every user migrated from 0.7.x has an **unverified** email. Today only `/account` says so. Issue #99 asks for two
things:

- A **universal callout** element: several kinds, formatted text, links and buttons, several shown at once.
- Using it, a **permanent warning** that pushes the user to a deliberate choice: **verify** the address or **remove**
  it.

### Owner decisions

**What gets migrated**

- Every `.notice` that is **not in-form validation** moves to the component.
- In-form validation errors keep their place and their current `.notice error` markup.

**The user warning**

- Who sees it: a user with a **stored, unverified address**, and only when **SMTP is configured**.
  - With SMTP configured, it shows on every signed-in page, the account page included.
  - Without SMTP, no user sees it.
  - It is computed on every request from the session lookup and the configuration, so it appears on the first request
    after a restart that adds SMTP.
- **No address, no warning.** Having no address is a documented privacy option.
- **Not dismissible.**
- **Not on the Swagger pages** (`/api/v1`, `/api/v2`). This is expected: they have their own layout and CSP.

**Admin diagnostics**

- New: an admin-only **diagnostics** component that helps administrators keep the instance in check.
- Its findings show as **dismissible** callouts on the admin overview (`/admin`).
- The first check: **SMTP not configured.** The finding says users cannot reset their password by email, and that
  configuring SMTP fixes this.
- More checks come later (no crawlers configured, statistics schema missing, …). A follow-up issue tracks them.

**The component**

- Other callouts may be dismissible, case by case.
- Kinds are `info`, `success`, `warning` and `error`. There is no `critical` kind.

## Design

### Data path (no extra query)

- **`accounts.LookupSession`** (`internal/web/accounts/sessions.go`) already joins `users`.
  - It adds the column `COALESCE(u.email,'') <> '' AND u.email_verified_at IS NULL`, exposed as
    `Session.EmailUnverified`.
  - This matches `EmailState=="unverified"` in `account/page.go`: a pending replacement does not clear it; a pending
    address with no stored one, or no address at all, does not set it.
  - web-v1 §4.2.2 ("the same lookup") is kept.
- **The `auth` guard** (`auth/guards.go`) stores `emailUnverified` and `mailEnabled` in the **unexported** `authed`
  context struct. `mailEnabled` comes from `cfg.RecoveryLink`, which is `SMTPConfigured()` in `assemble.go`; its doc
  comment is updated. `Principal` is unchanged.
- **New `auth/chrome.go`** with `func Chrome(r *http.Request) ui.Chrome`.
  - It fills `Username`, `CSRFToken` and `IsAdmin`.
  - It appends `ui.UnverifiedEmailWarning(csrf)` when `emailUnverified && mailEnabled`.

### Admin diagnostics (`internal/web/admin/diagnostics`, new)

**Types**

```go
// Finding is one problem an administrator should know about.
type Finding struct {
    ID    string         // stable slug, e.g. "smtp-unconfigured"; also the dismiss key ("diag-"+ID)
    Kind  ui.CalloutKind // info | warning | error
    Title string
    Body  []ui.Block
}

// Check inspects one aspect of the instance. It is read-only and cheap,
// and never reads credentials or content.
type Check struct {
    ID  string
    Run func(ctx context.Context) (Finding, bool, error) // false = no problem
}

type Set struct{ checks []Check }

func New(checks ...Check) *Set
func (s *Set) Run(ctx context.Context, log *slog.Logger) []Finding // in order; a failing check is logged (id + error type) and skipped, never breaks the page
```

**Behaviour**

- The first check is `SMTPUnconfigured(configured bool) Check`. It reads only configuration, with no database access.
- `assemble.go` builds the set and passes it to `webadmin.Install`. This follows the existing `TrackerCheck{…}`
  parameter pattern.
- The overview handler runs the set on every request and converts each finding into a dismissible `ui.Callout` with
  `DismissKey: "diag-"+ID`, placed in the stack.
- Other admin pages do not run the set.

**Rules**

- `AGENTS.md` admin rules: checks are read-only and use explicit column lists if they ever query anything. They never
  select credentials, payloads or info hashes.
- Statistics and telemetry are never affected by the checks.
- The admin JSON API (`/admin/api/overview`) is unchanged. Diagnostics are HTML-only for now.

### Component (`internal/web/ui/callout.go`, new)

**Types**

- `CalloutKind`: `info | success | warning | error`.
- `Span{Text; Strong, Code bool; Href}`.
- `Block{Text []Span; Items [][]Span}`: a paragraph, or a list.
- `CalloutAction{Label, Href, Post, CSRFToken; Primary}`: a GET link or a POST form.
- `Callout{Kind, Title, Body []Block, Actions, Dismissible bool, DismissKey string}`, with `Role()` and `Icon()`.

**Safety:** formatted text is structured spans only, never `template.HTML`. Text is auto-escaped, and html/template
sanitizes `Href`. gosec G203 stays clean.

**Dismissal** is a JavaScript enhancement in the `data-copy` style:

- The close button is rendered `hidden`; `app.js` reveals it.
- Without JavaScript, the callout simply stays.
- With a `DismissKey`, `app.js` remembers the dismissal in `localStorage` (per browser) and hides the callout on the
  next load. A short flash is possible because `app.js` is deferred.
- No request is made, so the admin section stays GET-only and read-only (`AGENTS.md`).
- Who uses it:
  - success feedback: dismissible, no key;
  - the admin SMTP notice: dismissible, with a key;
  - the email warning: never dismissible.

**Holders**

- `Callouts []Callout`: a holder with an **unexported** method `stackCallouts()`.
- `Chrome{Username, CSRFToken, IsAdmin; Callouts}`: signed-in pages embed it.
- **Implementation difference from the approved plan:** the login, register and forgot-password pages do **not** embed
  `ui.Callouts`. Their callouts are built in the template. Only login has page-level ones, placed in the stack through
  a layout block named `stack`; register and forgot password show theirs in place, inside their card. The admin
  templates place their own page-level callouts through the same block.

**FuncMap**

- `callouts(any)`: type-asserts the unexported interface. Pages without a holder (error, message) get nil, so there
  are no missing-field errors.
- `callout(kind, parts...)`: builds a callout in the template. An unknown kind or part type fails the render.
- `strong` and `code`: span helpers.

**`layout.html`**

- New templates `callout` and `callout-spans`.
- The **stack** goes at the top of `<main>`, before `{{template "content"}}`. That puts it above the h1, between the
  header and the search field.
- **Contextual** callouts use the same `callout` template **in place**.

**ARIA**

| Kind | Role |
|---|---|
| error | `alert` |
| success | `status` |
| info, warning | none: read in document order |

There is no extra landmark or heading.

**CSS** (`app.css`)

- New: `.callout`, `.callout-{kind}`, `.callout-title`, `.callout-actions` (flex, wrapping), `.callout-dismiss` and
  `.callout-stack`.
- Colours reuse the existing tokens. One new token, `--warning-bg`, goes into all three theme blocks
  (`TestThemesDefineTheSameTokens`).
- `.notice` and `.notice.error` stay for in-form validation. Variants with no remaining user (`ok`, `warning`,
  `recovery*`, `.secret-reveal .notice`) are removed, each grep-checked first.
- Visible change: the recovery-unavailable block turns from red to amber, because it becomes kind `warning`.

### Wording (draft; final polish allowed; the owner approves it in the pull request)

**User warning** (kind warning, stack, not dismissible)

- Title: **Verify or remove your email address**
- Text: "Your email address is not verified. Verify it if you want to be able to reset your password by email, or
  remove it if you do not need password reset. Password reset by email is unavailable while the address is
  unverified, and stays unavailable if you remove it. This warning keeps showing until you choose."
- Actions:
  - [Send verification email] (primary): POST `/account/email/resend`. This is the existing route with CSRF and its
    per-account limit. It redirects to `/account?tab=profile&done=email-resent`.
  - [Remove email address]: links to `/account?tab=profile&open=remove-email#remove-email`. `open` is whitelisted in
    `getAccount` and sets `AccountPage.OpenRemoveEmail`, which renders the panel open. The fragment targets the form
    inside the panel so the browser can reopen it after the user collapses it.

**Diagnostic `smtp-unconfigured`** (`/admin` overview, kind warning, stack, dismissible, key
`diag-smtp-unconfigured`)

- Text: "Password reset by email is unavailable to users of this server because SMTP is not configured. Configure SMTP
  to let users verify their addresses and reset their passwords by email." It links to the SMTP section of
  `docs/web-deployment.md` if a stable in-app or docs link exists; otherwise text only.

### Page data wiring

| Page | Change |
|---|---|
| torrents | Drop the local `chrome`/`chromeOf` (`torrents.go`); landing, list and details embed `ui.Chrome` from `auth.Chrome(r)`. |
| admin | `chrome{ui.Chrome; Tab; Tabs}` (`admin.go`); the test literals change. The overview appends the diagnostics findings to `Callouts`. |
| apidocs | `api_index` renders with `auth.Chrome(r)`. |
| account | `ui.AccountPage` embeds `Chrome` in place of `Username`, `CSRFToken` and `IsAdmin`, and gains `OpenRemoveEmail`. `renderAccount` sets `pg.Chrome = webauth.Chrome(r)`. Notice and Error are appended to `Callouts`. |
| login, register, forgot password | No `ui.Callouts` embedding: the template builds the callouts. Login places its own in the `stack` layout block; register and forgot password show theirs in place (see "Holders"). |

### Template migration

**These stay as they are**, in their form, as `.notice error`:

- `login.html`: bad credentials.
- `register.html`: field validation.
- `password_link.html`: password validation.
- `torrents.html`: invalid search input next to the search form. The handler also reported server-side failures
  (stale page link, busy, timeout, storage unavailable) through the same block; those are not form validation and
  became `error` callouts in the stack.

**These migrate:**

| Template | Block → kind, placement |
|---|---|
| account | `?done=` Notice → success, dismissible, stack. Error → error, stack (action feedback; the form's `<details>` is closed on re-render; this is the issue's own example). Recovery-available → success, in place. Recovery-unavailable → warning, in place, keeping the web-v1 §14.9 wording exactly. The two "only time shown" notices → warning, in place. |
| admin_overview, admin_crawlers, admin_crawler, admin_quarantine | Problem, Stale, !StatsAvailable → warning, stack. Multisession → warning, in place. |
| admin_trackers | CheckDisabled and NeverChecked → info, stack. StaleSince → warning, stack. |
| login | Notice → success, stack. Rate-limit refusal → error, stack (not form validation). |
| register | Invalid invitation → error, in place: the message is the card's whole content. |
| password_forgot | Unavailable → info, in place. Sent → success, in place, not dismissible. Both are the card's whole content; above the heading they left an empty card (changed after the visual check). |
| password_link | The consequences list → warning, in place, via `Consequences()`. |

The rule for every block: a validation error for the form it sits in stays. If a block does not fit, it is reported,
not guessed.

## Spec consistency (web-v1)

**No conflict**

- **§14.9 Profile text:** unchanged. "Without SMTP the page never tells the user to verify" still holds, because
  without SMTP there is no warning.
- **§4.2.2 / §4.4:** the warning bit is read in the same session lookup.
- **§6.1.2 (admin GET-only, read-only):** dismissal is client-side only and makes no request.
- **§4.9.8a:** removal still requires the current password; the warning only links to that form.
- **§11.2:** contrast must be measured for `--warning-bg` and the new pairs (see Tests).
- **§12.6 and the no-SMTP forbidden-string tests:** unchanged.

**Amendments, all marked [PROPOSAL, awaiting owner approval]**

| Section | Change |
|---|---|
| §4.9.7 | Verification can also be requested from the warning on any signed-in page (same route), not only from the account page. |
| §6.1 route table and §14.3 | `GET /account?tab=…[&open=remove-email]`. |
| §6.1.2 | The overview shows **administrator diagnostics**: read-only, cheap checks whose findings appear as dismissible callouts. The first check is SMTP not configured. A failing check is skipped and logged, and never breaks the page. |
| §11.1 | Add "dismissing callouts" to the JavaScript enhancements. `localStorage` is already in use (`theme.js`'s `magnetico-theme`, the `groups.js` admin groups), so a remembered dismissal is not a new kind of storage. Keys use a `magnetico-dismiss-` prefix. |
| §11.5 (new) | Callouts: the kinds, formatted text, actions, stacking, in-place use, ARIA, dismissal, never HTML from data, and in-form validation errors staying in their form. |
| §11.6 (new) | The unverified-email warning: the condition (stored, unverified, SMTP configured), no address means no warning (privacy option), the pages it appears on and the exceptions, the wording, the actions. |
| §14.13 | Revision 12 (#99) record. |

**Other docs**

- `docs/operator-statistics.md`: a short "Diagnostics" paragraph on the overview: what it is, the current check, and
  that dismissal is per browser.
- `docs/web-deployment.md`, SMTP section: without SMTP users get no verification prompt and administrators see the
  diagnostic.
- `docs/migration_0.8.0.md`: migrated users see the warning once SMTP is configured.
- No change: `docs/projects_differences.md` (nothing architectural) and OpenAPI (no API change; the admin JSON is
  untouched).

## Issues

Both were created before any code work; the milestone is left to the owner.

- **#100, "Admin diagnostics component"** (`enhancement`): an admin-only diagnostics component as specified in the
  Design section above (the `Finding`/`Check`/`Set` design, display on the overview as dismissible callouts, the
  rules, and the first check, SMTP not configured). It refers to #99. The commit that implements the diagnostics
  component says `Closes #100`, so the issue closes when that commit reaches `master`. That commit is separate from
  the other admin wiring changes, so the reference is precise.
- **#101, follow-up "Admin diagnostics: detect more instance problems"** (`enhancement`; depends on #100).
  Candidate checks: no crawler credentials registered; the statistics/telemetry schema is missing or unavailable; no
  tracker configured; the scheduled tracker check disabled or stale (today a separate notice on the trackers page;
  consider moving it); ingest idle for a long time; unread quarantine entries. Constraints: read-only, cheap, no
  credentials or content (`AGENTS.md` admin rules); one test per check.

## Noted for the report (not changed)

- The error and message pages have no chrome, so no warning.
- `app.js`'s `.file-warning` in the file browser is a widget and is left as is.
- After the warning's resend, the success text says "sent again" even for a first email. An optional
  `email-verify-sent` slug could fix that.

## Steps

Each step leaves a tree that builds and is committed on its own; each brings its own tests.

1. **Component:** `ui/callout.go`, the `ui/ui.go` FuncMap, `layout.html`, the new CSS classes and token (old
   `.notice` rules kept), the `app.js` dismiss handler (`localStorage` when keyed), `ui/callout_test.go`.
2. **Data path** (after 1): `accounts/sessions.go` and its tests, `auth/auth.go`, `auth/guards.go`,
   `auth/chrome.go` and its test. In parallel: this plan, the `docs/wip/README.md` row and the draft web-v1
   amendments.
3. **Pages** (after 2, three independent parts on disjoint files):
   - torrents and apidocs;
   - the admin package and its templates, the new `admin/diagnostics` package with the SMTP check and tests, the
     overview wiring and the set built in `assemble.go`;
   - `ui/account.go`, the account package, and the account, login, register and password templates.
4. **Cleanup** (after 3): remove unused `.notice` variants; add a test that `class="notice` appears only in the
   in-form spots; extend the end-to-end `users_test.go`: with SMTP, a migrated user sees the warning on `/torrents`;
   without SMTP they do not, and an administrator sees the overview notice.
5. **Final:** the contrast test and `docs/wip/99-measurements/contrast.txt`, the report
   `docs/wip/99-unverified-email-warning-report.md`, and the spec and documentation changes listed above.

## Tests

**Updated**

- The `"notice error"` assertions in `account/public_test.go` and `page_test.go`, wherever those blocks migrate.
- The admin `chrome{}` literals.

**New: `ui`**

- Each kind's role, icon and class.
- Escaping of `<script>` and of `javascript:` hrefs.
- `callout()` rejects bad input.
- Each kind's icon exists in the sprite.
- The warning has the resend form and the remove link, and no dismiss button.
- Dismissible callouts render a `hidden` button, with `data-dismiss-key` when keyed.
- `.notice` remains only in the in-form spots.
- A WCAG contrast test: 4.5:1 for text, 3:1 for icons and borders, both themes.

**New: data path**

- `accounts` (PostgreSQL): `EmailUnverified` for each address state: none, unverified, verified, pending-only, and
  unverified+pending.
- `auth`: `Chrome(r)` carries the warning only when the address is unverified **and** SMTP is configured. None without
  SMTP, none with no address.

**New: pages**

- torrents, admin and apidocs: the warning sits right after `<main` for an unverified user when SMTP is configured,
  and is absent otherwise.
- **Admin diagnostics:**
  - `Set.Run` keeps the order of the checks, skips a failing check and logs it, and returns nothing when no check
    reports a problem;
  - the SMTP check reports a finding without SMTP and none with it;
  - the overview renders each finding dismissible with key `diag-<id>`;
  - other admin pages do not show the findings.
- account:
  - extend the `email_ux_test` table with the global warning's presence for each address state, SMTP on and off;
  - `open=remove-email` renders the `<details>` open.

**New: end to end**, as in step 4.

## Verification

```sh
go build ./... && go vet ./... && go vet -tags loadtest,diag ./...
golangci-lint fmt --diff ./... && golangci-lint run ./...        # 0 issues
export MAGNETICO_TEST_POSTGRES_DSN=<disposable trust-auth PG> MAGNETICO_TEST_REQUIRE_POSTGRES=1
go test -count=1 ./internal/web/ui/...
go test -count=1 ./internal/web/accounts/... ./internal/web/auth/...
go test -count=1 ./internal/web/torrents/... ./internal/web/admin/... ./internal/web/apidocs/... ./internal/web/account/...
go test -count=1 ./internal/e2e/...        # targeted users tests first
go test -p 3 ./...                         # full, per docs/testing.md
```

**Manual check** on a local development server with a disposable database:

- Create a user with `web user add --email …` (stored unverified).
- **Without SMTP:** the user sees no warning, and an administrator sees the dismissible overview notice. The
  dismissal survives a reload.
- **With an SMTP sink:** the warning shows on `/`, `/torrents`, a torrent page, every `/account` tab, `/admin/*` and
  `/api`.
- Check both themes, 360 px and desktop widths, and with JavaScript off.
- Remove the address and confirm the warning disappears.
- Mouse or keyboard browser automation needs the owner's permission first.
