// Task 11 qualification C8: the crawler telemetry pages in a real browser
// (headless Chrome over the DevTools protocol, the Task 09B method). Node 22,
// no packages. It reads the handoff written by TestTelemetryQualifyC8Browser
// (internal/e2e/cli/telemetry_qualify_test.go) and writes <handoff>.result.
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

  // The crawler pages.
  const state = () => evaluate(s, `(document.querySelector("#telemetry .status") || {}).textContent || ""`);
  const want = h.phase === 1 ? { reporting: "reporting", stale: "stale", silent: "not reporting", stopped: "stopped", never: "no telemetry" }
    : { reporting: "unavailable" };
  for (const [k, w] of Object.entries(want)) {
    await open(s, h.base + "/admin/crawlers/" + h.ids[k]);
    check("page " + k + ": state " + w, (await state()) === w, await state());
  }
  if (h.phase === 1) {
    await open(s, h.base + "/admin/crawlers/" + h.ids.reporting);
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
    // Range and navigation: Hour, then earlier.
    await evaluate(s, `[...document.querySelector('[data-chart="retrieval"] .chart-controls').querySelectorAll("button")].find(b => b.textContent === "Hour").click()`);
    await sleep(1500);
    const hour = await evaluate(s, `(() => { const c = document.querySelector('[data-chart="retrieval"]'); return { pressed: [...c.querySelectorAll("button[aria-pressed=true]")].map(b => b.textContent), period: c.querySelector(".chart-period").textContent, rows: c.querySelector(".chart-text").textContent.trim().split("\\n").length - 1, canvases: c.querySelectorAll("canvas").length }; })()`);
    check("hour range: 60 minute buckets", hour.pressed.includes("Hour") && hour.rows === 60 && hour.canvases >= 4, JSON.stringify(hour));
    await evaluate(s, `[...document.querySelector('[data-chart="retrieval"] .chart-controls').querySelectorAll("button")].find(b => b.textContent.includes("Earlier")).click()`);
    await sleep(1500);
    const earlier = await evaluate(s, `(() => { const c = document.querySelector('[data-chart="retrieval"]'); return { period: c.querySelector(".chart-period").textContent, status: c.querySelector(".chart-status").textContent, next: !c.querySelectorAll("button")[6].disabled }; })()`);
    check("earlier hour: an explicit end and a later button", /^\d{4}-\d\d-\d\dT\d\d:\d\d:00Z$/.test(earlier.period) && earlier.next, JSON.stringify(earlier));
    // Privacy of the telemetry sections.
    const tele = await evaluate(s, `[...document.querySelectorAll("#telemetry, #charts, .section-card")].filter(e => !e.textContent.includes("Registry and activity")).map(e => e.textContent).join("\\n")`);
    check("telemetry sections carry no address, URL or path", !/\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b|https?:\/\/|\/home\/|\/var\//.test(tele), "");
    check("version and configuration shown", /0\.8\.0/.test(tele) && /63b2585c/.test(tele) && /leech max active/.test(tele), "");
    check("clock skew shown", /behind the database clock/.test(tele), "");
    await send("Page.captureScreenshot", { format: "png" }, s).then((r) => fs.writeFileSync(handoffPath.replace(/[^/]*$/, "c8-crawler-page.png"), Buffer.from(r.data, "base64")));
  } else {
    const charts = await evaluate(s, `document.querySelectorAll("[data-chart]").length`);
    check("unavailable: no charts, the reason shown", charts === 0 && /being upgraded/.test(await evaluate(s, `document.querySelector("#telemetry").textContent`)), "charts " + charts);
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
