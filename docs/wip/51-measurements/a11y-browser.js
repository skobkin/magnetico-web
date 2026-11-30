// Issue #51 (review): browser-level accessibility checks of the real web binary in headless Chrome,
// over the DevTools protocol (the Task 09B / Task 11 C8 method). Node 22, no packages; axe-core is read
// from a file. It reads the handoff written by TestA11yBrowserHandoff
// (internal/e2e/cli/a11y_browser_test.go) and writes one JSON line per check to <out> and a summary to
// <handoff>.result. Nothing is injected into the desktop: the keyboard events go to the headless browser.
//
//   docker run -d --rm --name a11y-chrome --network host --entrypoint /headless-shell/headless-shell \
//     chromedp/headless-shell --remote-debugging-address=127.0.0.1 --remote-debugging-port=9222 --no-sandbox
//   MAGNETICO_A11Y_HANDOFF=$DIR/handoff.json go test -tags loadtest -timeout 30m -count=1 -run TestA11yBrowserHandoff ./internal/e2e/cli/ &
//   docker run --rm --network host -v "$DIR":/w -v "$AXE":/axe:ro node:22-alpine \
//     node /w/a11y-browser.js /w/handoff.json /axe/axe.min.js /w/a11y.jsonl
//   docker stop a11y-chrome
//
// $AXE holds axe.min.js and, next to it, the package.json of the axe-core package (the summary line reads the
// version from it). The test is behind the build tag loadtest, and it writes the handoff only after the build, the
// database setup, the seeding and an 11 s wait: start the driver once $DIR/handoff.json exists. The test waits up
// to 20 minutes for the driver, so go test needs a -timeout above the default 10 minutes (a timeout panic skips
// the test's cleanup and leaves the handoff file, which holds session cookies, behind).
//
// What it checks, per page (anonymous, regular user and administrator pages), and how:
//   axe       axe-core, rule sets wcag2a, wcag2aa, wcag21a, wcag21aa (violations and "needs review"), and the
//             best-practice set (counted), in four theme variants: the system dark and light preference
//             (no stored choice) and the explicit data-theme dark and light the toggle sets
//   keyboard  Tab through the whole page: every visible interactive element is reachable, the order follows the
//             DOM (no positive tabindex), focus never leaves for good (no trap), every stop shows a focus
//             indicator (outline, shadow or a changed border/background on the element or a close ancestor) with
//             its contrast against the background, the skip link is visible on focus and works
//   widgets   Enter/Space on the theme toggle, the search-rules disclosure, the chart range buttons
//   reflow    100 %, 200 % and 400 % zoom (a viewport of 1280, 640 and 320 CSS px), 360 px and the viewport
//             meta: no horizontal page scroll; contained scrollers (tables) are listed
// A screen reader is NOT part of this; that stays manual.
"use strict";
const fs = require("fs");

const [handoffPath, axePath, outPath] = process.argv.slice(2);
let nextId = 1;
const pending = new Map();
let problems = [];
let ws;

function send(method, params = {}, sessionId) {
  if (!ws || ws.readyState !== 1) return Promise.reject(new Error(method + ": the DevTools socket is not open"));
  const id = nextId++;
  ws.send(JSON.stringify({ id, method, params, sessionId }));
  return new Promise((resolve, reject) => pending.set(id, { resolve, reject, method }));
}

async function connect() {
  const v = await (await fetch("http://127.0.0.1:9222/json/version")).json();
  ws = new WebSocket(v.webSocketDebuggerUrl);
  await new Promise((r, j) => { ws.onopen = r; ws.onerror = j; });
  ws.onmessage = (ev) => {
    const m = JSON.parse(ev.data);
    if (m.id && pending.has(m.id)) {
      const p = pending.get(m.id);
      pending.delete(m.id);
      if (m.error) p.reject(new Error(p.method + ": " + m.error.message)); else p.resolve(m.result);
      return;
    }
    if (m.method === "Runtime.exceptionThrown") problems.push("exception: " + JSON.stringify(m.params.exceptionDetails.text));
    if (m.method === "Runtime.consoleAPICalled" && m.params.type === "error")
      problems.push("console error: " + m.params.args.map((a) => a.value || a.description).join(" "));
    if (m.method === "Log.entryAdded" && m.params.entry.level === "error") problems.push("log error: " + m.params.entry.text + " " + (m.params.entry.url || ""));
  };
  // A closed socket settles nothing by itself: without this, the awaited send() never returns and node exits
  // silently (status 0, no result file) when Chrome goes away in the middle of the run.
  ws.onclose = () => {
    for (const p of pending.values()) p.reject(new Error(p.method + ": the DevTools socket closed"));
    pending.clear();
  };
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const out = (rec) => fs.appendFileSync(outPath, JSON.stringify(rec) + "\n");

async function evaluate(s, expr) {
  const r = await send("Runtime.evaluate", { expression: expr, returnByValue: true, awaitPromise: true }, s);
  if (r.exceptionDetails) throw new Error("evaluate: " + (r.exceptionDetails.exception ? r.exceptionDetails.exception.description : r.exceptionDetails.text));
  return r.result.value;
}

async function open(s, url) {
  // a navigation that failed (the application is down) loads Chrome's own error page, which would be measured
  // as if it were the page; an HTTP error status is not a failed navigation (the 404 pages are examined on purpose)
  const nav = await send("Page.navigate", { url }, s);
  if (nav && nav.errorText) throw new Error("navigate " + url + ": " + nav.errorText);
  for (let i = 0; i < 100; i++) {
    await sleep(100);
    if ((await evaluate(s, "document.readyState")) === "complete") break;
  }
  // charts and the file browser load asynchronously
  for (let i = 0; i < 100; i++) {
    const busy = await evaluate(s, `[...document.querySelectorAll(".chart-status")].filter(e => !e.hidden && e.textContent.includes("Loading")).length
      + document.querySelectorAll("[aria-busy=true]").length`);
    if (!busy) break;
    await sleep(100);
  }
  await sleep(500);
}

async function setSession(s, h, role) {
  await send("Network.clearBrowserCookies", {}, s);
  if (role === "anon") return;
  for (const c of h[role]) await send("Network.setCookie", { name: c.name, value: c.value, url: h.base }, s);
}

const viewport = (s, width, height, dpr = 1, mobile = false) =>
  send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: dpr, mobile }, s);
const scheme = (s, value) => send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value }] }, s);

async function key(s, k, code, vk, text) {
  const base = { key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk };
  await send("Input.dispatchKeyEvent", { type: text ? "keyDown" : "rawKeyDown", ...base, text }, s);
  await send("Input.dispatchKeyEvent", { type: "keyUp", ...base }, s);
}
const tab = (s, shift = false) => send("Input.dispatchKeyEvent", { type: "rawKeyDown", key: "Tab", code: "Tab", windowsVirtualKeyCode: 9, nativeVirtualKeyCode: 9, modifiers: shift ? 8 : 0 }, s)
  .then(() => send("Input.dispatchKeyEvent", { type: "keyUp", key: "Tab", code: "Tab", windowsVirtualKeyCode: 9, nativeVirtualKeyCode: 9, modifiers: shift ? 8 : 0 }, s));

// ---- axe ----------------------------------------------------------------------------------------
async function axeRun(s, page, theme, axeSource, third) {
  await evaluate(s, axeSource);
  const compact = (v) => ({
    id: v.id, impact: v.impact, help: v.help, nodes: v.nodes.length,
    targets: v.nodes.slice(0, 4).map((n) => n.target.join(" ")),
    summary: v.nodes[0] ? v.nodes[0].failureSummary.replace(/\s+/g, " ").slice(0, 260) : "",
  });
  const wcag = await evaluate(s, `axe.run(document, { runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"] }, resultTypes: ["violations", "incomplete"] })
    .then(r => JSON.stringify({ violations: r.violations, incomplete: r.incomplete, passes: r.passes.length, inapplicable: r.inapplicable.length, url: r.url }))`);
  const r = JSON.parse(wcag);
  const best = JSON.parse(await evaluate(s, `axe.run(document, { runOnly: { type: "tag", values: ["best-practice"] }, resultTypes: ["violations"] })
    .then(r => JSON.stringify(r.violations))`));
  out({ kind: "axe", page: page.id, role: page.role, theme, thirdParty: !!third, passes: r.passes,
    violations: r.violations.map(compact), needsReview: r.incomplete.map(compact), bestPractice: best.map(compact) });
}

// ---- keyboard -----------------------------------------------------------------------------------
const FOCUSABLE = `a[href], button:not([disabled]), input:not([type=hidden]):not([disabled]), select:not([disabled]), textarea:not([disabled]), summary, [tabindex]:not([tabindex="-1"])`;

const PREP = `(() => {
  const closed = (e) => { for (let d = e.parentElement && e.parentElement.closest("details"); d; d = d.parentElement && d.parentElement.closest("details")) { const sum = d.querySelector(":scope > summary"); if (!d.open && !(sum && sum.contains(e))) return true; } return false; };
  const vis = (e) => { const r = e.getClientRects(); const cs = getComputedStyle(e); return r.length > 0 && cs.visibility !== "hidden" && !e.closest("[hidden], [inert]") && !closed(e); };
  const sig = (e) => { const c = getComputedStyle(e); return [c.outlineStyle, c.outlineWidth, c.outlineColor, c.boxShadow, c.borderTopColor, c.backgroundColor, c.textDecorationLine].join("|"); };
  const chain = (e) => { const a = []; for (let n = e, i = 0; n && i < 4; n = n.parentElement, i++) a.push(n); return a; };
  const els = [...document.querySelectorAll(${JSON.stringify(FOCUSABLE)})].filter(vis);
  window.__k = new Map(); window.__base = new Map(); window.__sig = sig; window.__chain = chain;
  els.forEach((e, i) => { window.__k.set(e, i); window.__base.set(e, chain(e).map(sig)); });
  return els.map((e, i) => ({ i, tag: e.tagName.toLowerCase(), name: (e.getAttribute("aria-label") || e.textContent || e.getAttribute("name") || e.getAttribute("href") || "").trim().replace(/\\s+/g, " ").slice(0, 50),
    tabindex: e.getAttribute("tabindex") }));
})()`;

const ACTIVE = `(() => {
  const e = document.activeElement;
  if (!e || e === document.body || e === document.documentElement) return { body: true };
  const k = window.__k.has(e) ? window.__k.get(e) : -1;
  const base = window.__base.get(e);
  const now = window.__chain(e).map(window.__sig);
  let indicator = "none";
  const cs = getComputedStyle(e);
  const outline = cs.outlineStyle !== "none" && parseFloat(cs.outlineWidth) > 0 && !/rgba\\(\\d+, \\d+, \\d+, 0\\)/.test(cs.outlineColor);
  if (outline) indicator = "outline";
  else if (base) for (let i = 0; i < now.length; i++) if (now[i] !== base[i]) { indicator = i === 0 ? "self" : "ancestor" + i; break; }
  // contrast of the outline colour against the first opaque background above the element
  const rgb = (c) => { const m = c.match(/rgba?\\(([^)]+)\\)/); if (!m) return null; const p = m[1].split(",").map(Number); return { r: p[0], g: p[1], b: p[2], a: p.length > 3 ? p[3] : 1 }; };
  const lum = (c) => { const f = (v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); }; return 0.2126 * f(c.r) + 0.7152 * f(c.g) + 0.0722 * f(c.b); };
  const off = parseFloat(cs.outlineOffset) || 0;
  let bg = null; for (let n = off >= 1 ? e.parentElement : e; n && !bg; n = n.parentElement) { const c = rgb(getComputedStyle(n).backgroundColor); if (c && c.a === 1) bg = c; }
  if (!bg) bg = rgb(getComputedStyle(document.body).backgroundColor) || { r: 255, g: 255, b: 255, a: 1 };
  let ratio = null;
  if (outline) { const oc = rgb(cs.outlineColor); if (oc) { const l1 = lum(oc), l2 = lum(bg); ratio = Math.round(((Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05)) * 100) / 100; } }
  const r = e.getBoundingClientRect();
  return { k, outlineOffset: off, tag: e.tagName.toLowerCase(), name: (e.getAttribute("aria-label") || e.textContent || e.getAttribute("name") || e.getAttribute("href") || "").trim().replace(/\\s+/g, " ").slice(0, 50),
    indicator, outlineContrast: ratio, focusVisible: e.matches(":focus-visible"), inView: r.bottom > 0 && r.right > 0 && r.top < innerHeight && r.left < innerWidth, w: Math.round(r.width), h: Math.round(r.height) };
})()`;

async function keyboardCheck(s, h, page) {
  await open(s, h.base + page.path);
  const expected = await evaluate(s, PREP);
  const stops = [];
  const limit = Math.min(expected.length + 6, 500);
  for (let i = 0; i < limit; i++) {
    await tab(s);
    const a = await evaluate(s, ACTIVE);
    if (a.body) { stops.push({ body: true }); break; }
    if (stops.length && stops[0].k === a.k && a.k !== -1 && stops.length > 1) { stops.push({ wrapped: true }); break; }
    stops.push(a);
  }
  const real = stops.filter((x) => x.tag);
  const reached = new Set(real.map((x) => x.k));
  const missed = expected.filter((e) => !reached.has(e.i)).map((e) => e.tag + ":" + e.name);
  const noIndicator = real.filter((x) => x.indicator === "none").map((x) => x.tag + ":" + x.name);
  const lowContrast = real.filter((x) => x.indicator === "outline" && x.outlineContrast !== null && x.outlineContrast < 3).map((x) => x.tag + ":" + x.name + " " + x.outlineContrast);
  let inversions = 0;
  for (let i = 1; i < real.length; i++) if (real[i].k !== -1 && real[i - 1].k !== -1 && real[i].k < real[i - 1].k) inversions++;
  const trap = !stops.some((x) => x.body || x.wrapped) && real.length >= limit - 1;
  const first = real[0] || {};
  out({ kind: "keyboard", page: page.id, role: page.role, focusable: expected.length, tabStops: real.length, unreachable: missed, stopsWithoutIndicator: noIndicator,
    outlineBelow3to1: lowContrast, orderInversions: inversions, positiveTabindex: expected.filter((e) => e.tabindex && Number(e.tabindex) > 0).length,
    possibleTrap: trap, firstStop: first.name || "", firstStopVisible: !!first.inView && first.w > 1 && first.h > 1, indicatorKinds: [...new Set(real.map((x) => x.indicator))],
    ended: stops.some((x) => x.wrapped) ? "wrapped" : stops.some((x) => x.body) ? "left the page" : "limit" });
}

async function skipLink(s, h) {
  await open(s, h.base + "/torrents");
  await tab(s);
  const focused = await evaluate(s, `(() => { const e = document.activeElement; const r = e.getBoundingClientRect(); return { cls: e.className, href: e.getAttribute("href"), top: Math.round(r.top), visible: r.top >= 0 && r.width > 1 }; })()`);
  await key(s, "Enter", "Enter", 13, "\r");
  await sleep(200);
  const after = await evaluate(s, `({ id: document.activeElement.id, hash: location.hash })`);
  out({ kind: "widget", name: "skip link", ok: focused.cls.includes("skip-link") && focused.visible && after.id === "main" && after.hash === "#main", focused, after });
}

async function widgets(s, h) {
  // theme toggle with the keyboard
  await open(s, h.base + "/torrents");
  await evaluate(s, `document.getElementById("theme-toggle").focus()`);
  const before = await evaluate(s, `document.documentElement.getAttribute("data-theme") + "|" + document.getElementById("theme-toggle").getAttribute("aria-label")`);
  await key(s, "Enter", "Enter", 13, "\r");
  await sleep(150);
  const after = await evaluate(s, `document.documentElement.getAttribute("data-theme") + "|" + document.getElementById("theme-toggle").getAttribute("aria-label")`);
  out({ kind: "widget", name: "theme toggle (Enter)", ok: before !== after && /Theme: /.test(after), before, after });
  // search rules disclosure
  const hasHelp = await evaluate(s, `!!document.querySelector(".help-toggle summary")`);
  if (hasHelp) {
    await evaluate(s, `document.querySelector(".help-toggle summary").focus()`);
    await key(s, "Enter", "Enter", 13, "\r");
    await sleep(150);
    const open1 = await evaluate(s, `document.querySelector(".help-toggle").open`);
    out({ kind: "widget", name: "search rules disclosure (Enter)", ok: open1 === true });
  }
  // search form submitted from the input with Enter
  await open(s, h.base + "/torrents");
  await evaluate(s, `document.querySelector("form input[name=q]").focus(); document.querySelector("form input[name=q]").value = "a"`);
  await key(s, "Enter", "Enter", 13, "\r");
  for (let i = 0; i < 30; i++) { await sleep(100); if ((await evaluate(s, "location.search")).includes("q=a")) break; }
  out({ kind: "widget", name: "search submit (Enter in the field)", ok: (await evaluate(s, "location.search")).includes("q=a") });
  // chart range button with Space, a chart group's disclosure with Enter, the pipeline's range button with Space
  await setSession(s, h, "admin");
  await open(s, h.base + "/admin/crawlers/" + h.ids.reporting + "?view=charts");
  const btn = await evaluate(s, `(() => { const b = [...document.querySelectorAll('[data-chart] .chart-controls button')].find(b => b.textContent.trim() === "Hour"); if (!b) return false; b.focus(); return true; })()`);
  if (btn) {
    await key(s, " ", "Space", 32, " ");
    await sleep(1500);
    const pressed = await evaluate(s, `[...document.querySelectorAll('[data-chart] .chart-controls button[aria-pressed=true]')].map(b => b.textContent.trim()).includes("Hour")`);
    out({ kind: "widget", name: "chart range button (Space)", ok: pressed });
  } else out({ kind: "widget", name: "chart range button (Space)", ok: false, note: "no Hour button" });
  const sum = await evaluate(s, `(() => { const e = document.querySelector("details.chart-group > summary"); if (!e) return false; e.focus(); return true; })()`);
  if (sum) {
    await key(s, "Enter", "Enter", 13, "\r");
    await sleep(300);
    const closed = await evaluate(s, `document.querySelector("details.chart-group").open === false`);
    await key(s, "Enter", "Enter", 13, "\r");
    await sleep(800);
    const reopened = await evaluate(s, `document.querySelector("details.chart-group").open === true && document.querySelectorAll("details.chart-group:first-of-type .chart-canvas, details.chart-group .chart-canvas").length > 0`);
    out({ kind: "widget", name: "chart group disclosure (Enter, twice)", ok: closed === true && reopened === true });
  } else out({ kind: "widget", name: "chart group disclosure (Enter, twice)", ok: false, note: "no chart group" });
  await open(s, h.base + "/admin/crawlers/" + h.ids.reporting);
  const pb = await evaluate(s, `(() => { const b = [...document.querySelectorAll('[data-pipeline] .chart-controls button')].find(b => b.textContent.trim() === "Hour"); if (!b) return false; b.focus(); return true; })()`);
  if (pb) {
    await key(s, " ", "Space", 32, " ");
    await sleep(1500);
    const pressed = await evaluate(s, `[...document.querySelectorAll('[data-pipeline] .chart-controls button[aria-pressed=true]')].map(b => b.textContent.trim()).join() === "Hour" && !!document.querySelector("[data-pipeline] table")`);
    out({ kind: "widget", name: "pipeline range button (Space)", ok: pressed });
  } else out({ kind: "widget", name: "pipeline range button (Space)", ok: false, note: "no Hour button" });
}

// ---- zoom and reflow ----------------------------------------------------------------------------
const REFLOW = `(() => {
  const de = document.documentElement;
  const overflowX = de.scrollWidth - de.clientWidth;
  const scrollers = [];
  const culprits = [];
  const inScroller = (e) => { for (let n = e.parentElement; n && n !== document.body; n = n.parentElement) { const o = getComputedStyle(n).overflowX; if ((o === "auto" || o === "scroll" || o === "hidden") && n.scrollWidth > n.clientWidth + 1) return n; } return null; };
  for (const e of document.querySelectorAll("body *")) {
    const cs = getComputedStyle(e);
    if ((cs.overflowX === "auto" || cs.overflowX === "scroll") && e.scrollWidth > e.clientWidth + 1) scrollers.push((e.tagName.toLowerCase() + "." + String(e.className).trim().split(/\\s+/).join(".")).slice(0, 60));
    const r = e.getBoundingClientRect();
    if (r.width > 0 && r.right > innerWidth + 1 && cs.position !== "fixed" && !inScroller(e)) culprits.push((e.tagName.toLowerCase() + "." + String(e.className).trim().split(/\\s+/).join(".")).slice(0, 60) + " right=" + Math.round(r.right));
  }
  return { width: innerWidth, overflowX, scrollers: [...new Set(scrollers)].slice(0, 6), culprits: culprits.slice(0, 6) };
})()`;

async function reflowCheck(s, h, page) {
  for (const [label, w, hgt, dpr, mobile] of [["100%", 1280, 800, 1, false], ["200% zoom", 640, 400, 2, false], ["400% zoom (320 px)", 320, 256, 4, false], ["360 px", 360, 740, 2, true]]) {
    await viewport(s, w, hgt, dpr, mobile);
    await open(s, h.base + page.path);
    const r = await evaluate(s, REFLOW);
    out({ kind: "reflow", page: page.id, role: page.role, viewport: label, cssWidth: r.width, pageHorizontalScroll: r.overflowX > 1, overflowPx: r.overflowX,
      containedScrollers: r.scrollers, overflowingElements: r.culprits });
  }
  await viewport(s, 1280, 800, 1, false);
}

// ---- main ---------------------------------------------------------------------------------------
async function main() {
  const h = JSON.parse(fs.readFileSync(handoffPath, "utf8"));
  const axeSource = fs.readFileSync(axePath, "utf8");
  fs.writeFileSync(outPath, "");
  await connect();
  const version = (await (await fetch("http://127.0.0.1:9222/json/version")).json()).Browser;
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  const { sessionId: s } = await send("Target.attachToTarget", { targetId, flatten: true });
  for (const d of ["Page", "Runtime", "Log", "Network"]) await send(d + ".enable", {}, s);
  await viewport(s, 1280, 800);

  const pages = [
    { id: "login", path: "/login", role: "anon" },
    { id: "register", path: "/register/" + h.invite, role: "anon" },
    { id: "register-invalid", path: "/register/not-a-code", role: "anon" },
    { id: "password-forgot", path: "/password/forgot", role: "anon" },
    { id: "search", path: "/torrents", role: "user" },
    { id: "search-results", path: "/torrents?q=e", role: "user" },
    { id: "torrent-files", path: "/torrents/" + h.bigID, role: "user" },
    { id: "torrent-single", path: "/torrents/" + h.smallID, role: "user" },
    { id: "error", path: "/torrents/2147483000", role: "user" },
    { id: "account-profile", path: "/account?tab=profile", role: "user" },
    { id: "account-invitations", path: "/account?tab=invitations", role: "user" },
    { id: "account-rss", path: "/account?tab=rss", role: "user" },
    { id: "account-api", path: "/account?tab=api", role: "user" },
    { id: "api-index", path: "/api", role: "user" },
    { id: "api-docs-v2", path: "/api/v2", role: "user", third: true },
    { id: "admin-overview", path: "/admin", role: "admin" },
    { id: "admin-crawlers", path: "/admin/crawlers", role: "admin" },
    { id: "admin-crawler", path: "/admin/crawlers/" + h.ids.reporting, role: "admin" },
    { id: "admin-crawler-charts", path: "/admin/crawlers/" + h.ids.reporting + "?view=charts", role: "admin" },
    { id: "admin-crawler-details", path: "/admin/crawlers/" + h.ids.reporting + "?view=details", role: "admin" },
    { id: "admin-quarantine", path: "/admin/quarantine", role: "admin" },
    { id: "admin-users", path: "/admin/users", role: "admin" },
    { id: "admin-invitations", path: "/admin/invitations", role: "admin" },
    { id: "admin-trackers", path: "/admin/trackers", role: "admin" },
  ];

  // meta viewport (1.4.4): must not block zooming
  await setSession(s, h, "anon");
  await open(s, h.base + "/login");
  const meta = await evaluate(s, `(document.querySelector('meta[name=viewport]') || {}).content || ""`);
  out({ kind: "viewport-meta", content: meta, blocksZoom: /user-scalable\s*=\s*(no|0)|maximum-scale\s*=\s*(0?\.\d+|1(\.0+)?)\b/.test(meta) });

  // "dark" and "light" follow prefers-color-scheme (no stored choice); "explicit-light" and "explicit-dark"
  // set data-theme as the theme toggle does, under the opposite system preference.
  const themes = [["dark", "dark", null], ["light", "light", null], ["explicit-light", "dark", "light"], ["explicit-dark", "light", "dark"]];
  for (const [theme, media, attr] of themes) {
    await scheme(s, media);
    for (const p of pages) {
      await setSession(s, h, p.role);
      problems = [];
      await open(s, h.base + p.path);
      if (attr) { await evaluate(s, `document.documentElement.setAttribute("data-theme", ${JSON.stringify(attr)})`); await sleep(200); }
      const info = await evaluate(s, `({ title: document.title, status: document.body.innerText.slice(0, 40).replace(/\\s+/g, " "), h1: document.querySelectorAll("h1").length, main: document.querySelectorAll("main").length,
        lang: document.documentElement.lang, headingSkips: [...document.querySelectorAll("h1,h2,h3,h4,h5,h6")].map(x => +x.tagName[1]).reduce((a, l, i, all) => (i && l > all[i - 1] + 1 ? a.concat([all[i - 1] + ">" + l]) : a), []) })`);
      out({ kind: "page", page: p.id, theme, ...info, consoleErrors: problems.slice(0, 5) });
      await axeRun(s, p, theme, axeSource, p.third);
    }
  }

  await scheme(s, "dark");
  for (const p of pages) {
    await setSession(s, h, p.role);
    if (p.third) continue; // the vendored Swagger UI is not driven by keyboard here
    await keyboardCheck(s, h, p);
  }
  await setSession(s, h, "user");
  await skipLink(s, h);
  await widgets(s, h);
  for (const p of pages) {
    await setSession(s, h, p.role);
    await reflowCheck(s, h, p);
  }
  const summary = { done: true, ok: true, browser: version, axe: JSON.parse(fs.readFileSync(axePath.replace(/axe\.min\.js$/, "package.json"), "utf8")).version };
  fs.writeFileSync(handoffPath + ".result", JSON.stringify(summary) + "\n");
  console.log(JSON.stringify(summary));
  ws.close();
}

main().catch((e) => {
  fs.writeFileSync(handoffPath + ".result", JSON.stringify({ done: true, ok: false, error: String(e && e.stack || e) }) + "\n");
  console.error(e);
  process.exit(1);
});
