// Task 11 qualification C8: the crawler telemetry pages in a real browser
// (headless Chrome over the DevTools protocol, the Task 09B method). Node 22,
// no packages. It reads the handoff written by TestTelemetryQualifyC8Browser
// (internal/e2e/cli/telemetry_qualify_test.go) and writes <handoff>.result.
//
// A crawler page has three views, chosen by ?view=overview|charts|details (default
// overview; any other value or parameter is a 400). Overview: the summary line, the
// stat tiles with their sparklines and the pipeline table. Charts: the eight
// collapsible chart groups. Details: registry, telemetry state, version and
// configuration, current values. Each check below loads the view that holds what it
// inspects; the sub-navigation, the 400, the collapsing of a group and the page width
// (1400 and 360 px) are checked too. Phase 2 has the telemetry unavailable: every
// view must say so without an error.
//
//   docker run -d --rm --name c8-chrome --network host --entrypoint /headless-shell/headless-shell \
//     chromedp/headless-shell --remote-debugging-address=127.0.0.1 --remote-debugging-port=9222 --no-sandbox
//   docker run --rm --network host -v "$DIR":/w node:22-alpine node /w/c8-browser.js /w/handoff.json
"use strict";
const fs = require("fs");

const handoffPath = process.argv[2];
let nextId = 1;
const pending = new Map();
const problems = [];
let ws;

function send(method, params = {}, sessionId) {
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
    if (m.method === "Runtime.consoleAPICalled" && (m.params.type === "error" || m.params.type === "warning"))
      problems.push("console " + m.params.type + ": " + m.params.args.map((a) => a.value || a.description).join(" "));
    if (m.method === "Log.entryAdded" && (m.params.entry.level === "error" || m.params.entry.level === "warning"))
      problems.push("log " + m.params.entry.level + ": " + m.params.entry.text);
  };
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// waitFor polls a page expression until it is true, for at most ms; the caller checks the result.
async function waitFor(s, expr, ms) {
  for (let t = 0; t < ms; t += 100) {
    if (await evaluate(s, expr)) return true;
    await sleep(100);
  }
  return false;
}

async function evaluate(s, expr) {
  const r = await send("Runtime.evaluate", { expression: expr, returnByValue: true, awaitPromise: true }, s);
  if (r.exceptionDetails) throw new Error("evaluate: " + r.exceptionDetails.text);
  return r.result.value;
}

async function open(s, url) {
  await send("Page.navigate", { url }, s);
  for (let i = 0; i < 100; i++) {
    await sleep(100);
    if ((await evaluate(s, "document.readyState")) === "complete") break;
  }
  // charts load asynchronously: wait until no chart says "Loading…"
  for (let i = 0; i < 100; i++) {
    const loading = await evaluate(s, `[...document.querySelectorAll(".chart-status")].filter(e => !e.hidden && e.textContent.includes("Loading")).length`);
    if (!loading) break;
    await sleep(100);
  }
  await sleep(300);
}

async function main() {
  const h = JSON.parse(fs.readFileSync(handoffPath, "utf8"));
  await connect();
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  const { sessionId: s } = await send("Target.attachToTarget", { targetId, flatten: true });
  for (const d of ["Page", "Runtime", "Log", "Network"]) await send(d + ".enable", {}, s);
  await send("Emulation.setDeviceMetricsOverride", { width: 1400, height: 1000, deviceScaleFactor: 1, mobile: false }, s);
  for (const c of h.cookies) await send("Network.setCookie", { name: c.name, value: c.value, url: h.base }, s);
  const checks = [];
  const check = (name, ok, detail) => checks.push({ name, ok: !!ok, detail });

  // The list.
  await open(s, h.base + "/admin/crawlers");
  const list = await evaluate(s, `Object.fromEntries([...document.querySelectorAll("table.admin-table tbody tr")].map(tr => {
    const cells = tr.querySelectorAll("td"); return [cells[0].querySelector("a").textContent, cells[cells.length - 2].textContent.trim()]; }))`);
  if (h.phase === 1) {
    check("list: reporting", /^reporting · /.test(list["c8-reporting"]), list["c8-reporting"]);
    check("list: stale", /^stale · /.test(list["c8-stale"]), list["c8-stale"]);
    check("list: not reporting", /^not reporting · /.test(list["c8-silent"]), list["c8-silent"]);
    check("list: stopped", /^stopped · /.test(list["c8-stopped"]), list["c8-stopped"]);
    check("list: no telemetry", list["c8-never"] === "no telemetry", list["c8-never"]);
  } else {
    check("list: unavailable", Object.values(list).every((v) => v === "unavailable"), JSON.stringify(list));
  }

  // The crawler pages. The state is on the Details view; the summary line (every view) names it too.
  const page = (id, view) => h.base + "/admin/crawlers/" + id + (view ? "?view=" + view : "");
  const state = () => evaluate(s, `(document.querySelector("#telemetry .status") || {}).textContent || ""`);
  const summary = () => evaluate(s, `[...document.querySelectorAll("ul.summary-line li")].map(li => li.textContent.trim())`);
  const want = h.phase === 1 ? { reporting: "reporting", stale: "stale", silent: "not reporting", stopped: "stopped", never: "no telemetry" }
    : { reporting: "unavailable" };
  // what the summary line says of the telemetry: "telemetry <state>", or just "no telemetry"
  const summaryWord = (w) => (w === "no telemetry" ? w : "telemetry " + w);
  for (const [k, w] of Object.entries(want)) {
    await open(s, page(h.ids[k], "details"));
    check("page " + k + ": state " + w, (await state()) === w, await state());
    await open(s, page(h.ids[k]));
    const sum = await summary();
    check((h.phase === 1 ? "overview " : "overview (unavailable) ") + k + ": summary line names the telemetry state",
      sum.includes(summaryWord(w)), JSON.stringify(sum));
  }
  // The sub-navigation: three links, exactly one is the current page.
  const tabs = () => evaluate(s, `(() => { const nav = document.querySelector("nav.subtabs"); if (!nav) return null;
    return { links: [...nav.querySelectorAll("a")].map(a => a.textContent.trim()), current: [...nav.querySelectorAll('a[aria-current="page"]')].map(a => a.textContent.trim()) }; })()`);
  const present = () => evaluate(s, `Object.fromEntries(["overview", "pipeline", "charts", "registry", "telemetry", "configuration", "current"].map(id => [id, !!document.getElementById(id)]))`);
  const labels = { overview: "Overview", charts: "Charts", details: "Details" };
  const privacy = []; // the text of the sections of every view of the reporting crawler
  const scan = async () => privacy.push(await evaluate(s, `[...document.querySelectorAll("#telemetry, #charts, .section-card")].filter(e => !e.textContent.includes("Registry and activity")).map(e => e.textContent).join("\\n")`));
  const wide = () => evaluate(s, `Math.max(document.documentElement.scrollWidth, document.body.scrollWidth) - document.documentElement.clientWidth`);
  const reporting = h.ids.reporting;

  if (h.phase === 1) {
    // Views and sub-navigation.
    await open(s, page(reporting));
    let pr = await present();
    check("views: the default URL is the Overview", pr.overview && pr.pipeline && !pr.charts && !pr.registry, JSON.stringify(pr));
    for (const v of ["overview", "charts", "details"]) {
      await open(s, page(reporting, v));
      const t = await tabs();
      check("views: " + v + " has three sub-tab links, only " + labels[v] + " is current",
        t && t.links.join(",") === "Overview,Charts,Details" && t.current.length === 1 && t.current[0] === labels[v], JSON.stringify(t));
    }
    const status = (q) => evaluate(s, `fetch(${JSON.stringify("/admin/crawlers/" + reporting + q)}, { credentials: "same-origin", redirect: "manual" }).then(r => r.status)`);
    const bogus = await status("?view=bogus");
    const extra = await status("?view=charts&x=1");
    const good = await status("?view=charts");
    check("views: an unknown view is a 400", bogus === 400, String(bogus));
    check("views: another query parameter is a 400", extra === 400, String(extra));
    check("views: a known view is a 200", good === 200, String(good));
    await sleep(300);
    // Chrome logs a refused request as a console error; these two are expected, nothing else is.
    for (let i = problems.length - 1; i >= 0; i--) if (/status of 400/.test(problems[i])) problems.splice(i, 1);

    // Overview: summary line, stat tiles and sparklines, the pipeline.
    await open(s, page(reporting, "overview"));
    await waitFor(s, `document.querySelectorAll(".stat-tile .spark canvas").length > 0`, 4000);
    const sum = await summary();
    check("overview: summary line with the state and the telemetry", sum.length >= 3 && sum.includes("telemetry reporting"), JSON.stringify(sum));
    const tiles = await evaluate(s, `[...document.querySelectorAll(".stat-tile[data-tile]")].map(t => ({ key: t.dataset.tile, value: (t.querySelector(".stat-value") || {}).textContent || "" }))`);
    check("overview: stat tiles with a text value", tiles.length > 0 && tiles.every((t) => t.value.trim() !== ""), JSON.stringify(tiles.slice(0, 4)));
    const spark = await evaluate(s, `({ canvases: document.querySelectorAll(".stat-tile .spark canvas").length, note: !document.querySelector(".spark-note").hidden })`);
    check("overview: sparklines are drawn and the note says what they are", spark.canvases > 0 && spark.note, JSON.stringify(spark));
    const pipe = await evaluate(s, `(() => { const p = document.querySelector("#pipeline"), a = p.querySelector(".chart-asof"), st = p.querySelector(".chart-status");
      return { rows: p.querySelectorAll(".pipeline-table tbody tr").length, asof: a.hidden ? "" : a.textContent, status: st.hidden ? "" : st.textContent,
        pressed: [...p.querySelectorAll(".chart-controls button[aria-pressed=true]")].map(b => b.textContent), buttons: [...p.querySelectorAll(".chart-controls button")].map(b => b.textContent) }; })()`);
    check("overview: the pipeline table has its steps", pipe.rows >= 5 && pipe.status === "", JSON.stringify(pipe));
    check("overview: the pipeline says when it was read", /^Data read at /.test(pipe.asof), pipe.asof);
    check("overview: pipeline ranges Hour, Day, Week with Day chosen", pipe.buttons.join(",") === "Hour,Day,Week" && pipe.pressed.join(",") === "Day", JSON.stringify(pipe));
    await scan();

    // Charts: the cards, then the collapsing of a group.
    await open(s, page(reporting, "charts"));
    const cards = await evaluate(s, `[...document.querySelectorAll("[data-chart]")].map(c => ({
      key: c.dataset.chart, canvases: c.querySelectorAll("canvas").length, status: c.querySelector(".chart-status").hidden ? "" : c.querySelector(".chart-status").textContent,
      notes: c.querySelector(".chart-notes").hidden ? "" : c.querySelector(".chart-notes").textContent, asof: c.querySelector(".chart-asof").textContent,
      text: c.querySelector(".chart-text").textContent }))`);
    check("eight chart cards", cards.length === 8, cards.map((c) => c.key).join(","));
    const ret = cards.find((c) => c.key === "retrieval") || {};
    check("retrieval draws plots", ret.canvases >= 4, "canvases " + ret.canvases + " status " + JSON.stringify(ret.status));
    check("every card says when it was read", cards.every((c) => /^Data read at /.test(c.asof)), cards.map((c) => c.asof).join(" | "));
    check("multi-session note", /rates and gauges are not shown/.test(ret.notes), ret.notes);
    check("gap-spanning note", /covered a gap/.test(ret.notes), ret.notes);
    check("sparse-samples note", /fewer gauge samples/.test(ret.notes), ret.notes);
    check("open-bucket note", /can still receive reports/.test(ret.notes), ret.notes);
    check("gaps are not zero in the text", /\t–/.test(ret.text) && /\[multiple_sessions\]/.test(ret.text), ret.text.split("\n").slice(-30, -25).join(" / "));
    check("suppressed rates keep counts", /\[multiple_sessions\][^\n]*– \(\d+\)/.test(ret.text), "");
    const groups = await evaluate(s, `[...document.querySelectorAll("[data-chart]")].map(c => { const g = c.querySelector("details.chart-group"), b = g && g.querySelector("summary .chart-badge");
      return { key: c.dataset.chart, details: !!g, open: !!g && g.open, badge: b ? { hidden: b.hidden, text: b.textContent } : null }; })`);
    check("charts: every group is a details element with a badge in its summary", groups.length === 8 && groups.every((g) => g.details && g.open && g.badge), JSON.stringify(groups));
    check("charts: a visible badge has text (a hidden one means no problem)", groups.every((g) => g.badge && (g.badge.hidden || g.badge.text.trim() !== "")),
      groups.filter((g) => g.badge && !g.badge.hidden).map((g) => g.key + ": " + g.badge.text).join(" | ") || "no badge is shown");
    // Collapse and reopen the retrieval group: its plots are drawn again, at the real width.
    const group = `document.querySelector('[data-chart="retrieval"] details.chart-group')`;
    const plots = () => evaluate(s, `(() => { const g = ${group}; return { open: g.open, canvases: g.querySelectorAll("canvas").length, old: [...g.querySelectorAll("canvas")].filter(c => c.__c8old).length }; })()`);
    await evaluate(s, `${group}.querySelectorAll("canvas").forEach(c => { c.__c8old = true; })`);
    await evaluate(s, `${group}.querySelector("summary").click()`);
    await sleep(500);
    const closed = await plots();
    await evaluate(s, `${group}.querySelector("summary").click()`);
    await sleep(1000);
    const reopened = await plots();
    check("charts: a group collapses", closed.open === false, JSON.stringify(closed));
    check("charts: the reopened group is drawn again", reopened.open && reopened.canvases >= 4 && reopened.old === 0, JSON.stringify(reopened));
    // Range and navigation: Hour, then earlier.
    await evaluate(s, `[...document.querySelector('[data-chart="retrieval"] .chart-controls').querySelectorAll("button")].find(b => b.textContent === "Hour").click()`);
    await sleep(1500);
    const hour = await evaluate(s, `(() => { const c = document.querySelector('[data-chart="retrieval"]'); return { pressed: [...c.querySelectorAll("button[aria-pressed=true]")].map(b => b.textContent), period: c.querySelector(".chart-period").textContent, rows: c.querySelector(".chart-text").textContent.trim().split("\\n").length - 1, canvases: c.querySelectorAll("canvas").length }; })()`);
    check("hour range: 60 minute buckets", hour.pressed.includes("Hour") && hour.rows === 60 && hour.canvases >= 4, JSON.stringify(hour));
    await evaluate(s, `[...document.querySelector('[data-chart="retrieval"] .chart-controls').querySelectorAll("button")].find(b => b.textContent.includes("Earlier")).click()`);
    await sleep(1500);
    // button[6] is "Later ›": the card's buttons are the five ranges (0-4), "‹ Earlier" (5) and "Later ›" (6)
    const earlier = await evaluate(s, `(() => { const c = document.querySelector('[data-chart="retrieval"]'); return { period: c.querySelector(".chart-period").textContent, status: c.querySelector(".chart-status").textContent, later: c.querySelectorAll("button")[6].textContent, next: !c.querySelectorAll("button")[6].disabled }; })()`);
    check("earlier hour: an explicit end and a later button", /^\d{4}-\d\d-\d\dT\d\d:\d\d:00Z$/.test(earlier.period) && /^Later/.test(earlier.later) && earlier.next, JSON.stringify(earlier));
    await scan();
    await send("Page.captureScreenshot", { format: "png" }, s).then((r) => fs.writeFileSync(handoffPath.replace(/[^/]*$/, "c8-crawler-page.png"), Buffer.from(r.data, "base64")));

    // Details: the sections, version and configuration, clock skew.
    await open(s, page(reporting, "details"));
    pr = await present();
    check("details: registry, telemetry, configuration and current values are there", pr.registry && pr.telemetry && pr.configuration && pr.current && !pr.charts && !pr.pipeline, JSON.stringify(pr));
    await scan();
    const details = await evaluate(s, `document.querySelector("#telemetry").textContent + "\\n" + document.querySelector("#configuration").textContent + "\\n" + document.querySelector("#current").textContent`);
    // Privacy of the telemetry sections of all three views.
    const tele = privacy.join("\n");
    check("telemetry sections carry no address, URL or path", privacy.length === 3 && !/\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b|https?:\/\/|\/home\/|\/var\//.test(tele), "views scanned " + privacy.length);
    check("version and configuration shown", /0\.8\.0/.test(details) && /63b2585c/.test(details) && /leech max active/.test(details), "");
    check("clock skew shown", /behind the database clock/.test(details), "");

    // No horizontal scrolling of the page, wide and narrow.
    for (const [width, height] of [[1400, 1000], [360, 800]]) {
      await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 1, mobile: false }, s);
      const over = {};
      for (const v of ["overview", "charts", "details"]) { await open(s, page(reporting, v)); over[v] = await wide(); }
      check("layout: no horizontal overflow at " + width + " px", Object.values(over).every((x) => x <= 0), JSON.stringify(over));
    }
    await send("Emulation.setDeviceMetricsOverride", { width: 1400, height: 1000, deviceScaleFactor: 1, mobile: false }, s);
  } else {
    // Telemetry unavailable: Details keeps the reason, Overview and Charts say it and have nothing to draw.
    await open(s, page(reporting, "details"));
    const charts = await evaluate(s, `document.querySelectorAll("[data-chart]").length`);
    check("unavailable: no charts, the reason shown", charts === 0 && /being upgraded/.test(await evaluate(s, `document.querySelector("#telemetry").textContent`)), "charts " + charts);
    await open(s, page(reporting, "overview"));
    const ov = await evaluate(s, `({ text: document.querySelector("#overview").textContent, tiles: document.querySelectorAll(".stat-tile").length, pipeline: !!document.querySelector("[data-pipeline]"), canvases: document.querySelectorAll("canvas").length })`);
    check("overview (unavailable): the reason shown, no tiles, pipeline or canvas", /being upgraded/.test(ov.text) && ov.tiles === 0 && !ov.pipeline && ov.canvases === 0, JSON.stringify({ ...ov, text: ov.text.slice(0, 160) }));
    await open(s, page(reporting, "charts"));
    const ch = await evaluate(s, `({ text: document.body.textContent, cards: document.querySelectorAll("[data-chart]").length })`);
    check("charts (unavailable): no chart, the reason shown", ch.cards === 0 && /There are no charts/.test(ch.text) && /being upgraded/.test(ch.text), "cards " + ch.cards);
  }
  check("no console error, exception or CSP violation", problems.length === 0, problems.join(" | "));
  const ok = checks.every((c) => c.ok);
  fs.writeFileSync(handoffPath + ".result", JSON.stringify({ phase: h.phase, ok, checks }) + "\n");
  console.log(JSON.stringify({ phase: h.phase, ok, failed: checks.filter((c) => !c.ok) }));
  ws.close();
}

main().catch((e) => {
  const h = (() => { try { return JSON.parse(fs.readFileSync(handoffPath, "utf8")); } catch { return {}; } })();
  fs.writeFileSync(handoffPath + ".result", JSON.stringify({ phase: h.phase, ok: false, error: String(e) }) + "\n");
  console.error(e);
  process.exit(1);
});
