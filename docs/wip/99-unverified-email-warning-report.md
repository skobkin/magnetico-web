# Task 99 — universal callouts and the unverified-email warning: report

Plan: [`99-unverified-email-warning-plan.md`](99-unverified-email-warning-plan.md). Issue #99; diagnostics component
#100, follow-up #101. The owner approved the web-v1 amendments (§4.9.7, §6.1, §6.1.2, §11.1, §11.5, §11.6,
§14.3, §14.13) on 2026-12-02. No schema, grant or API change.

## What was built

- **Callouts** (`internal/web/ui/callout.go`, `layout.html`): four kinds, structured formatted text (no HTML from data),
  link and form actions, a stack at the top of `<main>`, in-place use, optional dismissal remembered per browser.
- **Unverified-email warning:** the existing session lookup reports a stored, unverified address (no extra query);
  `auth.Chrome` adds the warning only when SMTP is configured. Search, account, administrator and `/api` pages use it.
- **Administrator diagnostics** (`internal/web/admin/diagnostics`): shown on `/admin` only; first check
  `smtp-unconfigured`.
- **Migration of notices:** only four form-validation blocks keep the `.notice error` markup, held by
  `TestNoticeMarkupIsOnlyUsedForFormValidation`.

## Differences from the plan

- `torrents.html`: the one error block also carried server-side failures (stale page link, busy, timeout, storage).
  Those are not form validation and became `error` callouts; invalid search input stays. A failed search still shows no
  "No torrents found" state: the new `listPage.Failed` flag covers the failures that no longer set `.Error`.
- The sign-in rate-limit refusal is an `error` callout in the stack for the same reason; bad credentials stay in the
  form.
- Forgot-password and invalid-invitation messages stand **in place** inside their card, not in the stack: they are the
  card's whole content, and above the heading they left an empty card. The "sent" message there is not dismissible.
- Of the sign-in, registration and recovery pages, only sign-in has page-level callouts: its template places them in
  the layout block `stack`. The others show their callouts in place (the set/reset-password one is built in Go,
  `PasswordLinkPage.Consequences()`). None of them embeds a holder in its page struct.
- A secondary button in a `success` callout has an accent border: `--border-strong` on `--accent-bg` is only 2.87:1 in
  the dark theme. The [measurements](99-measurements/contrast.txt) list the pair in use instead, `--accent` on
  `--accent-bg` (6.82:1).
- Stacked callouts above a sign-in column keep to its width (CSS `:has()`).
- `TestAdministratorHasNoExtraWebCapability` no longer counts a diagnostic's dismiss button among the page's controls:
  the button is outside any form and makes no request.

## Visible changes beyond the new warning

- The account page's "Password recovery is unavailable" block is amber (`warning`), no longer red; its text is unchanged.
- Informational and warning callouts have no ARIA role; the administrator notices lost `role="status"`.

## Known limitations

- Error and message pages, the Swagger pages and the page that shows a newly created token show no warning.
- With a replacement address pending, the warning's resend button sends to the pending address (as the account page
  does).
- A dismissed diagnostic stays dismissed in that browser even if the problem returns after being fixed.
- The file browser's own `.file-warning` panel is unchanged.

## Review follow-up

- The removal link targets the form inside the disclosure panel. Headless Chromium with JavaScript disabled reopened
  the panel after it was collapsed, without making another HTML request.
- The verification action acknowledges the request and points the user to their inbox. The real-binary account test
  submits the global warning's form, confirms the message from a separate browser, then checks that the original
  session shows no warning on the next search and account page requests.
- The CI front-end step exercises temporary and persistent dismissal, blocked local storage, and non-dismissible callouts.
- The full Go suite ran against disposable PostgreSQL 17 with `sh ci/go-test.sh test -p 3 -count=1 -timeout 20m ./...`.
  The skip census counted 4,199 passes and 27 allow-listed skips. All four dismissal tests and the chart tests in
  all three CI time zones passed in Node 22.

## Verification

Original local run on 2026-12-02, disposable PostgreSQL 17:

- `go build ./...`, `go vet ./...` and `go vet -tags loadtest,diag ./...`: clean.
- `golangci-lint fmt --diff ./...` and `golangci-lint run ./...`: 0 issues.
- `sh ci/go-test.sh test -p 3 -count=1 -timeout 20m ./...`: 97 packages, none failed. `ci/skipcensus`: 4197 passed,
  0 failed, 28 skipped, all allow-listed.
- **Visual check:** pages saved from a real web binary and rendered in headless Chrome 159 at 1100 and 360 px, light
  and dark; no horizontal page overflow. Screenshots only, not a screen-reader or keyboard check.
- **Browser self-test** (`TestFrontendSelfTestsInBrowser`, driven over DevTools by a temporary wrapper): 57 passed,
  1 failed, `tree: full-tree-unavailable switches to directory mode`. The same result with `app.js` of `origin/master`,
  so this branch does not cause it. Whether the wrapper or the test is at fault was not investigated.
- Not run: the race detector, CI itself, and the `axe` accessibility run of `docs/wip/51-measurements`.
- These results predate the review fixes. After them and the owner's decisions only build, vet, lint and the changed
  packages' tests were rerun locally, plus the browser self-test: 59 passed (two new checks included), the same 1 failed.
