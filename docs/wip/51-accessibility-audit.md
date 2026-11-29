# #51: accessibility of the page templates, static audit

**Scope:** the HTML templates in `internal/web/ui/templates` and the stylesheets and scripts they load, against WCAG 2.1 AA.
**Method:** source review of the templates, CSS and scripts, plus the existing contrast measurements
([`07F-w5-measurements/contrast.txt`](07F-w5-measurements/contrast.txt)). A regression test pins the structural rules
(`internal/web/ui/accessibility_test.go`).

**What this is not.** No page was rendered in a browser, no screen reader or keyboard run was made, and no automated
checker (axe, Lighthouse) was run: there is no Chromium on the development VM, and the headless host that is available
refuses loopback addresses (the same limitation as the 07F report). Keyboard order, focus visibility on the rendered
page, 200 % zoom, reflow at 320 px and real screen-reader announcements remain **owner items**.

## Already in place (found, not changed)

| Area | Evidence |
|---|---|
| Page language | `<html lang="en">` in the layout and in the standalone documentation page |
| Bypass blocks (2.4.1) | skip link to `<main id="main" tabindex="-1">` |
| Landmarks and names (1.3.1, 2.4.6) | `header`, `main`, `footer`; every `nav` has an `aria-label` (main, administration, account sections, breadcrumbs, API) |
| Current location | `aria-current` on the active tab, breadcrumb and API version link |
| Form labels (3.3.2, 4.1.2) | every control is wrapped in a `<label>` or has an `aria-label`; the search box has a `for`/`id` pair; `autocomplete` tokens on every credential field |
| Errors (3.3.1) | page-level errors are `role="alert"` notices with an icon **and** text; statuses are `role="status"` |
| Buttons (4.1.2) | all typed; the icon-only sign-out button has `aria-label`; copy buttons carry text; copy results go to a polite live region |
| Non-text content (1.1.1) | every inline SVG icon is `aria-hidden`; no `<img>` |
| Colour (1.4.1) | status badges (`.status`) always carry their state as text |
| Sorting | sortable search headers use `scope="col"` and `aria-sort` |
| Contrast (1.4.3, 1.4.11) | measured in 07F for both themes after the colour corrections |
| Focus (2.4.7) | `:focus-visible` outline on links, buttons, inputs, selects and `summary` |
| Motion (2.3.3) | `prefers-reduced-motion` in `app.css` and `admin.css` (charts included) |
| Content security | no inline script or style (a test), so nothing depends on inline handlers |

## Found and fixed in this change

| # | Finding | WCAG | Fix |
|---|---|---|---|
| 1 | Seven data tables (five administration lists and the first overview table) had no caption | 1.3.1 | visually hidden `<caption class="sr-only">` on each; the two overview tables that already had a visible caption keep it |
| 2 | 64 header cells had no `scope` | 1.3.1 | `scope="col"` on every column header |
| 3 | The API documentation page (a standalone page, not the layout) had no `<h1>` and no `<main>` landmark | 1.3.1, 2.4.1, 2.4.6 | `<main id="main">` around the documentation and a visually hidden `<h1>`; `.sr-only` added to `docs.css` (the page does not load `app.css`) |
| 4 | The charts' plot blocks were unnamed `div`s: a screen reader met a title and a canvas with no relation | 1.3.1, 4.1.2 | each plot is a `role="group"` named by its own title (`admin.js`); the legend, which is DOM text with the values, belongs to that group |
| 5 | The two footer links open a new tab without saying so | 3.2.5 advisory (G201) | visually hidden "(opens in a new tab)" |

## Looked at and left alone

- **Field-level error association.** Every error today is a page-level alert above the form, not a message about one field,
  so there is nothing to tie to `aria-describedby`. A future field-level error must do that.
- **`.field-hint` inside the `<label>`.** The hint ("At least 8 characters.") becomes part of the control's accessible name.
  It is announced, and it is not wrong; a separate `aria-describedby` would be tidier but changes every form for no
  measured gain.
- **The chart canvas itself** is not readable by a screen reader (uPlot draws to a canvas). The values are in the legend
  and the current state is in the table-like blocks above the charts; a data table alternative is a feature, not a fix.
- **The file browser** is not an ARIA `tree` and has no arrow-key navigation (known limits of 07F §5, unchanged).
- **Touch target size (2.5.5)** is AAA, not AA; not audited.

## Pinned by tests

`internal/web/ui/accessibility_test.go`, over every embedded template:

- every `<table>` has a `<caption>`; every `<th>` has a `scope`;
- every input, select and textarea (except hidden and button types) has a wrapping label, a `for`/`id` pair or an `aria-label`;
- every `<svg>` is `aria-hidden` or a labelled image; every `<img>` has `alt`;
- every page template has an `<h1>`;
- the documentation page has its `<main>` landmark, `lang`, heading and `.sr-only` style.

## For the owner

1. Walk the pages with the keyboard only (tab order, visible focus, the skip link, the copy buttons, the chart range buttons).
2. Run one screen reader over the sign-in, search, details, account and one administration page.
3. Zoom to 200 % and to a 320 px viewport.
4. Optionally run axe or Lighthouse against a demo server (`TestWebDemoServer`, `docs/development.md`).
