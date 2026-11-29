# #51: accessibility of the page templates

**Scope:** the HTML templates in `internal/web/ui/templates` and the stylesheets and scripts they load.
**Reference:** WCAG 2.1 AA, as a checklist of what was looked at. **This document does not claim conformance.** Automated
tools find only part of the problems, the browser run below covers one browser and a fixed set of pages and states, and
the screen-reader checks were not done (see "Not covered").

Two stages: a static review of the sources (first pass), and a browser-level run in headless Chrome with axe-core, keyboard
navigation, focus visibility, zoom and reflow (owner's review of the first pass). The second stage found real defects the
first could not, and showed that one first-pass finding was wrong (§3).

## 1. How the browser run was done

| Item | Value |
|---|---|
| Method | the Task 09B / Task 11 C8 method: headless Chrome over the DevTools protocol, driven by a Node script without packages |
| Browser | Chrome 159.0.8154.34, image `chromedp/headless-shell@sha256:5bb2432d…62ce312`, debugging port on loopback only, removed afterwards |
| Driver | [`51-measurements/a11y-browser.js`](51-measurements/a11y-browser.js), run in `node:22-alpine@sha256:1314fb30…88481a` |
| axe-core | 4.14.1 (MPL-2.0), the npm tarball, sha512 integrity checked against the registry (`sha512-FHfa+lmN…VGtQ==`); read from a file, not vendored in the repository |
| Application | the real `magnetico` binary of this branch, a disposable PostgreSQL 17, the 101-torrent development fixtures (`dev seed-torrents`), an administrator and a regular user signed in, an open invitation, a revoked one, three quarantined records, five crawlers with the C8 telemetry fixture (charts with gaps, notes, every freshness state) |
| Harness | `TestA11yBrowserHandoff` (`internal/e2e/cli/a11y_browser_test.go`, build tag `loadtest`, explicit: it skips without `MAGNETICO_A11Y_HANDOFF`) |
| Pages | 22: sign-in, registration (valid and invalid code), password recovery, search (empty and with results), details with a file list and a single file, the not-found page, the four account tabs, the API index, the v2 API documentation, and seven administration pages |
| Theme variants (axe) | system dark, system light (no stored choice), and the explicit `data-theme` dark and light that the toggle sets, each under the opposite system preference |
| Raw results | [`51-measurements/a11y.jsonl`](51-measurements/a11y.jsonl) (after the fixes, 291 records), [`a11y-before-fixes.jsonl`](51-measurements/a11y-before-fixes.jsonl) (first run, 203 records, two theme variants) |

Keyboard events go to the headless browser through the protocol; nothing was injected into the desktop.

Commands (also in the driver's header):

```sh
docker run -d --rm --name a11y-chrome --network host --entrypoint /headless-shell/headless-shell \
  chromedp/headless-shell --remote-debugging-address=127.0.0.1 --remote-debugging-port=9222 --no-sandbox
MAGNETICO_A11Y_HANDOFF=$DIR/handoff.json go test -tags loadtest -timeout 30m -count=1 -run TestA11yBrowserHandoff ./internal/e2e/cli/ &
# the test writes handoff.json after the build, the database setup, the seeding and an 11 s wait: start the driver once it exists
docker run --rm --network host -v "$DIR":/w -v "$AXE":/axe:ro node:22-alpine \
  node /w/a11y-browser.js /w/handoff.json /axe/axe.min.js /w/a11y.jsonl
docker stop a11y-chrome   # --rm removes it
```

The test waits up to 20 minutes for the driver, so `go test` needs a `-timeout` above its default of 10 minutes.

## 2. Results

### 2.1 axe-core (rule sets wcag2a, wcag2aa, wcag21a, wcag21aa; best-practice counted separately)

| | First run (2 theme variants) | After the fixes (4 theme variants) |
|---|---|---|
| Violations, first-party pages | **11 nodes `color-contrast`** on 9 pages (light theme only), **4 nodes `link-in-text-block`** (2 pages, both themes) | **0** in every variant |
| Needs review | 2 (the sort arrow on the two search pages) | 2 (the same) |
| Best-practice findings, first-party | 0 | 0 |

What the first run found, and what was done:

- **Primary buttons in the light theme (`color-contrast`, 3.2:1 against 4.5:1).** The light override
  (`:root[data-theme="light"] .btn.primary { color:#fff }`) only matched an *explicit* light theme. A visitor whose system
  prefers light and who never touched the toggle (the default) got dark text on the green. The skip link had the same fixed
  colour. Fixed with a theme token `--on-accent` (dark `#072219`, light `#fff`, white on `#087b60` is 5.2:1) defined in all
  three token blocks; `TestAccentTextColourComesFromTheTokenInEveryTheme` pins it.
- **Links inside text distinguished only by colour (`link-in-text-block`, 1.65:1 and 1.03:1 against the text).** Links in
  paragraphs, `.subtext`, `.help-text`, notices and field hints are now underlined (buttons excepted).
- **Needs review, the sort arrow.** axe cannot evaluate a glyph with no text. The arrow is `aria-hidden` and decorative
  (`aria-sort` carries the state); judged not a problem, not verified by a tool.

**Not first-party, not changed: the v2 API documentation page** (the vendored Swagger UI 5.34.1). axe reports 26 nodes of
`color-contrast`, one `select-name` (critical) and, as needs-review, five `aria-prohibited-attr` and one more contrast node;
best-practice: `heading-order`, `region`. They come from the vendored bundle, which the repository keeps unmodified
(`third_party/swagger-ui-dist-5.34.1/VENDOR.md`); this is a known limitation of the documentation page, behind a session.

### 2.2 Keyboard, focus and widgets (21 first-party pages, 584 tab stops, dark theme)

| Check | Result |
|---|---|
| Every visible interactive element is reachable with Tab | yes on every page (elements inside a closed `<details>` are not counted until it is opened) |
| Tab order against DOM order | 0 inversions; no element with a positive `tabindex` |
| Keyboard trap | none: after the last stop, Tab leaves the page |
| First stop | the skip link on every page, visible when focused |
| Skip link | focused, visible (top 8 px), Enter moves focus to `<main id="main">` and sets `#main` |
| Visible focus indicator | every stop has one: an outline, and for the search field a changed border on its wrapper (the input's own outline is removed on purpose) |
| Outline contrast | at least 3:1 against the surrounding background on every stop that uses an outline; the border-colour change on the search field wrapper was not measured |
| Theme toggle with Enter | cycles the theme and updates its accessible name |
| Search-rules disclosure with Enter | opens |
| Search field with Enter | submits |
| Chart range button with Space | `aria-pressed` follows |

The first run flagged all 21 pages. These were **errors of the measurement, not of the pages**: the outline contrast was
measured against the element's own background (a ring drawn 3 px outside a button sits on the page background) and
controls inside closed disclosures were counted as unreachable. The driver was corrected (surrounding background for an
offset ring, closed `<details>` excluded) and the second run is the record.

### 2.3 Zoom and reflow (22 pages × 4 viewports)

Viewports: 1280 px (100 %), 640 px (200 % zoom), 320 px (400 % zoom, the WCAG 1.4.10 reference) and a 360 px mobile
emulation. The viewport meta (`width=device-width, initial-scale=1`) does not block zooming. Zoom is emulated through the
viewport width and device scale factor, not through the browser's own zoom control.

| | First run | After the fixes |
|---|---|---|
| Page-level horizontal scroll | **1**: Users at 320 px, 28 px of overflow (the search form: label, field, button and "Clear" in one row) | **none** on any page or viewport |
| Elements outside the viewport and outside a scroller | the same one | none |

Fix: `.searchbox` wraps and its search field takes the remaining width.

Content that still scrolls *inside* its container, listed so it is not mistaken for none:

| Container | Where | Note |
|---|---|---|
| `div.table-wrap` (data tables) | 200 %, 360 px, 320 px on the administration lists | data tables are an exception of 1.4.10 |
| `pre.chart-text` (the text alternative of a chart) | every width | preformatted tabular text; sits in a collapsed disclosure |
| `nav.main-nav`, `nav.tabs` (navigation rows) | 360 px and 320 px | the row scrolls sideways inside itself; **not clearly an exception** of 1.4.10, left as it is, an owner decision |

### 2.4 Other checks of the run

- Every page has a title, exactly one `<h1>`, one `<main>`, `lang="en"` and no skipped heading level (the Swagger page
  excepted).
- No console error, exception or CSP violation on any page, except the browser's own log line for the HTTP 404 of the two
  deliberate not-found pages.

## 3. First-pass findings, as they stand now

| # | Finding | Status |
|---|---|---|
| 1 | six tables without a caption (of nine; the search results and two administration overview tables had one) | fixed (hidden `<caption>`), pinned by a test; axe reports no table-related violation (it has no caption rule of its own) |
| 2 | 64 header cells without `scope` | fixed (`scope="col"`) |
| 3 | "the API documentation page has no `<h1>` and no `<main>`" | **wrong, retracted.** It came from reading the template. Swagger UI renders its own heading and `<main>`, and adding mine produced two of each (axe best-practice: `landmark-no-duplicate-main`, `landmark-unique`). The addition and the `.sr-only` rule in `docs.css` were removed; a test now pins that the template adds neither. |
| 4 | chart plot blocks unnamed | fixed: `role="group"` named by the plot's title; the legend, which is DOM text with the values, belongs to it |
| 5 | footer links open a new tab silently | fixed (hidden "(opens in a new tab)") |

## 4. Already in place (found, not changed)

Page language; a skip link to `<main id="main" tabindex="-1">`; labelled `nav` landmarks; `aria-current`; labels wrapped
around every form control; `autocomplete` tokens; page-level errors as `role="alert"` notices with an icon and text;
`aria-hidden` icons; typed buttons; `aria-sort` on sortable headers; `:focus-visible`; `prefers-reduced-motion`; no inline
script or style. Contrast ratios of both themes: [`07F-w5-measurements/contrast.txt`](07F-w5-measurements/contrast.txt).

## 5. Not covered

These were **not** checked, and nothing here says they are fine:

- **Screen readers.** No screen reader was used, in any browser. Announcements, reading order as spoken, the chart groups
  and legends, live regions (copy confirmations, chart status) and form error announcements remain **manual**.
- **Other browsers and devices.** Chrome 159 only, headless; no Firefox, Safari, mobile browser or touch device; zoom
  and the 360 px view are emulated.
- **Text spacing (1.4.12), content on hover or focus (1.4.13), target size (2.5.8 of WCAG 2.2, 2.5.5 AAA), orientation,
  forced colours or high-contrast mode**, and whether `prefers-reduced-motion` behaves as the CSS says.
- **States that need input or a server reaction:** form error pages after a failed submit (login, registration, password
  change), the not-yet-created token and invitation flows, the copy buttons (clipboard not exercised), the file browser's
  directory mode and its keyboard use (it is not an ARIA `tree` and has no arrow-key navigation, known since 07F), the
  Swagger UI's own controls.
- **The charts themselves.** A chart is a canvas; its values are in the legend and in the text alternative, which is reachable
  only after opening a disclosure. A data-table view would be a feature.
- **Field-level error association.** Every error today is a page-level alert; a future field-level error must use
  `aria-describedby`.

## 6. Pinned by tests

`internal/web/ui/accessibility_test.go`, over every embedded template: every `<table>` has a `<caption>` and every `<th>` a
`scope`; every input, select and textarea has a label; every `<svg>` is hidden or a labelled image and every `<img>` has
`alt`; every page has an `<h1>` (the Swagger page excepted); the documentation page adds no `<main>` or `<h1>`; the accent text
colour comes from `--on-accent` in all three theme blocks. The browser run itself is explicit and not part of the suites.

## 7. For the owner

1. A screen-reader pass (one reader, the sign-in, search, details, account and one administration page) and a keyboard walk
   on a real browser.
2. Decide whether the horizontally scrolling navigation rows at 320 px are acceptable or should wrap.
3. Decide whether the v2 documentation page needs anything beyond the vendored Swagger UI (its own contrast and `select-name`
   findings are not ours to patch).
4. Optionally repeat the run in Firefox with the same driver (the protocol part differs).
