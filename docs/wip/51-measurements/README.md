# #51 browser-level accessibility run

Results and driver of the run described in [`../51-accessibility-audit.md`](../51-accessibility-audit.md).

| File | What it is |
|---|---|
| `a11y-browser.js` | the driver: headless Chrome over the DevTools protocol, Node 22, no packages; axe-core is read from a file |
| `a11y.jsonl` | the run **after** the fixes: 4 theme variants for axe, 21 keyboard pages, 5 widget checks, 88 reflow rows (291 records) |
| `a11y-before-fixes.jsonl` | the first run, before the fixes: 2 theme variants (203 records). Its keyboard records contain the two measurement artifacts described in the audit (§2.2) |

One JSON object per line; `kind` is `viewport-meta`, `page`, `axe`, `keyboard`, `widget` or `reflow`.

Environment: Chrome 159.0.8154.34 (`chromedp/headless-shell@sha256:5bb2432d550896f4cb4266c367c48d82e6e2ed61f71ced68687bb175d62ce312`),
Node 22 (`node:22-alpine@sha256:1314fb30ec37592d5845e5a160d522c0e680972aa534549940b8d73bde88481a`), axe-core 4.14.1 (npm tarball,
`sha512-FHfa+lmNjQZfJz1q8wKqIDwC6DExcHt/pkjNQb09a3NPjCKg2rhu5qb2S4r76ASyFNNtuFooJpZe37OgudVGtQ==`, not committed), PostgreSQL 17,
the real `magnetico` binary of the branch, synthetic data only, loopback only. Run it with `TestA11yBrowserHandoff`
(`go test -tags loadtest`, see the commands in the audit §1). axe-core is MPL-2.0; fetch it yourself:
`curl -O https://registry.npmjs.org/axe-core/-/axe-core-4.14.1.tgz`, check the integrity above, extract `package/axe.min.js` and `package/package.json` into one directory (the driver reads the axe version from the `package.json` next to `axe.min.js`).
