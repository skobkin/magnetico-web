// Self-tests of internal/web/ui/static/admin.js. Run with Node (no packages):
//   docker run --rm -v "$PWD":/w -w /w node:22-alpine node internal/web/ui/jstest/admin_test.js
// (or `node internal/web/ui/jstest/admin_test.js` with a local Node). They are
// not part of `go test`: the repository has no JavaScript toolchain; the Go suite
// pins the source invariants (no innerHTML, one fetch, CSP-safe) statically.
"use strict";
const assert = require("assert");
const path = require("path");

let failed = 0;
function test(name, fn) {
  try { fn(); console.log("ok   " + name); } catch (e) { failed++; console.log("FAIL " + name + "\n     " + (e && e.stack || e)); }
}
const script = path.join(__dirname, "..", "static", "admin.js");

// CI runs the suite under several time zones (TZ=...) to show that nothing depends on the
// browser's zone; EXPECT_TZ_OFFSET (minutes, as Date.getTimezoneOffset reports it on
// 2026-11-25) makes a run fail when the image does not know the zone, instead of silently
// running in UTC.
if (process.env.EXPECT_TZ_OFFSET !== undefined) {
  assert.strictEqual(new Date(Date.UTC(2026, 10, 25)).getTimezoneOffset(), Number(process.env.EXPECT_TZ_OFFSET),
    "the requested time zone is not in effect in this image");
}

// ---- pure functions (no DOM present while loading) ----
const pure = require(script);

const series = {
  chart: "throughput", granularity: "day", period: "2026-11-24",
  buckets: ["2026-11-24T00:00:00Z", "2026-11-24T01:00:00Z", "2026-11-24T02:00:00Z", "2026-11-24T03:00:00Z"],
  partial: [false, true, false, false],
  lines: [
    { key: "a", label: "Alpha", unit: "records", group: "G1", values: [5, null, 0, 12345.678] },
    { key: "b", label: "Beta", unit: "records", group: "G1", stack: true, values: [1, 2, null, 4] },
    { key: "c", label: "Gamma", unit: "records", group: "G1", stack: true, values: [10, null, 3, 4] },
    { key: "r", label: "Rate", unit: "ratio", group: "G2", values: [0.5, null, null, null] },
  ],
};

// ---- confirmations (#94) ----
function click(match, extra) {
  const ev = Object.assign({ button: 0, prevented: false, preventDefault() { this.prevented = true; },
    target: { closest: (sel) => match[sel] || null } }, extra);
  return ev;
}

test("aConfirmationLinkOpensItsDialog", () => {
  let shown = 0;
  const dialog = { showModal() { shown++; }, querySelector: () => null };
  const page = { getElementById: (id) => id === "disable" ? dialog : null };
  const link = { getAttribute: () => "disable" };
  const ev = click({ "a[data-confirm]": link });
  assert.strictEqual(pure.openConfirm(ev, page), true);
  assert.ok(ev.prevented && shown === 1);
});

// Enter on the trigger and Enter again must not make a change: focus starts on Cancel,
// unless the dialog asks for a number, where the browser's focus on the field is kept.
test("aDialogWithoutAFieldStartsOnCancel", () => {
  for (const [field, want] of [[null, ["show", "focus Cancel"]], [{}, ["show"]]]) {
    const done = [];
    const found = { 'input[type="number"]': field, "[data-cancel]": { focus() { done.push("focus Cancel"); } } };
    const dialog = { showModal() { done.push("show"); }, querySelector: (sel) => found[sel] };
    const link = { getAttribute: () => "x" };
    pure.openConfirm(click({ "a[data-confirm]": link }), { getElementById: () => dialog });
    assert.deepStrictEqual(done, want);
  }
});

test("theConfirmationLinkIsFollowedWhenNoDialogCanOpen", () => {
  const link = { getAttribute: () => "disable" };
  const old = { getElementById: () => ({}) }; // no showModal
  const modern = { getElementById: () => ({ showModal() { throw new Error("must not open"); } }) };
  for (const [ev, page] of [
    [click({ "a[data-confirm]": link }), old],
    [click({ "a[data-confirm]": link }, { ctrlKey: true }), modern],
    [click({ "a[data-confirm]": link }, { button: 1 }), modern],
    [click({}), modern],
  ]) {
    assert.strictEqual(pure.openConfirm(ev, page), false);
    assert.strictEqual(ev.prevented, false);
  }
});

test("cancelClosesTheDialogAndIsAPlainLinkOutsideOne", () => {
  let closed = 0;
  const inside = click({ "[data-cancel]": { closest: () => ({ close() { closed++; } }) } });
  assert.strictEqual(pure.closeConfirm(inside), true);
  assert.ok(inside.prevented && closed === 1);
  const outside = click({ "[data-cancel]": { closest: () => null } });
  assert.strictEqual(pure.closeConfirm(outside), false);
  assert.strictEqual(outside.prevented, false);
});

test("nullBucketsRenderAsGaps", () => {
  const xs = pure.bucketSeconds(series);
  assert.deepStrictEqual(xs, [1779580800, 1779584400, 1779588000, 1779591600].map((_, i) => Date.parse(series.buckets[i]) / 1000));
  const g = pure.groupsOf(series)[0];
  const cols = pure.plotData(xs, g.lines);
  assert.strictEqual(cols[1][1], null, "a missing bucket is null, never 0");
  assert.strictEqual(cols[1][2], 0, "a measured zero stays 0");
  assert.strictEqual(cols[3][1], null, "a stacked line is null where its own value is missing");
});

test("stackedLinesAreCumulative", () => {
  const g = pure.groupsOf(series)[0];
  const cols = pure.plotData(pure.bucketSeconds(series), g.lines);
  assert.deepStrictEqual(cols[2], [1, 2, null, 4], "the first stacked line starts at zero");
  assert.deepStrictEqual(cols[3], [11, null, 3, 8], "the next stacked line adds the previous one");
});

test("hidingAStackedLineRestacksTheLinesAboveIt", () => {
  const g = pure.groupsOf(series)[0];
  const xs = pure.bucketSeconds(series);
  const cols = pure.plotData(xs, g.lines, [true, false, true]);
  assert.deepStrictEqual(cols[3], [10, null, 3, 4], "Gamma closes the gap Beta left");
  assert.deepStrictEqual(pure.plotData(xs, g.lines, [true, true, true]), pure.plotData(xs, g.lines), "all shown is the default");
  const b = pure.stackBases(g.lines, 4, [true, false, true]);
  assert.deepStrictEqual(b[2], [0, 0, 0, 0], "a hidden line adds nothing to the bases above it");
});

test("stackedLegendShowsTheLineOwnValueNotTheCumulativeHeight", () => {
  const g = pure.groupsOf(series)[0];
  const fmt = pure.formatterFor("records");
  assert.strictEqual(pure.legendValue(g.lines[2], fmt, 0), "10", "Gamma's own 10, not the 11 it is drawn at");
  assert.strictEqual(pure.legendValue(g.lines[2], fmt, 1), "–", "a gap is a dash");
  assert.strictEqual(pure.legendValue(g.lines[2], fmt, null), "–", "no bucket under the cursor");
});

test("groupsKeepOrderAndNeverMixUnits", () => {
  const groups = pure.groupsOf(series);
  assert.deepStrictEqual(groups.map((g) => g.title), ["G1", "G2"]);
  assert.strictEqual(groups[1].lines[0].unit, "ratio");
});

test("noDataStateShown", () => {
  assert.strictEqual(pure.hasData({ lines: [{ values: [null, null] }, { values: [] }] }), false);
  assert.strictEqual(pure.hasData({ lines: [{ values: [null, 0] }] }), true, "a measured zero is data");
  assert.strictEqual(pure.hasData({}), false);
  assert.strictEqual(pure.problemMessage(404), pure.NO_DATA);
});

test("errorStateShown", () => {
  for (const s of [0, 400, 401, 403, 500, 503]) {
    const m = pure.problemMessage(s);
    assert.ok(m.length > 5 && m.length < 100, "short message for " + s);
    assert.ok(!/sql|pgx|select|stack|error:/i.test(m), "no internals in the message for " + s);
  }
  assert.ok(pure.problemMessage(403).includes("administrator"));
  assert.strictEqual(pure.problemMessage(503, true), pure.TELEMETRY_UNAVAILABLE);
  assert.notStrictEqual(pure.problemMessage(503, true), pure.NO_DATA, "unavailable telemetry never reads as no data");
  assert.strictEqual(pure.problemMessage(503), "The statistics are temporarily unavailable.", "the statistics charts keep their message");
  assert.strictEqual(pure.problemMessage(404, true), pure.NO_DATA);
});

test("summaryTableMatchesSeries", () => {
  const rows = pure.summaryText(series).trimEnd().split("\n");
  assert.strictEqual(rows.length, series.buckets.length + 1, "one row per bucket plus the header");
  assert.strictEqual(rows[0], "period\tAlpha\tBeta\tGamma\tRate");
  const cells = rows.slice(1).map((r) => r.split("\t"));
  assert.ok(cells[1][0].endsWith("(partial)") && !cells[0][0].includes("partial"));
  assert.strictEqual(cells[1][1], "–", "a gap is a dash");
  assert.strictEqual(cells[2][1], "0", "a measured zero is 0");
  assert.strictEqual(cells[3][1], "12,346");
  assert.strictEqual(cells[0][4], "0.5");
  for (const row of cells) assert.strictEqual(row.length, 5);
});

test("formatters", () => {
  assert.strictEqual(pure.fmtBytes(1536), "1.5 KiB");
  assert.strictEqual(pure.formatterFor("ratio")(0.25), "25 %");
  assert.strictEqual(pure.formatterFor("bytes")(0), "0 B");
});

test("throughputChartHasEnqueuedAndSettledSeriesVisibleByDefault", () => {
  assert.strictEqual(pure.visibleByDefault("throughput", "enqueued"), true);
  assert.strictEqual(pure.visibleByDefault("throughput", "settled"), true);
  assert.strictEqual(pure.visibleByDefault("throughput", "received"), false, "received and acknowledged are one legend click away");
  assert.strictEqual(pure.visibleByDefault("throughput", "acknowledged"), false);
  assert.strictEqual(pure.visibleByDefault("outcomes", "stored_new"), true, "every other chart shows every line");
});

test("throughputIsGroupedBarsOutcomesAreStackedBarsOthersAreLines", () => {
  assert.strictEqual(pure.lineKind({ chart: "throughput" }, { key: "enqueued" }), "grouped");
  assert.strictEqual(pure.lineKind({ chart: "outcomes" }, { key: "stored_new", stack: true }), "stacked");
  assert.strictEqual(pure.lineKind({ chart: "outcomes" }, { key: "torrents_created" }), "line", "the creation count is a line over the stacked settlements");
  assert.strictEqual(pure.lineKind({ chart: "storage" }, { key: "indexes", stack: true }), "area");
  assert.strictEqual(pure.lineKind({ chart: "queue" }, { key: "queue_avg" }), "line");
});

test("barGeometryGroupsWithinABucketAndStacksOverOneSlot", () => {
  const slots = [0, 1, 2].map((i) => pure.groupedSlot(100, 200, 3, i));
  assert.ok(Math.abs(slots[0][0] - 110) < 1e-9, "the first bar starts after the 10 % margin");
  assert.ok(slots[0][0] + slots[0][1] <= slots[1][0] + 1e-9 && slots[1][0] + slots[1][1] <= slots[2][0] + 1e-9, "bars of a group never overlap");
  assert.ok(slots[2][0] + slots[2][1] <= 190 + 1e-9, "and stay inside the bucket's margin");
  const st = pure.stackedSlot(100, 200);
  assert.deepStrictEqual(st.map((v) => Math.round(v)), [110, 80]);
});

test("bucketEndsFollowTheGranularityInUTC", () => {
  const day = pure.bucketEnds({ granularity: "day", buckets: ["2026-11-24T23:00:00Z"] });
  assert.strictEqual(day[0], Date.parse("2026-11-25T00:00:00Z") / 1000);
  const month = pure.bucketEnds({ granularity: "month", buckets: ["2026-02-28T00:00:00Z"] });
  assert.strictEqual(month[0], Date.parse("2026-03-01T00:00:00Z") / 1000, "a day bucket ends at the next UTC midnight");
  const year = pure.bucketEnds({ granularity: "year", buckets: ["2026-02-01T00:00:00Z", "2026-12-01T00:00:00Z"] });
  assert.deepStrictEqual(year, [Date.parse("2026-03-01T00:00:00Z") / 1000, Date.parse("2027-01-01T00:00:00Z") / 1000], "month lengths differ; the last month ends in the next year");
});

test("stackBasesAreTheCumulativeTotalBelowEachStackedLine", () => {
  const lines = [{ stack: true, values: [1, null, 3] }, { stack: false, values: [9, 9, 9] }, { stack: true, values: [2, 5, null] }];
  const b = pure.stackBases(lines, 3);
  assert.deepStrictEqual(b[0], [0, 0, 0]);
  assert.deepStrictEqual(b[2], [1, 0, 3], "a missing value adds nothing; the line in between is not stacked");
  assert.strictEqual(b[1], undefined);
});

test("stackBandsSkipHiddenAndUnstackedLines", () => {
  const lines = [{ stack: true }, { stack: false }, { stack: true }, { stack: true }, { stack: true }];
  const kinds = ["area", "line", "area", "area", "area"], fill = (i) => "f" + i;
  assert.deepStrictEqual(pure.stackBands(lines, kinds, null, fill).map((b) => b.series), [[3, 1], [4, 3], [5, 4]],
    "an unstacked line in between is skipped");
  assert.deepStrictEqual(pure.stackBands(lines, kinds, [false, true, true, false, true], fill),
    [{ series: [5, 3], fill: "f4" }], "a hidden area is never a band's lower edge, and the lowest visible area has no band");
  assert.deepStrictEqual(pure.stackBands(lines, ["stacked", "line", "stacked", "stacked", "stacked"], null, fill), [], "stacked bars have no bands");
});

test("sameShownComparesVisibilityOnly", () => {
  assert.ok(pure.sameShown([true, false], [true, false]));
  assert.ok(!pure.sameShown([true, false], [true, true]));
  assert.ok(!pure.sameShown([true], [true, true]));
});

test("tickAndLegendTimesAreUTCWhateverTheBrowserZoneIs", () => {
  const calls = [];
  const fake = { tzDate: (d, tz) => { calls.push([d.getTime(), tz]); return { tz }; } };
  const f = pure.utcTzDate(fake);
  assert.deepStrictEqual(f(1700000000), { tz: "Etc/UTC" });
  assert.deepStrictEqual(calls[0], [1700000000000, "Etc/UTC"]);
  // the text rendering is string-based, so it cannot depend on the zone either
  const label = pure.periodLabel("day", "2026-11-24T23:00:00Z");
  assert.strictEqual(label, "2026-11-24 23:00");
});

test("notesAreCountedPerKindAndShownInTheText", () => {
  const sr = { granularity: "day", buckets: ["2026-11-24T00:00:00Z", "2026-11-24T01:00:00Z", "2026-11-24T02:00:00Z"], partial: [false, false, false],
    notes: [null, ["approximate_counts"], ["approximate_counts", "unknown_code"]], lines: [{ label: "L", values: [1, 2, 3] }] };
  assert.strictEqual(pure.notesText(sr), "Note: queue or quarantine row counts are estimates in 2 buckets.");
  assert.strictEqual(pure.notesText({ notes: [null, null] }), "");
  assert.strictEqual(pure.notesText({ notes: [["reconciliation_mismatch"]] }), "Note: the storage categories did not add up to the total in 1 bucket.");
  const text = pure.summaryText(sr);
  assert.ok(text.includes("2026-11-24 01:00 [approximate_counts]"), text);
  assert.ok(!text.includes("2026-11-24 00:00 ["), "a bucket without notes is unmarked");
});

test("cachedDataNeverReadsAsCurrent", () => {
  assert.deepStrictEqual(pure.freshnessCaption({ fetched_at: "2026-11-25T10:00:00Z", stale: false }), { text: "Data read at 2026-11-25 10:00:00 UTC.", stale: false });
  const st = pure.freshnessCaption({ fetched_at: "2026-11-25T10:00:00Z", stale: true });
  assert.ok(st.stale && st.text.startsWith("The database could not be read just now") && st.text.includes("2026-11-25 10:00:00 UTC"), st.text);
  assert.deepStrictEqual(pure.freshnessCaption(undefined), { text: "", stale: false });
});

// ---- the steps of the pipeline must share one window ----
const minuteWindow = (endISO, n = 3) => {
  const end = Date.parse(endISO), out = [];
  for (let i = n; i >= 1; i--) out.push(new Date(end - i * 60000).toISOString().replace(".000Z", "Z"));
  return out;
};

test("seriesWindowIsAComparableKeyAndNullSafe", () => {
  const a = { buckets: minuteWindow("2026-11-29T10:03:00Z") }, same = { buckets: minuteWindow("2026-11-29T10:03:00Z") };
  assert.strictEqual(pure.seriesWindow(a), pure.seriesWindow(same));
  assert.notStrictEqual(pure.seriesWindow(a), pure.seriesWindow({ buckets: minuteWindow("2026-11-29T10:04:00Z") }), "shifted by a bucket");
  assert.notStrictEqual(pure.seriesWindow(a), pure.seriesWindow({ buckets: minuteWindow("2026-11-29T10:03:00Z", 2) }), "a different length");
  for (const empty of [null, undefined, {}, { buckets: [] }]) assert.strictEqual(pure.seriesWindow(empty), null);
});

test("commonWindowIsTheLatestAndItsEndIsTheNextBucketStart", () => {
  const old = { resolution: "minute", buckets: minuteWindow("2026-11-29T10:03:00Z") }, late = { resolution: "minute", buckets: minuteWindow("2026-11-29T10:04:00Z") };
  assert.strictEqual(pure.windowsAligned([old, late, old]), false);
  assert.strictEqual(pure.windowsAligned([late, { buckets: minuteWindow("2026-11-29T10:04:00Z") }]), true);
  assert.strictEqual(pure.windowsAligned([late, {}, null]), true, "a series without buckets is not compared");
  const c = pure.commonWindow([old, late, old]);
  assert.strictEqual(c.index, 1);
  assert.strictEqual(c.key, pure.seriesWindow(late));
  assert.strictEqual(c.end, "2026-11-29T10:04:00Z", "the server reads (end - n steps, end]: the last bucket start plus one step");
  assert.strictEqual(pure.commonWindow([{}, null]), null);
  assert.strictEqual(pure.commonWindow([]), null);
  assert.strictEqual(pure.windowEnd({ resolution: "5min", buckets: ["2026-11-29T10:05:00Z"] }), "2026-11-29T10:10:00Z");
  assert.strictEqual(pure.windowEnd({ resolution: "hour", buckets: ["2026-11-29T23:00:00Z"] }), "2026-11-30T00:00:00Z");
  assert.strictEqual(pure.windowEnd({ buckets: ["2026-11-29T10:05:00Z"] }), "", "no resolution: no end");
  assert.strictEqual(pure.windowEnd({ resolution: "minute", buckets: [] }), "");
});

test("combinedFreshnessUsesTheOldestReadAndAnyStale", () => {
  const f = (at, stale) => ({ fetched_at: at, stale });
  const mixed = pure.combinedFreshness([f("2026-11-29T10:02:00Z", false), f("2026-11-29T10:00:00Z", true), f("2026-11-29T10:01:00Z", false)]);
  assert.strictEqual(mixed.stale, true);
  assert.ok(mixed.text.startsWith("The database could not be read just now") && mixed.text.includes("2026-11-29 10:00:00 UTC"), mixed.text);
  const fresh = pure.combinedFreshness([f("2026-11-29T10:02:00Z", false), f("2026-11-29T10:01:00Z", false)]);
  assert.deepStrictEqual(fresh, { text: "Data read at 2026-11-29 10:01:00 UTC.", stale: false });
  const sparse = pure.combinedFreshness([undefined, {}, f("2026-11-29T10:02:00Z", false), null]);
  assert.deepStrictEqual(sparse, { text: "Data read at 2026-11-29 10:02:00 UTC.", stale: false }, "entries without a read time are ignored");
  assert.deepStrictEqual(pure.combinedFreshness([]), { text: "", stale: false });
  assert.deepStrictEqual(pure.combinedFreshness(undefined), { text: "", stale: false });
  assert.deepStrictEqual(pure.combinedFreshness([{}, undefined]), { text: "", stale: false });
});

// ---- the DOM part, against a tiny fake DOM ----
class FakeElement {
  constructor(tag) {
    this.tag = tag; this.children = []; this.attrs = {}; this.listeners = {}; this._text = ""; this.className = ""; this.hidden = false;
    this.style = {}; this.clientWidth = 600; this.found = {}; this.foundAll = {};
    const self = this;
    Object.defineProperty(this, "innerHTML", { set() { throw new Error("innerHTML was assigned"); }, get() { return ""; } });
    Object.defineProperty(this, "outerHTML", { set() { throw new Error("outerHTML was assigned"); } });
    Object.defineProperty(this, "textContent", { get() { return self._text + self.children.map((c) => c.textContent).join(""); },
      set(v) { self._text = String(v); self.children = []; } });
  }
  get firstChild() { return this.children[0] || null; }
  appendChild(c) { this.children.push(c); return c; }
  removeChild(c) { this.children = this.children.filter((x) => x !== c); return c; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] === undefined ? null : this.attrs[k]; }
  addEventListener(t, f) { (this.listeners[t] = this.listeners[t] || []).push(f); }
  querySelector(sel) { return this.found[sel] || null; }
  querySelectorAll(sel) { return this.foundAll[sel] || []; }
}

// A recording 2D context: what a sparkline draws, as a list of calls.
function recorder() {
  const log = [];
  const ctx = { log };
  ["clearRect", "beginPath", "moveTo", "lineTo", "stroke", "arc", "fill"].forEach((m) => { ctx[m] = (...a) => log.push([m, ...a]); });
  return ctx;
}

function runDom(responder, attrs, found, docAll) {
  const created = [];
  const card = new FakeElement("article");
  card.attrs["data-chart"] = "throughput";
  Object.assign(card.attrs, attrs || {});
  card.found = { ".chart-status": new FakeElement("p"), ".chart-plots": new FakeElement("div"), ".chart-text": new FakeElement("pre"), ".chart-controls": new FakeElement("div"), ".chart-asof": new FakeElement("p"), ".chart-notes": new FakeElement("p") };
  Object.assign(card.found, found || {});
  const plots = [];
  const sandbox = {
    document: {
      readyState: "complete",
      documentElement: new FakeElement("html"),
      querySelectorAll: (sel) => (sel === "[data-chart]" ? [card] : (docAll && docAll[sel]) || []),
      createElement: (tag) => {
        const e = new FakeElement(tag);
        if (tag === "canvas") { const r = recorder(); e.ctx = r; e.getContext = () => r; }
        created.push(e);
        return e;
      },
      addEventListener() {},
    },
    getComputedStyle: () => ({ getPropertyValue: () => "" }),
    fetch: responder,
    uPlot: Object.assign(function (opts, data, target) {
      this.series = opts.series.map((x) => ({ show: x.show !== false }));
      this.data = data;
      this.setDataCalls = 0;
      this.setData = (d) => { this.data = d; this.setDataCalls++; };
      this.bands = (opts.bands || []).slice();
      this.addBand = (b) => { this.bands.push(b); };
      this.delBand = (i) => { if (i === null || i === undefined) this.bands = []; else this.bands.splice(i, 1); };
      this.destroy = () => {};
      plots.push({ opts, data, target, u: this });
    }, { tzDate: (d, tz) => ({ d, tz }) }),
    addEventListener() {}, clearTimeout() {}, setTimeout() { return 0; },
  };
  sandbox.window = sandbox;
  const src = require("fs").readFileSync(script, "utf8");
  new Function(...Object.keys(sandbox), "module", src).call(sandbox, ...Object.values(sandbox), undefined);
  return { card, plots, created };
}

const tick = () => new Promise((r) => setImmediate(r));

// ---- crawler telemetry series (crawler-telemetry-v1 §8.3) ----
const tel = {
  chart: "retrieval", granularity: "hour", resolution: "minute", period: "latest",
  buckets: ["2026-11-29T10:00:00Z", "2026-11-29T10:01:00Z", "2026-11-29T10:02:00Z"],
  partial: [false, false, true],
  notes: [["multiple_sessions"], null, ["open", "spans_gap"]],
  lines: [
    { key: "retrieval_succeeded", label: "succeeded", unit: "per_s", group: "hashes per second", values: [null, 2.5, 1], counts: [30, 150, 60] },
    { key: "leech_active", label: "active leeches", unit: "count", group: "active leeches", values: [null, 12, null], min: [null, 3, null], max: [null, 30, null] },
  ],
};

test("telemetrySeriesURL", () => {
  assert.strictEqual(pure.seriesURL("/admin/api/crawlers/x/series", "telemetry", "dht", "week", "2026-11-29T10:00:00Z"),
    "/admin/api/crawlers/x/series?group=dht&range=week&end=2026-11-29T10%3A00%3A00Z");
  assert.strictEqual(pure.seriesURL("", "", "queue", "day", ""), "/admin/api/series?chart=queue&g=day");
});

test("telemetryBucketsEndAtTheirResolution", () => {
  const start = Date.UTC(2026, 10, 29, 10) / 1000;
  assert.deepStrictEqual(pure.bucketEnds(tel), [start + 60, start + 120, start + 180]);
  assert.deepStrictEqual(pure.bucketEnds({ resolution: "5min", buckets: [tel.buckets[0]] }), [start + 300]);
  assert.deepStrictEqual(pure.bucketEnds({ resolution: "hour", buckets: [tel.buckets[0]] }), [start + 3600]);
  assert.strictEqual(pure.bucketLabel(tel, tel.buckets[1]), "2026-11-29 10:01");
});

test("telemetrySummaryKeepsSuppressedCounts", () => {
  const rows = pure.summaryText(tel).trim().split("\n");
  assert.strictEqual(rows[1], "2026-11-29 10:00 [multiple_sessions]\t– (30)\t–", "a suppressed rate keeps its count, a gap stays a gap");
  assert.strictEqual(rows[2], "2026-11-29 10:01\t2.5 (150)\t12 [3–30]");
  assert.strictEqual(rows[3], "2026-11-29 10:02 (open) [open, spans_gap]\t1 (60)\t–");
  assert.strictEqual(pure.hasData(tel), true);
});

test("telemetryNotesAndUnits", () => {
  const text = pure.notesText(tel);
  for (const want of ["rates and gauges are not shown", "can still receive reports", "covered a gap"]) assert.ok(text.includes(want), text);
  assert.ok(!pure.notesText({ notes: [["sparse_samples", "saturated"]] }).includes("undefined"));
  assert.strictEqual(pure.formatterFor("per_s")(2.5), "2.5/s");
  assert.strictEqual(pure.formatterFor("cores")(0.25), "0.25 cores");
});

test("telemetryLoneValuesGetAPoint", () => {
  // A sparse series (an interval of two minutes or more): every value lies between gaps.
  assert.deepStrictEqual(pure.isolatedPoints([null, 2.1, null, null, 2.3, null]), [1, 4]);
  assert.deepStrictEqual(pure.isolatedPoints([1, null, 3, 4, null, 6]), [0, 5], "a run of two draws a line; the edges count");
  assert.deepStrictEqual(pure.isolatedPoints([undefined, 0, undefined]), [1], "a measured zero is a value");
  assert.deepStrictEqual(pure.isolatedPoints([1, 2, 3]), []);
});

test("ratioRangeGrowsBeyondTheCurrentLimit", () => {
  assert.deepStrictEqual(pure.yRange("ratio", 0.4), [0, 1]);
  assert.deepStrictEqual(pure.yRange("ratio", null), [0, 1]);
  const r = pure.yRange("ratio", 2.5);
  assert.ok(r[0] === 0 && r[1] >= 2.5, "saturation against a lowered limit stays inside the plot");
  assert.deepStrictEqual(pure.yRange("per_s", 0), [0, 1]);
  assert.ok(pure.yRange("bytes", 100)[1] > 100);
});

test("telemetryProblemBadgeCountsEventsNotGaps", () => {
  const s = { lines: [
    { key: "dht_results", label: "results", unit: "per_s", values: [5, 5], counts: [300, 300] },
    { key: "dht_udp_read_errors", label: "read errors", unit: "per_s", alert: true, values: [null, 0.5], counts: [0, 30] },
    { key: "dht_udp_write_errors", label: "write errors", unit: "per_s", alert: true, values: [0, 0], counts: [0, 0] },
    { key: "delivery_failing", label: "share of samples in an outage", unit: "ratio", alert: true, values: [0, 0.2] },
    { key: "send_guard_trips", label: "guard trips", unit: "per_s", alert: true, values: [null, null], counts: [null, null] },
  ] };
  assert.deepStrictEqual(pure.alertsOf(s), [{ label: "read errors", total: 30 }, { label: "share of samples in an outage", total: 0.2 }],
    "a line that is not flagged, a zero and a gap raise nothing; a suppressed rate still counts its events");
  assert.strictEqual(pure.alertText(pure.alertsOf(s)), "2 problems in this range: read errors, share of samples in an outage");
  assert.strictEqual(pure.alertText([{ label: "guard trips", total: 1 }]), "1 problem in this range: guard trips");
  assert.strictEqual(pure.alertText([]), "");
  assert.deepStrictEqual(pure.alertsOf({}), []);
  assert.deepStrictEqual(pure.alertsOf({ lines: [{ key: "x", label: "x", alert: true, values: [] }] }), []);
});

test("telemetryMarkersAreSessionStartsAndGaps", () => {
  const s = { notes: [["session_started"], null, ["open", "spans_gap"], ["spans_gap", "session_started"], ["multiple_sessions"]] };
  assert.deepStrictEqual(pure.markerLines(s), [{ index: 0, kind: "session" }, { index: 2, kind: "gap" }, { index: 3, kind: "session" }],
    "a bucket with both shows the session start; other notes draw nothing");
  assert.deepStrictEqual(pure.markerLines({}), []);
  assert.ok(pure.notesText({ notes: [["session_started"]] }).includes("a new session began"));
  assert.ok(pure.summaryText({ resolution: "minute", buckets: ["2026-11-29T10:00:00Z"], notes: [["session_started"]], lines: [] }).includes("[session_started]"),
    "the text table lists the restarts, so a marker is never the only way to find one");
});

const stepSeries = (lines) => ({ lines: Object.entries(lines).map(([key, counts]) => ({ key, label: key, unit: "per_s", counts, values: counts })) });

test("pipelineSumsTheCountsOfEachStepAndWhatLeftTheFlow", () => {
  const by = {
    dht: stepSeries({ dht_results: [500, 500, null] }),
    precheck: stepSeries({ precheck_missing: [100, 50], precheck_unknown_response: [10, null], precheck_failed_hashes: [null, null], precheck_unsent_hashes: [0, 5],
      precheck_existing: [300, 200], precheck_cancelled_hashes: [0, 0], precheck_dropped: [7, null] }),
    retrieval: stepSeries({ leech_started: [90, 60], leech_busy: [20, 0], leech_gate: [null, null], retrieval_succeeded: [40, 30], retrieval_exhausted: [45, 25], retrieval_cancelled: [5, 5] }),
    queue: stepSeries({ enqueue_appended: [60, 5], enqueue_duplicate: [5, 0] }),
    delivery: stepSeries({ send_acked: [null, null], send_quarantined: [null, null] }),
  };
  const steps = pure.pipelineTotals(by), byKey = Object.fromEntries(steps.map((x) => [x.key, x]));
  assert.deepStrictEqual(steps.map((x) => x.key), ["dht", "precheck", "started", "retrieved", "queued", "acked"]);
  assert.strictEqual(byKey.dht.count, 1000, "a gap adds nothing");
  assert.strictEqual(byKey.precheck.count, 165, "missing plus the fail-open admitted: 150 + 10 + 0 + 5");
  assert.deepStrictEqual(byKey.precheck.lost, [{ label: "already stored", count: 500 }, { label: "dropped (buffer full)", count: 7 }], "a zero is left out");
  assert.strictEqual(byKey.started.count, 150);
  assert.deepStrictEqual(byKey.started.lost, [{ label: "dropped: leech limit", count: 20 }], "an unobserved counter is left out");
  assert.strictEqual(byKey.retrieved.count, 70);
  assert.strictEqual(byKey.queued.count, 65);
  assert.strictEqual(byKey.acked.count, null, "nothing observed is not zero");
  assert.deepStrictEqual(byKey.acked.lost, []);
  assert.strictEqual(pure.pipelineTotals({})[0].count, null, "a group that did not load has no count");
  assert.deepStrictEqual(pure.pipelineGroups(), ["dht", "precheck", "retrieval", "queue", "delivery"], "each group is asked for once");
  assert.strictEqual(pure.sumCounts({ counts: [null, 0, null] }), 0, "a measured zero stays zero");
  assert.strictEqual(pure.sumCounts({ counts: [null] }), null);
});

test("pipelineShareIsOfTheStepBefore", () => {
  assert.strictEqual(pure.shareOf(50, 200), 0.25);
  assert.strictEqual(pure.shareOf(300, 200), 1.5, "the steps are not conserved: more than the step before is shown as it is");
  assert.strictEqual(pure.shareOf(0, 200), 0);
  assert.strictEqual(pure.shareOf(null, 200), null);
  assert.strictEqual(pure.shareOf(5, null), null);
  assert.strictEqual(pure.shareOf(5, 0), null, "no division by zero");
});

async function domTests() {
  const hostile = { chart: "x", granularity: "day", period: "2026-11-24", buckets: series.buckets, partial: series.partial,
    previous: "2026-11-23", lines: [{ key: "h", label: "<img src=x onerror=alert(1)>", unit: "records", group: "<script>alert(2)</script>", values: [1, null, 2, 3] }] };
  let env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(hostile) }));
  await tick(); await tick();
  test("untrustedStringsAreTextContent", () => {
    assert.ok(env.card.found[".chart-text"].textContent.includes("<img src=x onerror=alert(1)>"), "the label is shown as text");
    assert.strictEqual(env.plots.length, 1, "one plot was drawn");
    assert.strictEqual(env.plots[0].opts.series[1].label, "<img src=x onerror=alert(1)>");
    const title = env.created.find((e) => e.className === "chart-plot-title");
    assert.strictEqual(title.textContent, "<script>alert(2)</script>", "the group title is text, not markup");
    // no element ever received markup (the fake throws on innerHTML) and none carries a style attribute
    assert.ok(env.created.every((e) => e.attrs.style === undefined));
  });

  env = runDom(() => Promise.resolve({ ok: false, status: 503, json: () => Promise.resolve({}) }));
  await tick(); await tick();
  test("errorStateRendersMessageAndNoPlot", () => {
    const st = env.card.found[".chart-status"];
    assert.strictEqual(st.textContent, "The statistics are temporarily unavailable.");
    assert.ok(st.className.includes("error"));
    assert.strictEqual(env.plots.length, 0);
  });

  // The crawler telemetry chart: 503 (unreadable) and an empty 200 (read,
  // nothing observed) render differently; a stale cached series is labelled.
  const telAttrs = { "data-chart": "dht", "data-query": "telemetry", "data-series-url": "/admin/api/crawlers/00000000-0000-4000-8000-000000000001/series" };
  let urls = [];
  env = runDom((url) => { urls.push(url); return Promise.resolve({ ok: false, status: 503, json: () => Promise.resolve({}) }); }, telAttrs);
  await tick(); await tick();
  test("telemetryUnavailableIsAnErrorNotNoData", () => {
    const st = env.card.found[".chart-status"];
    assert.ok(urls.length === 1 && urls[0].startsWith("/admin/api/crawlers/"), "the telemetry series route was asked: " + urls);
    assert.strictEqual(st.textContent, pure.TELEMETRY_UNAVAILABLE);
    assert.ok(st.className.includes("error"));
    assert.strictEqual(env.plots.length, 0);
    assert.strictEqual(env.card.found[".chart-text"].textContent, "", "no table of empty buckets");
  });
  const telEmpty = { chart: "dht", granularity: "day", resolution: "5min", period: "latest", buckets: series.buckets, partial: series.partial,
    freshness: { fetched_at: "2026-11-29T10:00:00Z", stale: false },
    lines: [{ key: "dht_results", label: "Results", unit: "per_s", group: "DHT", values: [null, null, null, null] }] };
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(telEmpty) }), telAttrs);
  await tick(); await tick();
  test("telemetryEmptySeriesIsNoDataNotAnError", () => {
    const st = env.card.found[".chart-status"];
    assert.strictEqual(st.textContent, pure.NO_DATA);
    assert.ok(!st.className.includes("error"));
    assert.ok(!env.card.found[".chart-asof"].className.includes("stale"));
  });
  const telStale = Object.assign({}, telEmpty, { freshness: { fetched_at: "2026-11-29T10:00:00Z", stale: true },
    lines: [{ key: "dht_results", label: "Results", unit: "per_s", group: "DHT", values: [1, 2, 3, null] }] });
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(telStale) }), telAttrs);
  await tick(); await tick();
  test("telemetryStaleSeriesIsDrawnAndLabelled", () => {
    assert.strictEqual(env.plots.length, 1);
    assert.ok(env.card.found[".chart-asof"].textContent.startsWith("The database could not be read just now: last known data"));
    assert.ok(env.card.found[".chart-asof"].className.includes("stale"));
  });

  // A collapsed group fetches and shows its badge but draws no plot until it is opened; markers and
  // the problem badge come from the series.
  const telMarked = { chart: "dht", granularity: "hour", resolution: "minute", period: "latest", buckets: tel.buckets, partial: [false, false, false],
    notes: [["session_started"], null, ["spans_gap"]],
    lines: [{ key: "dht_results", label: "results", unit: "per_s", group: "results per second", values: [1, 2, 3], counts: [60, 120, 180] },
      { key: "dht_udp_read_errors", label: "read errors", unit: "per_s", group: "events per second", alert: true, values: [0, 1, 0], counts: [0, 60, 0] }] };
  const group = new FakeElement("details");
  group.open = false;
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(telMarked) }), telAttrs,
    { "details.chart-group": group, ".chart-badge": new FakeElement("span"), ".chart-markers": new FakeElement("p") });
  await tick(); await tick();
  test("collapsedGroupShowsItsBadgeAndDrawsNothingUntilOpened", () => {
    assert.strictEqual(env.card.found[".chart-badge"].textContent, "1 problem in this range: read errors");
    assert.strictEqual(env.card.found[".chart-badge"].hidden, false);
    assert.strictEqual(env.plots.length, 0, "no plot is drawn into a closed group, which has no width");
    assert.ok(env.card.found[".chart-text"].textContent.includes("[session_started]"), "the text table is filled");
    group.open = true;
    group.listeners.toggle.forEach((f) => f());
    assert.strictEqual(env.plots.length, 2, "the group is drawn when it is opened");
    const marks = env.card.found[".chart-markers"];
    assert.strictEqual(marks.hidden, false);
    assert.ok(marks.textContent.includes("a session began") && marks.textContent.includes("covered a gap"), marks.textContent);
    assert.ok(marks.children.some((c) => c.className === "marker-swatch dashed"), "the gap key is dashed, the session key solid");
    assert.ok(marks.children.some((c) => c.className === "marker-swatch"));
    assert.ok(typeof env.plots[0].opts.hooks.draw[0] === "function", "markers are drawn over the series");
  });

  // The overview: sparklines behind the headline values (one request per chart group) and the
  // pipeline table with its own range.
  // The harness always has the default statistics card, whose request has no group.
  const noGroup = () => ({ chart: "x", granularity: "day", period: "2026-11-24", buckets: series.buckets, partial: series.partial, lines: [] });
  const seriesFor = (url) => {
    if (!/group=/.test(url)) return noGroup();
    const g = /group=([a-z]+)/.exec(url)[1];
    const lines = { dht: ["dht_results"], retrieval: ["retrieval_succeeded", "saturation"], queue: ["enqueue_appended", "queue_records"] }[g] || [];
    return { chart: g, granularity: "hour", resolution: "minute", period: "latest", buckets: tel.buckets, partial: [false, false, false],
      freshness: { fetched_at: "2026-11-29T10:00:00Z", stale: false },
      lines: lines.map((k) => ({ key: k, label: k, unit: "per_s", group: g, values: [1, null, 3], counts: [60, null, 180] })) };
  };
  const box = new FakeElement("dl"), spark = () => { const e = new FakeElement("span"); return e; };
  box.attrs["data-series-url"] = "/admin/api/crawlers/x/series";
  const mkTile = (key, group) => { const t = new FakeElement("div"); t.attrs["data-tile"] = key; t.attrs["data-group"] = group; t.found[".spark"] = spark(); return t; };
  const tiles = [mkTile("dht_results", "dht"), mkTile("retrieval_succeeded", "retrieval"), mkTile("saturation", "retrieval"), mkTile("enqueue_appended", "queue"), mkTile("unknown_key", "queue")];
  box.foundAll["[data-tile]"] = tiles;
  const note = new FakeElement("p"); note.hidden = true;
  urls = [];
  env = runDom((url) => { urls.push(url); return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(seriesFor(url)) }); }, undefined, undefined,
    { ".stat-tiles": [box], ".spark-note": [note] });
  await tick(); await tick(); await tick();
  test("overviewTilesGetALastHourSparklineEachGroupAskedOnce", () => {
    assert.deepStrictEqual(urls.filter((u) => u.includes("group=")).sort(), [
      "/admin/api/crawlers/x/series?group=dht&range=hour", "/admin/api/crawlers/x/series?group=queue&range=hour", "/admin/api/crawlers/x/series?group=retrieval&range=hour"]);
    const canvases = tiles.map((t) => t.found[".spark"].children[0]);
    assert.deepStrictEqual(canvases.map((c) => !!c), [true, true, true, true, false], "a tile whose line is not in the series gets no sparkline");
    assert.ok(canvases[0].attrs["aria-hidden"] === "true", "decoration, hidden from assistive technology");
    const calls = canvases[0].ctx.log.map((c) => c[0]);
    assert.ok(calls.includes("arc") && !calls.includes("stroke"), "two values around a gap are two dots, never a line through the gap: " + calls);
    assert.strictEqual(note.hidden, false);
  });

  const pipeAll = new FakeElement("section");
  pipeAll.attrs["data-series-url"] = "/admin/api/crawlers/x/series";
  const bar = new FakeElement("div"), body = new FakeElement("div"), status = new FakeElement("p"), asof = new FakeElement("p");
  pipeAll.found = { ".chart-controls": bar, ".pipeline-body": body, ".chart-status": status, ".chart-asof": asof };
  urls = [];
  env = runDom((url) => {
    urls.push(url);
    if (url.includes("range=week")) return Promise.resolve({ ok: false, status: 503, json: () => Promise.resolve({}) });
    if (!/group=/.test(url)) return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(noGroup()) });
    const g = /group=([a-z]+)/.exec(url)[1];
    const counts = { dht: { dht_results: [400, 600] }, precheck: { precheck_missing: [80, 20], precheck_existing: [300, 100] }, retrieval: { leech_started: [40, 10] },
      queue: {}, delivery: {} }[g];
    return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(Object.assign(stepSeries(counts), { freshness: { fetched_at: "2026-11-29T10:00:00Z", stale: false } })) });
  }, undefined, undefined, { "[data-pipeline]": [pipeAll] });
  await tick(); await tick(); await tick();
  test("pipelineTableShowsStepsSharesAndDrops", () => {
    assert.strictEqual(urls.filter((u) => u.includes("range=day")).length, 5, "the five groups, for the default day");
    assert.deepStrictEqual(bar.children.map((b) => b.textContent), ["Hour", "Day", "Week"]);
    assert.deepStrictEqual(bar.children.map((b) => b.attrs["aria-pressed"]), ["false", "true", "false"]);
    const text = body.textContent;
    for (const want of ["DHT results", "1,000", "100.0 %", "Admitted by the precheck", "100", "10.0 %", "already stored 400", "Retrieval started", "50", "50.0 %"]) assert.ok(text.includes(want), want + " in " + text);
    assert.ok(text.includes("–"), "a step without observations is a dash, not 0");
    const wrap = body.children[0], table = wrap.children[0];
    assert.ok(wrap.attrs.role === "region" && wrap.attrs.tabindex === "0" && wrap.attrs["aria-label"], "a named, focusable scroll region");
    assert.strictEqual(table.tag, "table");
    const headers = table.children[1].children[0].children;
    assert.ok(headers.every((h) => h.tag === "th" && h.attrs.scope === "col"), "a real table with column headers");
    assert.ok(table.children[2].children.every((r) => r.children[0].tag === "th" && r.children[0].attrs.scope === "row"), "and row headers");
    assert.strictEqual(status.hidden, true);
    assert.ok(asof.textContent.startsWith("Data read at"));
    // an unreadable range shows the message and no table, never partial numbers
    bar.children[2].listeners.click[0]();
  });
  await tick(); await tick(); await tick();
  test("pipelineUnavailableRangeIsAnErrorWithoutNumbers", () => {
    assert.strictEqual(status.textContent, pure.TELEMETRY_UNAVAILABLE);
    assert.ok(status.className.includes("error"));
    assert.strictEqual(body.children.length, 0);
    assert.deepStrictEqual(bar.children.map((b) => b.attrs["aria-pressed"]), ["false", "false", "true"]);
  });

  // Only the first step is the whole: a step after one that was not observed has no known share.
  const pipeGap = new FakeElement("section"), gapBody = new FakeElement("div");
  pipeGap.attrs["data-series-url"] = "/admin/api/crawlers/x/series";
  pipeGap.found = { ".chart-controls": new FakeElement("div"), ".pipeline-body": gapBody, ".chart-status": new FakeElement("p"), ".chart-asof": new FakeElement("p") };
  env = runDom((url) => {
    if (!/group=/.test(url)) return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(noGroup()) });
    const g = /group=([a-z]+)/.exec(url)[1];
    const counts = { dht: { dht_results: [null, null] }, precheck: { precheck_missing: [80, 20] }, retrieval: { leech_started: [40, 10] }, queue: {}, delivery: {} }[g];
    return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(stepSeries(counts)) });
  }, undefined, undefined, { "[data-pipeline]": [pipeGap] });
  await tick(); await tick(); await tick();
  test("pipelineShareAfterAnUnobservedStepIsADashNotTheWhole", () => {
    const rows = gapBody.children[0].children[0].children[2].children;
    const cell = (r, c) => rows[r].children[c].textContent;
    assert.strictEqual(cell(0, 1), "–", "DHT results were not observed");
    assert.strictEqual(cell(0, 2), "–", "nothing to take a share of");
    assert.strictEqual(cell(1, 1), "100");
    assert.strictEqual(cell(1, 2), "–", "the step before is unknown: not 100 %");
    assert.strictEqual(cell(2, 2), "50.0 %", "a known step keeps its share of the step before");
  });

  // The five groups are cached separately, so they can cover different minutes. A group whose window
  // is not the latest is asked again with an explicit end; shares are never computed across windows.
  const LATE = "2026-11-29T10:04:00Z", OLD = "2026-11-29T10:03:00Z";
  const alignedSeries = (url, o) => {
    const g = /group=([a-z]+)/.exec(url)[1], m = /end=([^&]+)/.exec(url);
    const end = m ? decodeURIComponent(m[1]) : (o.implicitEnd[g] || LATE);
    const counts = { dht: { dht_results: [400, 600] }, precheck: { precheck_missing: [80, 20], precheck_existing: [300, 100] }, retrieval: { leech_started: [40, 10] }, queue: {}, delivery: {} }[g];
    const s = stepSeries(counts);
    return Object.assign(s, { chart: g, resolution: "minute", buckets: minuteWindow(end), freshness: (o.fresh && o.fresh[g]) || { fetched_at: "2026-11-29T10:00:00Z", stale: false } });
  };
  const pipeEnv = async (o, respond) => {
    const sec = new FakeElement("section"), asofEl = new FakeElement("p"), st = new FakeElement("p"), bd = new FakeElement("div"), reqs = [];
    sec.attrs["data-series-url"] = "/admin/api/crawlers/x/series";
    sec.found = { ".chart-controls": new FakeElement("div"), ".pipeline-body": bd, ".chart-status": st, ".chart-asof": asofEl };
    runDom((url) => {
      if (!/group=/.test(url)) return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(noGroup()) });
      reqs.push(url);
      const r = respond ? respond(url, o) : null;
      return Promise.resolve(r || { ok: true, status: 200, json: () => Promise.resolve(alignedSeries(url, o)) });
    }, undefined, undefined, { "[data-pipeline]": [sec] });
    for (let i = 0; i < 8; i++) await tick();
    return { reqs, body: bd, status: st, asof: asofEl };
  };

  let pe = await pipeEnv({ implicitEnd: { precheck: OLD } });
  test("pipelineAsksAMismatchingGroupAgainWithTheCommonEnd", () => {
    const day = pe.reqs.filter((u) => u.includes("range=day"));
    assert.strictEqual(day.filter((u) => !u.includes("end=")).length, 5, "the first request of every group has an implicit end");
    assert.deepStrictEqual(day.filter((u) => u.includes("end=")), ["/admin/api/crawlers/x/series?group=precheck&range=day&end=2026-11-29T10%3A04%3A00Z"],
      "only the group that covers the older window, with the end of the latest window");
    assert.strictEqual(pe.status.hidden, true);
    assert.ok(pe.body.textContent.includes("Admitted by the precheck") && pe.body.textContent.includes("10.0 %"), "the table is drawn from the aligned windows: " + pe.body.textContent);
  });

  pe = await pipeEnv({ implicitEnd: {} });
  test("pipelineWithAlignedWindowsAsksOnlyOnce", () => {
    assert.strictEqual(pe.reqs.length, 5);
    assert.ok(pe.reqs.every((u) => !u.includes("end=")));
    assert.ok(pe.body.textContent.includes("DHT results"));
  });

  const misMsg = "The steps cover different periods; try again.";
  const expectNoShares = (e, why) => {
    assert.strictEqual(e.status.textContent, misMsg, why);
    assert.ok(e.status.className.includes("error") && e.status.hidden === false, "an error the status role announces");
    assert.strictEqual(e.body.children.length, 0, "no table and no share");
    assert.strictEqual(e.asof.textContent, "");
    assert.strictEqual(e.asof.hidden, true);
  };
  pe = await pipeEnv({ implicitEnd: { precheck: OLD } }, (url, o) => {
    if (!url.includes("end=")) return null;
    const stuck = alignedSeries(url.replace(/&end=[^&]+/, ""), { implicitEnd: { precheck: OLD } }); // the answer ignores the end
    return { ok: true, status: 200, json: () => Promise.resolve(stuck) };
  });
  test("pipelineWindowsThatStayMismatchedShowNoTable", () => {
    assert.ok(pe.reqs.some((u) => u.includes("end=")), "it did ask again");
    expectNoShares(pe, "still different after the second request");
  });

  pe = await pipeEnv({ implicitEnd: { retrieval: OLD } }, (url) => (url.includes("end=") ? { ok: false, status: 503, json: () => Promise.resolve({}) } : null));
  test("pipelineFailedRefetchShowsNoTable", () => expectNoShares(pe, "a failed second request"));

  // Freshness is the oldest read time of all steps, and stale as soon as one is.
  pe = await pipeEnv({ implicitEnd: {}, fresh: {
    dht: { fetched_at: "2026-11-29T10:03:30Z", stale: false },
    precheck: { fetched_at: "2026-11-29T09:58:00Z", stale: true },
    retrieval: { fetched_at: "2026-11-29T10:01:00Z", stale: false },
    queue: { fetched_at: "2026-11-29T10:02:00Z", stale: false },
    delivery: { fetched_at: "2026-11-29T10:03:00Z", stale: false } } });
  test("pipelineCaptionIsTheOldestReadAndStaleIfAnyStepIs", () => {
    assert.ok(pe.asof.textContent.includes("2026-11-29 09:58:00 UTC"), pe.asof.textContent);
    assert.ok(pe.asof.textContent.startsWith("The database could not be read just now"), pe.asof.textContent);
    assert.ok(pe.asof.className.split(" ").includes("stale") && pe.asof.hidden === false);
    assert.ok(pe.body.children.length > 0, "the table is drawn (last known data is shown, labelled)");
  });
  pe = await pipeEnv({ implicitEnd: {}, fresh: {
    dht: { fetched_at: "2026-11-29T10:03:30Z", stale: false },
    precheck: { fetched_at: "2026-11-29T10:01:00Z", stale: false } } });
  test("pipelineCaptionOfFreshStepsIsTheOldestReadAndNotStale", () => {
    assert.strictEqual(pe.asof.textContent, "Data read at 2026-11-29 10:00:00 UTC.", "the default read time of the other steps is the oldest");
    assert.ok(!pe.asof.className.includes("stale"));
  });

  // The error of a failed reload stays when the group is closed and opened: the toggle redraws only
  // a series that is still the current answer.
  let calls = 0;
  const retryGroup = new FakeElement("details");
  retryGroup.open = true;
  env = runDom(() => { calls++; return Promise.resolve(calls === 1 ? { ok: true, status: 200, json: () => Promise.resolve(telMarked) } : { ok: false, status: 503, json: () => Promise.resolve({}) }); }, telAttrs,
    { "details.chart-group": retryGroup, ".chart-badge": new FakeElement("span"), ".chart-markers": new FakeElement("p") });
  await tick(); await tick();
  env.card.found[".chart-controls"].children[0].listeners.click[0](); // a range button: the reload fails
  await tick(); await tick();
  test("anErrorAfterAFailedReloadSurvivesClosingAndOpeningTheGroup", () => {
    const st = env.card.found[".chart-status"], drawn = env.plots.length;
    assert.strictEqual(st.textContent, pure.TELEMETRY_UNAVAILABLE);
    retryGroup.open = false; retryGroup.listeners.toggle.forEach((f) => f());
    retryGroup.open = true; retryGroup.listeners.toggle.forEach((f) => f());
    assert.strictEqual(env.plots.length, drawn, "the previous series is not drawn again");
    assert.strictEqual(st.textContent, pure.TELEMETRY_UNAVAILABLE, "the error is still shown");
  });

  // Last known data under the tiles says so, with its fetch time, like a chart does.
  const staleBox = new FakeElement("dl"), staleTile = new FakeElement("div"), staleNote = new FakeElement("p");
  staleBox.attrs["data-series-url"] = "/admin/api/crawlers/x/series";
  staleTile.attrs["data-tile"] = "dht_results"; staleTile.attrs["data-group"] = "dht"; staleTile.found[".spark"] = new FakeElement("span");
  staleBox.foundAll["[data-tile]"] = [staleTile];
  staleNote.textContent = "The line under a value is the last hour."; staleNote.hidden = true;
  env = runDom((url) => {
    if (!/group=/.test(url)) return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(noGroup()) });
    const s = seriesFor(url);
    s.freshness = { fetched_at: "2026-11-29T10:00:00Z", stale: true };
    return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(s) });
  }, undefined, undefined, { ".stat-tiles": [staleBox], ".spark-note": [staleNote] });
  await tick(); await tick(); await tick();
  test("staleSparklinesSayTheyAreLastKnownData", () => {
    assert.ok(staleTile.found[".spark"].children[0], "the line is still drawn");
    assert.strictEqual(staleNote.hidden, false);
    assert.ok(staleNote.textContent.startsWith("The line under a value is the last hour."), staleNote.textContent);
    assert.ok(staleNote.textContent.includes("last known data, read at 2026-11-29 10:00:00 UTC"), staleNote.textContent);
  });

  // A late failure of an old request must not evict the newer entry of the same URL.
  {
    const realNow = Date.now, held = [];
    let clock = realNow(), groupCalls = 0, reloaded = 0;
    Date.now = () => clock;
    try {
      const sec = new FakeElement("section"), ctl = new FakeElement("div");
      sec.attrs["data-series-url"] = "/admin/api/crawlers/x/series";
      sec.found = { ".chart-controls": ctl, ".pipeline-body": new FakeElement("div"), ".chart-status": new FakeElement("p"), ".chart-asof": new FakeElement("p") };
      runDom((url) => {
        if (!/group=/.test(url)) return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(noGroup()) });
        groupCalls++;
        if (groupCalls <= 5) return new Promise((resolve, reject) => held.push(reject)); // the first load stalls
        return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(stepSeries({})) });
      }, undefined, undefined, { "[data-pipeline]": [sec] });
      await tick();
      clock += 31000; // past the 30 s a request is shared
      ctl.children[1].listeners.click[0](); // Day again: a new request per group replaces each entry
      await tick(); await tick();
      reloaded = groupCalls;
      held.forEach((reject) => reject(new Error("late")));
      await tick(); await tick();
      ctl.children[1].listeners.click[0](); // Day once more: answered from the newer entries
      await tick(); await tick();
    } finally {
      Date.now = realNow;
    }
    test("aLateFailureOfAnOldRequestKeepsTheNewerEntry", () => {
      assert.strictEqual(reloaded, 10, "the stalled load and the reload asked once per group");
      assert.strictEqual(groupCalls, 10, "no new request: the newer entries were not evicted");
    });
  }

  // Last known data says so in the heading of its group, which a collapsed group would otherwise hide.
  const staleBadge = new FakeElement("span"), staleBadgeGroup = new FakeElement("details");
  staleBadgeGroup.open = false;
  const telMarkedStale = Object.assign({}, telMarked, { freshness: { fetched_at: "2026-11-29T10:00:00Z", stale: true } });
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(telMarkedStale) }), telAttrs,
    { "details.chart-group": staleBadgeGroup, ".chart-badge": staleBadge, ".chart-markers": new FakeElement("p") });
  await tick(); await tick();
  test("lastKnownDataSaysSoInTheHeadingOfACollapsedGroup", () => {
    assert.strictEqual(staleBadge.textContent, "1 problem in this range: read errors (last known data)");
    assert.strictEqual(staleBadge.hidden, false);
  });
  const staleQuiet = new FakeElement("span");
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(telStale) }), telAttrs,
    { "details.chart-group": staleBadgeGroup, ".chart-badge": staleQuiet, ".chart-markers": new FakeElement("p") });
  await tick(); await tick();
  test("staleDataWithoutProblemsStillSaysItIsLastKnownData", () => {
    assert.strictEqual(staleQuiet.textContent, "Last known data");
    assert.strictEqual(staleQuiet.hidden, false);
  });

  // A card with nothing to draw does not explain vertical lines it does not draw.
  const emptyMarks = new FakeElement("p"), emptyGroup = new FakeElement("details");
  emptyGroup.open = true;
  const telNoValues = Object.assign({}, telMarked, { lines: [{ key: "dht_results", label: "results", unit: "per_s", group: "results per second", values: [null, null, null], counts: [60, 120, 180] }] });
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(telNoValues) }), telAttrs,
    { "details.chart-group": emptyGroup, ".chart-badge": new FakeElement("span"), ".chart-markers": emptyMarks });
  await tick(); await tick();
  test("aCardWithNothingToDrawShowsNoMarkerKey", () => {
    assert.strictEqual(env.card.found[".chart-status"].textContent, pure.NO_DATA);
    assert.strictEqual(emptyMarks.hidden, true);
  });

  // A group that cannot be read says so in its heading, also while it is collapsed; "no data for that
  // period" is not a problem.
  const quietGroup = new FakeElement("details"), quietBadge = new FakeElement("span");
  quietGroup.open = false;
  env = runDom(() => Promise.resolve({ ok: false, status: 503, json: () => Promise.resolve({}) }), telAttrs,
    { "details.chart-group": quietGroup, ".chart-badge": quietBadge, ".chart-markers": new FakeElement("p") });
  await tick(); await tick();
  test("aGroupThatCannotBeReadSaysSoInItsHeadingWhileCollapsed", () => {
    assert.strictEqual(quietBadge.textContent, "Data unavailable");
    assert.strictEqual(quietBadge.hidden, false);
  });
  const noDataBadge = new FakeElement("span");
  env = runDom(() => Promise.resolve({ ok: false, status: 404, json: () => Promise.resolve({}) }), telAttrs,
    { "details.chart-group": quietGroup, ".chart-badge": noDataBadge, ".chart-markers": new FakeElement("p") });
  await tick(); await tick();
  test("noDataForAPeriodRaisesNoBadge", () => {
    assert.strictEqual(noDataBadge.hidden, true);
  });

  // The statistics dashboard keeps its plot height; the denser plots are the crawler page's.
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(series) }));
  await tick(); await tick();
  const dashHeight = env.plots.length ? env.plots[0].opts.height : null;
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(telMarked) }), telAttrs);
  await tick(); await tick();
  test("denserPlotsAreTheCrawlerPagesNotTheDashboards", () => {
    assert.strictEqual(dashHeight, 220);
    assert.strictEqual(env.plots[0].opts.height, 180);
  });

  env = runDom(() => Promise.reject(new Error("network")));
  await tick(); await tick();
  test("networkFailureIsShownNotThrown", () => {
    assert.strictEqual(env.card.found[".chart-status"].textContent, "Could not reach the server.");
  });

  const empty = { chart: "x", granularity: "day", period: "2026-11-24", buckets: series.buckets, partial: series.partial,
    lines: [{ key: "h", label: "H", unit: "records", group: "G", values: [null, null, null, null] }] };
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(empty) }));
  await tick(); await tick();
  test("emptySeriesShowsNoDataAndNoPlot", () => {
    assert.strictEqual(env.card.found[".chart-status"].textContent, pure.NO_DATA);
    assert.strictEqual(env.plots.length, 0);
    assert.ok(env.card.found[".chart-text"].textContent.startsWith("period\tH"), "the text table is still there");
  });

  env = runDom(() => Promise.resolve({ ok: false, status: 404, json: () => Promise.resolve({}) }));
  await tick(); await tick();
  test("outOfRangePeriodShowsNoData", () => {
    assert.strictEqual(env.card.found[".chart-status"].textContent, pure.NO_DATA);
  });

  const fresh = { chart: "throughput", granularity: "day", period: "2026-11-24", buckets: series.buckets, partial: series.partial,
    freshness: { fetched_at: "2026-11-25T10:00:00Z", stale: true }, notes: [null, ["approximate_counts"], null, null],
    lines: [{ key: "received", label: "Received", unit: "records", group: "Records", values: [1, 2, 3, 4] },
      { key: "enqueued", label: "Enqueued", unit: "records", group: "Records", values: [1, 2, 3, 4] },
      { key: "settled", label: "Settled", unit: "records", group: "Records", values: [1, 1, 1, 1] }] };
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(fresh) }));
  await tick(); await tick();
  test("chartDrawsUTCGroupedBarsWithDefaultsCaptionsAndNotes", () => {
    assert.strictEqual(env.plots.length, 1);
    const o = env.plots[0].opts;
    assert.strictEqual(typeof o.tzDate, "function", "uPlot is given a UTC clock");
    assert.strictEqual(o.tzDate(0).tz, "Etc/UTC");
    assert.deepStrictEqual(o.series.slice(1).map((x) => x.show), [false, true, true], "received hidden, enqueued and settled visible");
    assert.ok(o.series.slice(1).every((x) => typeof x.paths === "function"), "throughput series are drawn as bars");
    assert.strictEqual(env.plots[0].data[0][0], (Date.parse(series.buckets[0]) / 1000 + Date.parse("2026-11-24T01:00:00Z") / 1000) / 2, "x values are bucket centres");
    assert.ok(env.card.found[".chart-asof"].textContent.startsWith("The database could not be read just now"));
    assert.ok(env.card.found[".chart-asof"].className.includes("stale"));
    assert.ok(env.card.found[".chart-notes"].textContent.includes("estimates in 1 bucket."));
  });

  const outcomes = { chart: "outcomes", granularity: "day", period: "2026-11-24", buckets: series.buckets, partial: series.partial,
    lines: [{ key: "stored_new", label: "Stored", unit: "records", group: "Records", stack: true, values: [5, 6, 7, 8] },
      { key: "duplicate", label: "Duplicate", unit: "records", group: "Records", stack: true, values: [1, 2, 3, 4] },
      { key: "rejected", label: "Rejected", unit: "records", group: "Records", stack: true, values: [10, 20, 30, 40] }] };
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(outcomes) }));
  await tick(); await tick();
  test("stackedChartLegendShowsOwnValuesAndRestacksWhenALineIsHidden", () => {
    assert.strictEqual(env.plots.length, 1);
    const p = env.plots[0], o = p.opts;
    assert.deepStrictEqual(p.data[3], [16, 28, 40, 52], "drawn at the cumulative height");
    assert.strictEqual(o.series[3].value(p.u, 16, 3, 0), "10", "but the legend shows the line's own value");
    // hide "Duplicate" in the legend: uPlot updates the series state, then calls the hook
    p.u.series[2].show = false;
    o.hooks.setSeries.forEach((h) => h(p.u, 2, { show: false }));
    assert.deepStrictEqual(p.u.data[3], [15, 26, 37, 48], "Rejected now sits directly on Stored");
    assert.strictEqual(o.series[3].value(p.u, 15, 3, 0), "10");
    p.u.series[2].show = true;
    o.hooks.setSeries.forEach((h) => h(p.u, 2, { show: true }));
    assert.deepStrictEqual(p.u.data[3], [16, 28, 40, 52], "showing it again restores the stack");
  });

  test("focusChangeOnAStackedChartRestacksNothing", () => {
    const p = env.plots[0], o = p.opts, calls = p.u.setDataCalls, data = p.u.data;
    // hovering a legend entry focuses its series: uPlot calls the same hook with {focus}
    o.hooks.setSeries.forEach((h) => h(p.u, 3, { focus: true }));
    o.hooks.setSeries.forEach((h) => h(p.u, null, { focus: false }));
    assert.strictEqual(p.u.setDataCalls, calls, "no setData on a focus change");
    assert.strictEqual(p.u.data, data);
  });

  const storage = { chart: "storage", granularity: "month", period: "2026-11", buckets: series.buckets, partial: series.partial,
    lines: [{ key: "torrents_table", label: "Torrents table", unit: "bytes", group: "Size", stack: true, values: [100, 100, 100, 100] },
      { key: "blobs_table", label: "File lists table", unit: "bytes", group: "Size", stack: true, values: [20, 20, 20, 20] },
      { key: "indexes", label: "Indexes", unit: "bytes", group: "Size", stack: true, values: [3, 3, 3, 3] },
      { key: "other", label: "Other", unit: "bytes", group: "Size", stack: true, values: [1, 1, 1, 1] }] };
  env = runDom(() => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(storage) }));
  await tick(); await tick();
  test("stackedAreaBandsFollowTheVisibleLines", () => {
    const p = env.plots[0], o = p.opts, toggle = (si, show) => { p.u.series[si].show = show; o.hooks.setSeries.forEach((h) => h(p.u, si, { show })); };
    const pairs = () => p.u.bands.map((b) => b.series);
    assert.deepStrictEqual(pairs(), [[2, 1], [3, 2], [4, 3]], "each area is filled down to the one below");
    toggle(2, false); // hide an intermediate area
    assert.deepStrictEqual(pairs(), [[3, 1], [4, 3]], "the area above a hidden one is filled down to the next visible one");
    assert.deepStrictEqual(p.u.data[3], [103, 103, 103, 103]);
    toggle(1, false); // and the bottom one
    assert.deepStrictEqual(pairs(), [[4, 3]], "the lowest visible area fills to zero");
    assert.deepStrictEqual(p.u.data[3], [3, 3, 3, 3]);
    toggle(1, true); toggle(2, true);
    assert.deepStrictEqual(pairs(), [[2, 1], [3, 2], [4, 3]], "showing them again restores every band");
    assert.ok(p.u.bands.every((b, i) => b.fill === o.bands[i].fill), "each band keeps the fill of its upper area");
  });
}

domTests().then(() => {
  if (failed) { console.log(failed + " test(s) failed"); process.exit(1); }
  console.log("all front-end self-tests passed");
});
