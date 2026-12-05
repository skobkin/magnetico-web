/* Charts of the administrator section: first-party vanilla JS over the vendored
   uPlot. It draws what /admin/api/series returns and nothing else: no HTML string
   injection (every dynamic string goes through textContent), styles only through
   the CSSOM, one fetch call site, same origin. The pure functions at the top are
   also exercised by internal/web/ui/jstest (run with Node, see docs/testing.md). */
(function (root) {
  "use strict";

  // ---- pure logic -------------------------------------------------------------

  var NO_DATA = "No data for this period.";
  // TELEMETRY_UNAVAILABLE: the telemetry series route answered 503, which is
  // never an empty chart (an empty series is a read without observations).
  var TELEMETRY_UNAVAILABLE = "The crawler telemetry cannot be read just now.";

  // hasData: at least one value is present (a gap is null, a measured zero is 0).
  function hasData(series) {
    var lines = (series && series.lines) || [];
    for (var i = 0; i < lines.length; i++) {
      var v = lines[i].values || [];
      for (var j = 0; j < v.length; j++) if (v[j] !== null && v[j] !== undefined) return true;
    }
    return false;
  }

  // bucketSeconds converts RFC 3339 bucket starts to unix seconds.
  function bucketSeconds(series) {
    return (series.buckets || []).map(function (b) { return Math.floor(Date.parse(b) / 1000); });
  }

  // groupsOf splits the lines into plots, in order of first appearance.
  function groupsOf(series) {
    var order = [], by = {};
    (series.lines || []).forEach(function (l) {
      var g = l.group || l.unit || "";
      if (!by[g]) { by[g] = []; order.push(g); }
      by[g].push(l);
    });
    return order.map(function (g) { return { title: g, lines: by[g] }; });
  }

  // isShown: shown[i] is false only for a line hidden in the legend.
  function isShown(shown, i) { return !shown || shown[i] !== false; }

  // plotData builds uPlot's column data for one group. Gaps stay null (uPlot
  // draws a break); stacked lines are cumulative sums over the visible stacked
  // lines before them and stay null where their own value is missing. A line
  // hidden in the legend (shown[i] === false) adds nothing to the lines above
  // it, so they close the gap instead of floating over it.
  function plotData(xs, lines, shown) {
    var cols = [xs], running = new Array(xs.length).fill(0);
    lines.forEach(function (l, li) {
      var col = new Array(xs.length), visible = isShown(shown, li);
      for (var i = 0; i < xs.length; i++) {
        var v = l.values ? l.values[i] : null;
        if (v === null || v === undefined) { col[i] = null; continue; }
        if (!l.stack) col[i] = v;
        else if (visible) { running[i] += v; col[i] = running[i]; } else col[i] = running[i] + v;
      }
      cols.push(col);
    });
    return cols;
  }

  // legendValue is the text of one line's legend entry at bucket idx: the
  // line's own value, never the cumulative height a stacked line is drawn at.
  function legendValue(line, fmt, idx) {
    var v = idx === null || idx === undefined || !line.values ? null : line.values[idx];
    return v === null || v === undefined ? "–" : fmt(v);
  }

  // isolatedPoints: the indexes of the values whose neighbours are both missing.
  // No line is drawn through a lone value between two gaps (gaps are never
  // spanned), so these get a point even where points are hidden: a sparse
  // telemetry series (an interval of two minutes or more) is all lone values.
  function isolatedPoints(ys) {
    var out = [], missing = function (v) { return v === null || v === undefined; };
    for (var i = 0; i < ys.length; i++) {
      if (!missing(ys[i]) && (i === 0 || missing(ys[i - 1])) && (i === ys.length - 1 || missing(ys[i + 1]))) out.push(i);
    }
    return out;
  }

  // yRange: the y range of a plot, from 0. A ratio spans at least 0 to 100 %
  // and grows when a value exceeds it (saturation and queue fill are measured
  // against the current limit, so older buckets can be above it).
  function yRange(unit, max) {
    if (unit === "ratio") return [0, max > 1 ? max * 1.08 : 1];
    return [0, max > 0 ? max * 1.08 : 1];
  }

  // summaryText is the plain-text rendering of a series (the no-JavaScript table):
  // tab-separated, one row per bucket, "–" for a gap, "(partial)" for a partial bucket.
  // A telemetry line adds the bucket's count in parentheses (also where its rate is
  // suppressed) or a gauge's range in brackets.
  function summaryText(series) {
    var rows = [["period"].concat((series.lines || []).map(function (l) { return l.label; })).join("\t")];
    var open = series.resolution ? " (open)" : " (partial)";
    (series.buckets || []).forEach(function (b, i) {
      var label = bucketLabel(series, b) + (series.partial && series.partial[i] ? open : "");
      var ns = series.notes && series.notes[i];
      if (ns && ns.length) label += " [" + ns.join(", ") + "]";
      var cells = (series.lines || []).map(function (l) {
        var v = l.values ? l.values[i] : null;
        var cell = v === null || v === undefined ? "–" : fmtNumber(v);
        var c = l.counts ? l.counts[i] : null;
        if (c !== null && c !== undefined && l.unit !== "count") cell += " (" + fmtNumber(c) + ")";
        var lo = l.min ? l.min[i] : null, hi = l.max ? l.max[i] : null;
        if (lo !== null && lo !== undefined && hi !== null && hi !== undefined) cell += " [" + fmtNumber(lo) + "–" + fmtNumber(hi) + "]";
        return cell;
      });
      rows.push([label].concat(cells).join("\t"));
    });
    return rows.join("\n") + "\n";
  }

  function periodLabel(gran, iso) {
    var s = String(iso).replace("T", " ").replace(/:00Z$/, "").replace("Z", "");
    if (gran === "day") return s.slice(0, 16);
    return s.slice(0, gran === "year" ? 7 : 10);
  }

  // bucketLabel names one bucket: to the minute for a telemetry series (its
  // resolution is minutes or hours), by period otherwise.
  function bucketLabel(series, iso) {
    if (series.resolution) return String(iso).replace("T", " ").replace("Z", "").slice(0, 16);
    return periodLabel(series.granularity, iso);
  }

  function fmtNumber(v) {
    if (Math.abs(v) >= 1000) return Math.round(v).toLocaleString("en-US");
    return String(Math.round(v * 1000) / 1000);
  }

  function fmtBytes(v) {
    var units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"], i = 0;
    while (Math.abs(v) >= 1024 && i < units.length - 1) { v /= 1024; i++; }
    return (i === 0 ? String(Math.round(v)) : v.toFixed(1)) + " " + units[i];
  }

  function formatterFor(unit) {
    if (unit === "bytes") return fmtBytes;
    if (unit === "ratio") return function (v) { return (v * 100).toFixed(0) + " %"; };
    if (unit === "ms") return function (v) { return fmtNumber(v) + " ms"; };
    if (unit === "per_s") return function (v) { return fmtNumber(v) + "/s"; };
    if (unit === "ms_per_s") return function (v) { return fmtNumber(v) + " ms/s"; };
    if (unit === "s") return function (v) { return fmtNumber(v) + " s"; };
    if (unit === "cores") return function (v) { return fmtNumber(v) + " cores"; };
    return fmtNumber;
  }

  // problemMessage maps a failed answer to text that carries no server detail;
  // telemetry is true for a crawler telemetry chart.
  function problemMessage(status, telemetry) {
    if (status === 404) return NO_DATA;
    if (status === 401 || status === 403) return "You are not signed in as an administrator.";
    if (status === 503) return telemetry ? TELEMETRY_UNAVAILABLE : "The statistics are temporarily unavailable.";
    if (status === 400) return "That period or chart is not valid.";
    return "Could not load the data (HTTP " + status + ").";
  }

  // ---- bars, defaults, notes, freshness (pure) ----------------------------------

  // KIND_OF says how a chart draws its lines: the throughput chart as grouped bars
  // (one bar per series in every bucket), the outcome chart's mutually exclusive
  // settlements as stacked bars, everything else as lines.
  var GROUPED_CHARTS = { throughput: true };

  // visibleByDefault: the throughput chart opens with the series that show a
  // backlog growing (enqueued against settled); received and acknowledged are one
  // click away in the legend. Every other line is visible.
  function visibleByDefault(chart, key) {
    if (chart === "throughput") return key === "enqueued" || key === "settled";
    return true;
  }

  // lineKind: "grouped", "stacked" or "line" for one line of a series.
  function lineKind(series, line) {
    if (series && GROUPED_CHARTS[series.chart] && !line.stack) return "grouped";
    if (line.stack && series && series.chart === "outcomes") return "stacked";
    return line.stack ? "area" : "line";
  }

  // bucketEnds: the end (unix seconds, exclusive) of every bucket, in UTC.
  var RESOLUTION_SECONDS = { minute: 60, "5min": 300, hour: 3600 };
  function bucketEnds(series) {
    return (series.buckets || []).map(function (b) {
      var d = new Date(Date.parse(b));
      if (series.resolution) return Math.floor(d.getTime() / 1000) + (RESOLUTION_SECONDS[series.resolution] || 60);
      if (series.granularity === "day") d.setUTCHours(d.getUTCHours() + 1);
      else if (series.granularity === "month") d.setUTCDate(d.getUTCDate() + 1);
      else d.setUTCMonth(d.getUTCMonth() + 1);
      return Math.floor(d.getTime() / 1000);
    });
  }

  // barCentres: the x values of a bar plot, so that the cursor snaps to the bar
  // it is over rather than to the nearest bucket start.
  function barCentres(xs, ends) {
    return xs.map(function (x, i) { return Math.floor((x + ends[i]) / 2); });
  }

  // groupedSlot: horizontal position and width (same unit as left/right) of bar
  // `index` of `count` inside a bucket [left, right); 10 % margin on each side.
  function groupedSlot(left, right, count, index) {
    var span = right - left, inner = span * 0.8, slot = inner / Math.max(count, 1);
    return [left + span * 0.1 + slot * index, slot * 0.9];
  }

  // stackedSlot: one bar over the middle 80 % of the bucket.
  function stackedSlot(left, right) {
    var span = right - left;
    return [left + span * 0.1, span * 0.8];
  }

  // stackBases: for each stacked line, the cumulative total below it in every
  // bucket (a missing value, or a line hidden in the legend, adds nothing; a
  // missing value leaves its own bar missing).
  function stackBases(lines, n, shown) {
    var running = new Array(n).fill(0), out = {};
    lines.forEach(function (l, li) {
      if (!l.stack) return;
      var base = new Array(n), visible = isShown(shown, li);
      for (var i = 0; i < n; i++) {
        base[i] = running[i];
        var v = l.values ? l.values[i] : null;
        if (visible && v !== null && v !== undefined) running[i] += v;
      }
      out[li] = base;
    });
    return out;
  }

  // stackBands: the uPlot bands of a group's stacked areas. Each visible stacked
  // area is filled down to the nearest visible stacked line below it, never to
  // a hidden one, so the bands always describe the stack that is drawn rather
  // than relying on how uPlot treats a band against a hidden series. The lowest
  // visible area gets no band and fills to zero.
  function stackBands(lines, kinds, shown, fillOf) {
    var out = [], below = -1;
    lines.forEach(function (l, i) {
      if (!l.stack || !isShown(shown, i)) return;
      if (kinds[i] === "area" && below >= 0) out.push({ series: [i + 1, below + 1], fill: fillOf(i) });
      below = i;
    });
    return out;
  }

  // sameShown: whether two visibility states are equal. uPlot also calls the
  // setSeries hook when only the focused series changes (with cursor focus
  // enabled), which must not restack anything.
  function sameShown(a, b) {
    if (a.length !== b.length) return false;
    for (var i = 0; i < a.length; i++) if (isShown(a, i) !== isShown(b, i)) return false;
    return true;
  }

  var NOTE_TEXT = {
    approximate_counts: "queue or quarantine row counts are estimates in",
    incomplete_breakdown: "the storage breakdown is incomplete (a measure was unavailable), so no stack is drawn, in",
    reconciliation_mismatch: "the storage categories did not add up to the total in",
    reconciliation_not_evaluated: "the storage categories could not be checked against the total (a measure was unavailable) in",
    // crawler telemetry (crawler-telemetry-v1 §8.3)
    open: "the newest bucket can still receive reports:",
    spans_gap: "a stored report covered a gap (its counts are in its receipt bucket only) in",
    multiple_sessions: "reports of several sessions (restarts, or several processes with one credential) arrived, so rates and gauges are not shown, in",
    sparse_samples: "fewer gauge samples than expected were taken in",
    saturated: "a sum reached its upper bound in",
    session_started: "a new session began (a crawler restart) in"
  };

  // notesText: one sentence per kind of note, with the number of buckets it
  // concerns; "" when no bucket carries a note. Unknown codes are ignored.
  function notesText(series) {
    var counts = {}, order = [];
    (series.notes || []).forEach(function (ns) {
      (ns || []).forEach(function (n) {
        if (!NOTE_TEXT[n]) return;
        if (!counts[n]) { counts[n] = 0; order.push(n); }
        counts[n]++;
      });
    });
    return order.map(function (n) {
      return "Note: " + NOTE_TEXT[n] + " " + counts[n] + (counts[n] === 1 ? " bucket." : " buckets.");
    }).join(" ");
  }

  // alertsOf: the lines flagged as problems (line.alert) that are not zero anywhere in
  // the range, as {label, total}. A rate line counts events (its per-bucket counts, which
  // are present also where the rate itself is suppressed); a gauge line is a problem
  // when it is above zero in any bucket. A gap is not a problem, and not zero either.
  function alertsOf(series) {
    var out = [];
    (series && series.lines || []).forEach(function (l) {
      if (!l.alert) return;
      var src = l.counts || l.values || [], total = 0;
      for (var i = 0; i < src.length; i++) if (src[i] !== null && src[i] !== undefined && src[i] > 0) total += src[i];
      if (total > 0) out.push({ label: l.label, total: total });
    });
    return out;
  }

  // alertText: the text of a group's problem badge; "" when there is no problem.
  function alertText(alerts) {
    if (!alerts || !alerts.length) return "";
    return alerts.length + (alerts.length === 1 ? " problem" : " problems") + " in this range: " +
      alerts.map(function (a) { return a.label; }).join(", ");
  }

  // markerLines: the buckets that carry a vertical marker, as {index, kind}: a session
  // start (kind "session", drawn solid) or a report that covered a gap (kind "gap",
  // dashed). A bucket with both shows the session start.
  function markerLines(series) {
    var out = [];
    (series && series.notes || []).forEach(function (ns, i) {
      ns = ns || [];
      if (ns.indexOf("session_started") >= 0) out.push({ index: i, kind: "session" });
      else if (ns.indexOf("spans_gap") >= 0) out.push({ index: i, kind: "gap" });
    });
    return out;
  }

  // PIPELINE: the steps a hash goes through, from the DHT to the acknowledgement. A step's
  // count is the sum of the counts of its keys in the series of its chart group; "lost" are
  // the counters of what left the flow on the way to the step. The steps are not strictly
  // conserved (the page says so): only the precheck's own counts add up exactly.
  var PIPELINE = [
    { key: "dht", label: "DHT results", group: "dht", keys: ["dht_results"], lost: [] },
    { key: "precheck", label: "Admitted by the precheck", group: "precheck",
      keys: ["precheck_missing", "precheck_unknown_response", "precheck_failed_hashes", "precheck_unsent_hashes"],
      lost: [["precheck_existing", "already stored"], ["precheck_cancelled_hashes", "cancelled"], ["precheck_dropped", "dropped (buffer full)"]] },
    { key: "started", label: "Retrieval started", group: "retrieval", keys: ["leech_started"],
      lost: [["leech_busy", "dropped: leech limit"], ["leech_gate", "dropped: queue full"]] },
    { key: "retrieved", label: "Metadata retrieved", group: "retrieval", keys: ["retrieval_succeeded"],
      lost: [["retrieval_exhausted", "every peer failed"], ["retrieval_cancelled", "cancelled"]] },
    { key: "queued", label: "Appended to the queue", group: "queue", keys: ["enqueue_appended"],
      lost: [["enqueue_duplicate", "duplicate"], ["enqueue_invalid", "invalid"], ["enqueue_too_large", "too large"], ["enqueue_errors", "errors"],
        ["dropped_queue_full", "dropped: queue full"], ["dropped_shutdown", "dropped: shutdown"]] },
    { key: "acked", label: "Acknowledged by the server", group: "delivery", keys: ["send_acked"], lost: [["send_quarantined", "quarantined"]] }
  ];

  // pipelineGroups: the chart groups the pipeline needs, each once, in order.
  function pipelineGroups() {
    var out = [];
    PIPELINE.forEach(function (st) { if (out.indexOf(st.group) < 0) out.push(st.group); });
    return out;
  }

  // sumCounts: the total of a line's per-bucket event counts; null when no bucket has one
  // (a gap is not zero).
  function sumCounts(line) {
    var total = null;
    (line && line.counts || []).forEach(function (c) { if (c !== null && c !== undefined) total = (total || 0) + c; });
    return total;
  }

  // pipelineTotals: one entry per step, {key, label, count, lost: [{label, count}]}, from the
  // series of the groups (byGroup[group]). A step with no observation has count null; a loss
  // counter that is zero or unobserved is left out.
  function pipelineTotals(byGroup) {
    return PIPELINE.map(function (st) {
      var totals = {};
      ((byGroup[st.group] || {}).lines || []).forEach(function (l) { totals[l.key] = sumCounts(l); });
      var count = null;
      st.keys.forEach(function (k) { if (totals[k] !== null && totals[k] !== undefined) count = (count || 0) + totals[k]; });
      var lost = [];
      st.lost.forEach(function (x) { if (totals[x[0]]) lost.push({ label: x[1], count: totals[x[0]] }); });
      return { key: st.key, label: st.label, count: count, lost: lost };
    });
  }

  // shareOf: a step's count as a fraction of the step before; null when either is unknown or
  // the step before is zero.
  function shareOf(count, before) {
    if (count === null || count === undefined || before === null || before === undefined || before <= 0) return null;
    return count / before;
  }

  // seriesWindow: a comparable key of the bucket range a series covers (first bucket, last bucket,
  // number of buckets); null when the series has no buckets (nothing to compare).
  function seriesWindow(series) {
    var b = series && series.buckets;
    if (!b || !b.length) return null;
    return b[0] + "|" + b[b.length - 1] + "|" + b.length;
  }

  // windowEnd: the explicit `end` that makes the telemetry route answer with exactly this series'
  // buckets: the server reads (end - n * step, end], so the end is the last bucket's start plus
  // one resolution step, as RFC 3339 UTC. "" when it cannot be derived (no buckets, no resolution).
  function windowEnd(series) {
    var b = series && series.buckets, step = series && RESOLUTION_SECONDS[series.resolution];
    if (!b || !b.length || !step) return "";
    var ms = Date.parse(b[b.length - 1]);
    if (isNaN(ms)) return "";
    return new Date(ms + step * 1000).toISOString().replace(".000Z", "Z");
  }

  // commonWindow: the window the series are aligned to, the latest one (the greatest last bucket):
  // {key, end, index}, or null when no series has a window. A series without buckets is neither
  // compared nor chosen.
  function commonWindow(list) {
    var best = null, bestMs = -Infinity;
    (list || []).forEach(function (s, i) {
      var k = seriesWindow(s);
      if (k === null) return;
      var ms = Date.parse(s.buckets[s.buckets.length - 1]);
      if (ms > bestMs) { bestMs = ms; best = { key: k, end: windowEnd(s), index: i }; }
    });
    return best;
  }

  // windowsAligned: every series that has a window has the same one.
  function windowsAligned(list) {
    var key = null, ok = true;
    (list || []).forEach(function (s) {
      var k = seriesWindow(s);
      if (k === null) return;
      if (key === null) key = k; else if (k !== key) ok = false;
    });
    return ok;
  }

  // freshnessCaption says when the data was read and, if the refresh failed, that
  // it is the last known state. The time is the server's, in UTC.
  function freshnessCaption(f) {
    if (!f || !f.fetched_at) return { text: "", stale: false };
    var t = String(f.fetched_at).replace("T", " ").replace(/Z$/, "").slice(0, 19) + " UTC";
    if (f.stale) return { text: "The database could not be read just now: last known data, read at " + t + ".", stale: true };
    return { text: "Data read at " + t + ".", stale: false };
  }

  // combinedFreshness: one caption for several series read at different times: the OLDEST read
  // time, and stale as soon as any of them is stale. An entry without a read time adds none.
  function combinedFreshness(list) {
    var oldest = "", oldestMs = Infinity, stale = false;
    (list || []).forEach(function (f) {
      if (!f) return;
      if (f.stale) stale = true;
      var ms = f.fetched_at ? Date.parse(f.fetched_at) : NaN;
      if (!isNaN(ms) && ms < oldestMs) { oldestMs = ms; oldest = f.fetched_at; }
    });
    return freshnessCaption({ fetched_at: oldest, stale: stale });
  }

  // seriesURL builds the request of a chart card: the statistics dashboard
  // (chart, g, period) or a crawler's telemetry (group, range, end).
  function seriesURL(base, query, chart, gran, period) {
    if (query === "telemetry") {
      return base + "?group=" + encodeURIComponent(chart) + "&range=" + encodeURIComponent(gran) + (period ? "&end=" + encodeURIComponent(period) : "");
    }
    return "/admin/api/series?chart=" + encodeURIComponent(chart) + "&g=" + encodeURIComponent(gran) + (period ? "&period=" + encodeURIComponent(period) : "");
  }

  // utcTzDate gives uPlot a clock that is UTC whatever the browser's time zone is.
  function utcTzDate(uplot) {
    return function (ts) { return uplot.tzDate(new Date(ts * 1e3), "Etc/UTC"); };
  }

  var api = { hasData: hasData, bucketSeconds: bucketSeconds, groupsOf: groupsOf, plotData: plotData, legendValue: legendValue,
    summaryText: summaryText, formatterFor: formatterFor, visibleByDefault: visibleByDefault, lineKind: lineKind, bucketEnds: bucketEnds,
    barCentres: barCentres, groupedSlot: groupedSlot, stackedSlot: stackedSlot, stackBases: stackBases, stackBands: stackBands, sameShown: sameShown, notesText: notesText, alertsOf: alertsOf, alertText: alertText, markerLines: markerLines,
    PIPELINE: PIPELINE, pipelineGroups: pipelineGroups, pipelineTotals: pipelineTotals, shareOf: shareOf, sumCounts: sumCounts,
    seriesWindow: seriesWindow, windowEnd: windowEnd, commonWindow: commonWindow, windowsAligned: windowsAligned, combinedFreshness: combinedFreshness,
    freshnessCaption: freshnessCaption, utcTzDate: utcTzDate, periodLabel: periodLabel, bucketLabel: bucketLabel, problemMessage: problemMessage, fmtBytes: fmtBytes,
    seriesURL: seriesURL, isolatedPoints: isolatedPoints, yRange: yRange, NO_DATA: NO_DATA, TELEMETRY_UNAVAILABLE: TELEMETRY_UNAVAILABLE };
  // ---- confirmations ------------------------------------------------------------
  // A change that asks to be confirmed is a link to its confirmation page; with
  // this script the same form opens in a dialog of the page instead.

  // openConfirm opens the dialog of a clicked confirmation link. It leaves the
  // click alone (the link is followed) when it cannot: a modified click, or a
  // browser without dialog.showModal. A dialog that asks for a number keeps the
  // browser's focus on that field; any other starts on Cancel, so that Enter on
  // the link and Enter again changes nothing.
  function openConfirm(ev, page) {
    if (ev.defaultPrevented || ev.button || ev.ctrlKey || ev.metaKey || ev.shiftKey || ev.altKey) return false;
    var a = ev.target && ev.target.closest ? ev.target.closest("a[data-confirm]") : null;
    var dlg = a && page.getElementById(a.getAttribute("data-confirm"));
    if (!dlg || typeof dlg.showModal !== "function") return false;
    ev.preventDefault();
    dlg.showModal();
    var cancel = !dlg.querySelector('input[type="number"]') && dlg.querySelector("[data-cancel]");
    if (cancel) cancel.focus();
    return true;
  }

  // closeConfirm closes the dialog whose cancel link was clicked. Outside a
  // dialog the link is followed.
  function closeConfirm(ev) {
    var c = ev.target && ev.target.closest ? ev.target.closest("[data-cancel]") : null;
    var dlg = c && c.closest("dialog");
    if (!dlg) return false;
    ev.preventDefault();
    dlg.close();
    return true;
  }

  api.openConfirm = openConfirm;
  api.closeConfirm = closeConfirm;

  if (typeof module === "object" && module && module.exports) { module.exports = api; }
  if (typeof document === "undefined" || !document.querySelectorAll) return;

  // ---- DOM ----------------------------------------------------------------------

  var doc = document, GRANS = [["day", "Day"], ["month", "Month"], ["year", "Year"]];
  var RANGES = [["hour", "Hour"], ["day", "Day"], ["week", "Week"], ["month", "Month"], ["year", "Year"]];

  function el(tag, cls, text) {
    var e = doc.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function cssVar(name, fallback) {
    var v = getComputedStyle(doc.documentElement).getPropertyValue(name).trim();
    return v || fallback;
  }

  function rgba(hex, a) {
    var m = /^#([0-9a-f]{6})$/i.exec(hex);
    if (!m) return hex;
    var n = parseInt(m[1], 16);
    return "rgba(" + (n >> 16) + "," + ((n >> 8) & 255) + "," + (n & 255) + "," + a + ")";
  }

  function palette() {
    var out = [];
    for (var i = 1; i <= 6; i++) out.push(cssVar("--chart-" + i, "#4c9fd6"));
    return out;
  }

  function Card(node) {
    this.node = node;
    this.chart = node.getAttribute("data-chart");
    this.query = node.getAttribute("data-query") || "";
    this.base = node.getAttribute("data-series-url") || "";
    this.gran = "day";
    this.period = "";
    this.series = null;
    this.failed = false;
    this.plots = [];
    this.status = node.querySelector(".chart-status");
    this.holder = node.querySelector(".chart-plots");
    this.text = node.querySelector(".chart-text");
    this.asof = node.querySelector(".chart-asof");
    this.notes = node.querySelector(".chart-notes");
    this.badge = node.querySelector(".chart-badge");
    this.markers = node.querySelector(".chart-markers");
    this.details = node.querySelector("details.chart-group");
    this.token = 0;
    this.buildControls();
  }

  Card.prototype.buildControls = function () {
    var self = this, bar = this.node.querySelector(".chart-controls");
    if (!bar) return;
    this.buttons = {};
    (this.query === "telemetry" ? RANGES : GRANS).forEach(function (g) {
      var b = el("button", "btn small ghost", g[1]);
      b.type = "button";
      b.addEventListener("click", function () { self.gran = g[0]; self.period = ""; self.load(); });
      self.buttons[g[0]] = b;
      bar.appendChild(b);
    });
    this.prev = el("button", "btn small ghost", "‹ Earlier");
    this.next = el("button", "btn small ghost", "Later ›");
    this.prev.type = this.next.type = "button";
    this.prev.addEventListener("click", function () { if (self.series && self.series.previous) { self.period = self.series.previous; self.load(); } });
    this.next.addEventListener("click", function () { if (self.series && self.series.next) { self.period = self.series.next; self.load(); } });
    this.label = el("span", "chart-period", "");
    bar.appendChild(this.prev);
    bar.appendChild(this.label);
    bar.appendChild(this.next);
  };

  Card.prototype.setStatus = function (text, isError) {
    this.status.textContent = text;
    this.status.className = "chart-status" + (isError ? " error" : "");
    this.status.hidden = !text;
  };

  Card.prototype.destroy = function () {
    this.plots.forEach(function (p) { p.destroy(); });
    this.plots = [];
    while (this.holder.firstChild) this.holder.removeChild(this.holder.firstChild);
  };

  // getJSON is the only request of this file: a same-origin GET of JSON. A refusal rejects with
  // an error that carries the HTTP status; a network failure rejects without one.
  function getJSON(url) {
    return fetch(url, { credentials: "same-origin", headers: { Accept: "application/json" } }).then(function (resp) {
      if (!resp.ok) { var e = new Error("http"); e.status = resp.status; throw e; }
      return resp.json();
    });
  }

  function failureStatus(err) { return err && err.status ? err.status : 0; }

  Card.prototype.load = function () {
    var self = this, token = ++this.token;
    var url = seriesURL(this.base, this.query, this.chart, this.gran, this.period);
    this.setStatus("Loading…", false);
    getJSON(url).then(function (data) {
      if (data && token === self.token) self.render(data);
    }).catch(function (err) {
      if (token === self.token) self.fail(failureStatus(err));
    });
  };

  // showMeta states when the data was read, that it is the last known state after a
  // failed refresh, and which buckets carry a note: cached data never reads as current.
  Card.prototype.showMeta = function (series) {
    var f = freshnessCaption(series.freshness), n = notesText(series);
    if (this.asof) {
      this.asof.textContent = f.text;
      this.asof.className = "chart-asof" + (f.stale ? " stale" : "");
      this.asof.hidden = !f.text;
    }
    if (this.notes) {
      this.notes.textContent = n;
      this.notes.hidden = !n;
    }
    var badge = alertText(alertsOf(series));
    // the caption below sits in the body of the group: a collapsed group says it in its heading
    if (f.stale) badge = badge ? badge + " (last known data)" : "Last known data";
    this.showBadge(badge);
    this.showMarkerKey(markerLines(series));
  };

  // showBadge: the group's problem badge in its summary, visible also while the group is collapsed.
  Card.prototype.showBadge = function (text) {
    if (!this.badge) return;
    this.badge.textContent = text;
    this.badge.hidden = !text;
  };

  // showMarkerKey explains the vertical lines that are drawn: only the kinds that occur.
  Card.prototype.showMarkerKey = function (lines) {
    if (!this.markers) return;
    var kinds = { session: false, gap: false };
    lines.forEach(function (m) { kinds[m.kind] = true; });
    while (this.markers.firstChild) this.markers.removeChild(this.markers.firstChild);
    var items = [];
    if (kinds.session) items.push(["", "a session began (a crawler restart)"]);
    if (kinds.gap) items.push(["dashed", "a stored report covered a gap"]);
    this.markers.hidden = !items.length;
    if (!items.length) return;
    var self = this;
    self.markers.appendChild(el("span", "", "Vertical lines: "));
    items.forEach(function (it, i) {
      var sw = el("span", "marker-swatch" + (it[0] ? " " + it[0] : ""));
      sw.setAttribute("aria-hidden", "true");
      self.markers.appendChild(sw);
      self.markers.appendChild(el("span", "", it[1] + (i < items.length - 1 ? "; " : ".")));
    });
  };

  // isClosed: a collapsed group has no width to draw in; its plots are drawn when it opens.
  Card.prototype.isClosed = function () { return !!this.details && !this.details.open; };

  // redraw draws the last series again (a group opened, a theme change, a resize). Not while the
  // group is collapsed, and not after a failed load: its error stays instead of the previous series.
  Card.prototype.redraw = function () {
    if (this.series && !this.failed && !this.isClosed()) this.render(this.series);
  };

  Card.prototype.fail = function (status) {
    this.failed = true;
    this.destroy();
    this.text.textContent = "";
    if (this.asof) { this.asof.textContent = ""; this.asof.hidden = true; }
    if (this.notes) { this.notes.textContent = ""; this.notes.hidden = true; }
    // the message below sits in the body of the group; a collapsed group must not look like "no problems"
    this.showBadge(status === 404 ? "" : "Data unavailable");
    this.showMarkerKey([]);
    var msg = status === 0 ? "Could not reach the server." : problemMessage(status, this.query === "telemetry");
    this.setStatus(msg, status !== 404);
  };

  Card.prototype.render = function (series) {
    this.series = series;
    this.failed = false;
    this.destroy();
    this.text.textContent = summaryText(series);
    this.showMeta(series);
    if (this.buttons) {
      var self = this;
      Object.keys(this.buttons).forEach(function (g) { self.buttons[g].setAttribute("aria-pressed", g === series.granularity ? "true" : "false"); });
      this.prev.disabled = !series.previous;
      this.next.disabled = !series.next;
      this.label.textContent = series.period;
    }
    if (!hasData(series)) { this.showMarkerKey([]); this.setStatus(NO_DATA, false); return; }
    this.setStatus("", false);
    if (this.isClosed()) return;
    var xs = bucketSeconds(series), colors = palette(), self2 = this, idx = 0;
    groupsOf(series).forEach(function (g) {
      var box = el("div", "chart-plot"), title = el("h4", "chart-plot-title", g.title), canvas = el("div", "chart-canvas");
      // A named group: the drawn chart has no text of its own, its legend (with the values) is
      // read as part of the group the title names.
      title.id = "chart-plot-" + self2.chart + "-" + idx;
      box.setAttribute("role", "group");
      box.setAttribute("aria-labelledby", title.id);
      box.appendChild(title);
      box.appendChild(canvas);
      self2.holder.appendChild(box);
      self2.plots.push(self2.draw(canvas, series, xs, g, colors, idx));
      idx += g.lines.length;
    });
  };

  // barPaths returns a uPlot paths function that draws one series as bars over its
  // bucket: grouped (slot `index` of `count` in the bucket) or stacked (from the
  // base below to its cumulative value). A missing value draws nothing. basesOf
  // returns the current bases, which change when a line is hidden in the legend.
  function barPaths(kind, starts, ends, count, index, basesOf) {
    return function (u, seriesIdx) {
      var ys = u.data[seriesIdx], path = new root.Path2D(), zero = u.valToPos(0, "y", true);
      var bases = basesOf ? basesOf() : null;
      for (var i = 0; i < starts.length; i++) {
        var v = ys[i];
        if (v === null || v === undefined) continue;
        var left = u.valToPos(starts[i], "x", true), right = u.valToPos(ends[i], "x", true);
        var slot = kind === "stacked" ? stackedSlot(left, right) : groupedSlot(left, right, count, index);
        var top = u.valToPos(v, "y", true), bottom = bases ? u.valToPos(bases[i], "y", true) : zero;
        path.rect(slot[0], Math.min(top, bottom), Math.max(slot[1], 1), Math.abs(bottom - top));
      }
      return { stroke: path, fill: path };
    };
  }

  Card.prototype.draw = function (canvas, series, xs, group, colors, offset) {
    var unit = group.lines[0].unit, fmt = formatterFor(unit), text = cssVar("--chart-text", "#adbfc5"), grid = cssVar("--chart-grid", "#2b393f");
    var shade = cssVar("--chart-partial", "rgba(128,128,128,0.15)"), partial = series.partial || [];
    var markerColor = cssVar("--chart-marker", text), marks = markerLines(series);
    var ends = bucketEnds(series), starts = xs;
    var kinds = group.lines.map(function (l) { return lineKind(series, l); });
    var barred = kinds.some(function (k) { return k === "grouped" || k === "stacked"; });
    var plotXs = barred ? barCentres(xs, ends) : xs;
    var shown = group.lines.map(function (l) { return visibleByDefault(series.chart, l.key); });
    var stacked = group.lines.some(function (l) { return l.stack; });
    var bases = stackBases(group.lines, xs.length, shown);
    var groupedCount = kinds.filter(function (k) { return k === "grouped"; }).length, groupedIndex = 0;
    var uSeries = [barred ? { value: function (u, v, si, i) { return i === null || i === undefined ? "–" : bucketLabel(series, series.buckets[i]) + (partial[i] ? " (partial)" : ""); } } : {}];
    var colorOf = function (i) { return colors[(offset + i) % colors.length]; };
    var areaFill = function (i) { return rgba(colorOf(i), 0.35); };
    var areas = kinds.some(function (k) { return k === "area"; });
    group.lines.forEach(function (l, i) {
      var c = colorOf(i), kind = kinds[i];
      var o = { label: l.label, stroke: c, width: 2, show: shown[i], spanGaps: false,
        // the legend shows the line's own value, also for a stacked line drawn at the cumulative height
        value: function (u, v, si, idx) { return legendValue(l, fmt, idx); } };
      if (kind === "grouped") {
        o.fill = rgba(c, 0.75); o.width = 1; o.points = { show: false };
        o.paths = barPaths("grouped", starts, ends, groupedCount, groupedIndex++, null);
      } else if (kind === "stacked") {
        o.fill = rgba(c, 0.75); o.width = 1; o.points = { show: false };
        o.paths = barPaths("stacked", starts, ends, 1, 0, function () { return bases[i]; });
      } else {
        o.fill = kind === "area" ? areaFill(i) : undefined;
        o.points = { show: xs.length <= 40, filter: function (u, si, show) {
          if (show) return null;
          var idx = isolatedPoints(u.data[si] || []);
          return idx.length ? idx : null;
        } };
      }
      uSeries.push(o);
    });
    var bands = stackBands(group.lines, kinds, shown, areaFill);
    var width = Math.max(canvas.clientWidth || 320, 280);
    var xRange = [xs[0], ends[ends.length - 1]];
    var opts = {
      width: width, height: this.query === "telemetry" ? 180 : 220,
      // the clock of every axis, tick and legend is UTC, whatever the browser's zone is
      tzDate: root.uPlot && root.uPlot.tzDate ? utcTzDate(root.uPlot) : undefined,
      scales: { x: { time: true, range: function () { return xRange; } },
        y: { range: function (u, min, max) { return yRange(unit, max); } } },
      axes: [
        { stroke: text, grid: { stroke: grid, width: 1 }, ticks: { stroke: grid } },
        { stroke: text, grid: { stroke: grid, width: 1 }, ticks: { stroke: grid }, size: 70, values: function (u, vals) { return vals.map(function (v) { return fmt(v); }); } }
      ],
      series: uSeries, bands: bands, legend: { live: true },
      hooks: { setSeries: [function (u) {
        // a stacked line hidden or shown in the legend: restack the visible lines
        // and refill the areas between them. A focus change leaves the visibility
        // as it was and redraws nothing.
        if (!stacked) return;
        var next = group.lines.map(function (l, i) { return !!(u.series[i + 1] && u.series[i + 1].show); });
        if (sameShown(next, shown)) return;
        shown = next;
        bases = stackBases(group.lines, xs.length, shown);
        if (areas) {
          u.delBand(null);
          stackBands(group.lines, kinds, shown, areaFill).forEach(function (b) { u.addBand(b); });
        }
        u.setData(plotData(plotXs, group.lines, shown));
      }], drawClear: [function (u) {
        var ctx = u.ctx;
        ctx.save();
        ctx.fillStyle = shade;
        partial.forEach(function (isPartial, i) {
          if (!isPartial) return;
          var left = u.valToPos(starts[i], "x", true), right = u.valToPos(ends[i], "x", true);
          ctx.fillRect(left, u.bbox.top, right - left, u.bbox.height);
        });
        ctx.restore();
      }], draw: [function (u) {
        // vertical markers over the series: solid for a session start, dashed for a gap
        if (!marks.length) return;
        var ctx = u.ctx, px = root.devicePixelRatio || 1;
        ctx.save();
        ctx.strokeStyle = markerColor;
        ctx.lineWidth = 1.5 * px;
        marks.forEach(function (m) {
          var x = Math.round(u.valToPos(starts[m.index], "x", true));
          ctx.setLineDash(m.kind === "gap" ? [5 * px, 4 * px] : []);
          ctx.beginPath();
          ctx.moveTo(x, u.bbox.top);
          ctx.lineTo(x, u.bbox.top + u.bbox.height);
          ctx.stroke();
        });
        ctx.restore();
      }] }
    };
    return new root.uPlot(opts, plotData(plotXs, group.lines, shown), canvas);
  };

  // ---- overview: sparklines and the pipeline ------------------------------------

  // seriesOnce asks for a series once per half minute (the server caches it for a minute): the
  // sparklines (the last hour) and the pipeline's Hour range share their requests, and choosing a
  // range again within that time asks nothing. A failure is not kept, and only by its own entry.
  var memo = {};
  function seriesOnce(url) {
    var m = memo[url], now = Date.now();
    if (m && now - m.at < 30000) return m.p;
    var p = getJSON(url);
    memo[url] = { at: now, p: p };
    p.catch(function () { if (memo[url] && memo[url].p === p) delete memo[url]; });
    return p;
  }

  function first(sel) {
    var n = doc.querySelectorAll(sel);
    return n && n.length ? n[0] : null;
  }

  var sparks = [];

  // drawSpark draws a line of values in a small canvas: from zero up to the largest value, a
  // break at every gap, a dot for a value between two gaps. It is decoration; the value is text.
  function drawSpark(sp) {
    var c = sp.canvas, ctx = c.getContext && c.getContext("2d");
    if (!ctx) return;
    var px = root.devicePixelRatio || 1, w = Math.max(c.clientWidth || 120, 40), h = 28, pad = 3;
    c.width = Math.round(w * px);
    c.height = Math.round(h * px);
    var vs = sp.values, n = vs.length, max = 0, i;
    for (i = 0; i < n; i++) if (vs[i] !== null && vs[i] !== undefined && vs[i] > max) max = vs[i];
    var X = function (k) { return (n > 1 ? pad + k * (w - 2 * pad) / (n - 1) : w / 2) * px; };
    var Y = function (v) { return (h - pad - (max > 0 ? v / max : 0) * (h - 2 * pad)) * px; };
    ctx.clearRect(0, 0, c.width, c.height);
    ctx.strokeStyle = ctx.fillStyle = cssVar("--chart-1", "#4c9fd6");
    ctx.lineWidth = 1.5 * px;
    ctx.lineJoin = "round";
    var run = [];
    var flush = function () {
      if (run.length === 1) { ctx.beginPath(); ctx.arc(X(run[0]), Y(vs[run[0]]), 1.6 * px, 0, 6.2832); ctx.fill(); }
      else if (run.length > 1) {
        ctx.beginPath();
        run.forEach(function (k, j) { if (j === 0) ctx.moveTo(X(k), Y(vs[k])); else ctx.lineTo(X(k), Y(vs[k])); });
        ctx.stroke();
      }
      run = [];
    };
    for (i = 0; i < n; i++) { if (vs[i] === null || vs[i] === undefined) flush(); else run.push(i); }
    flush();
  }

  // startTiles adds the last hour behind every headline value: one request per chart group.
  function startTiles() {
    var box = first(".stat-tiles");
    if (!box) return;
    var base = box.getAttribute("data-series-url") || "", byGroup = {}, order = [];
    var note = first(".spark-note"), noteText = note ? note.textContent : "", stale = [];
    var tiles = box.querySelectorAll("[data-tile]");
    for (var i = 0; i < tiles.length; i++) {
      var g = tiles[i].getAttribute("data-group");
      if (!byGroup[g]) { byGroup[g] = []; order.push(g); }
      byGroup[g].push(tiles[i]);
    }
    order.forEach(function (g) {
      seriesOnce(seriesURL(base, "telemetry", g, "hour", "")).then(function (series) {
        // last known data is drawn but says so, with its fetch time, like a chart does
        var caption = freshnessCaption(series.freshness);
        if (note && caption.stale && stale.indexOf(caption.text) < 0) {
          stale.push(caption.text);
          note.textContent = noteText + " " + stale.join(" ");
        }
        byGroup[g].forEach(function (tile) {
          var key = tile.getAttribute("data-tile"), line = null, holder = tile.querySelector(".spark");
          (series.lines || []).forEach(function (l) { if (l.key === key) line = l; });
          if (!line || !holder || !hasData({ lines: [line] })) return;
          var canvas = el("canvas", "");
          canvas.setAttribute("aria-hidden", "true");
          holder.appendChild(canvas);
          var sp = { canvas: canvas, values: (line.values || []).slice() };
          sparks.push(sp);
          drawSpark(sp);
          if (note) note.hidden = false;
        });
      }).catch(function () { /* decoration: the value is already on the page */ });
    });
  }

  function td(tag, text, cls) { return el(tag, cls || "", text); }

  // renderPipeline fills the table of the pipeline: step, count, share of the step before (with a
  // bar that only repeats it) and what was dropped on the way. No count is shown as zero when
  // nothing was observed.
  function renderPipeline(body, rangeLabel, byGroup) {
    while (body.firstChild) body.removeChild(body.firstChild);
    var steps = pipelineTotals(byGroup);
    var table = el("table", "pipeline-table"), cap = el("caption", "", "Hashes through the pipeline, " + rangeLabel);
    var head = el("thead"), hr = el("tr");
    ["Step", "Count", "Of the step before", "Dropped on the way here"].forEach(function (t) {
      var th = td("th", t); th.setAttribute("scope", "col"); hr.appendChild(th);
    });
    head.appendChild(hr);
    var tbody = el("tbody"), before = null;
    steps.forEach(function (st, i) {
      var tr = el("tr"), name = td("th", st.label);
      name.setAttribute("scope", "row");
      tr.appendChild(name);
      tr.appendChild(td("td", st.count === null ? "–" : fmtNumber(st.count), "num"));
      var share = tr.appendChild(el("td")), box = el("div", "pipeline-share"), f = shareOf(st.count, before);
      if (i === 0 && st.count !== null) f = 1; // the first step is the whole; after an unobserved step the share is unknown
      if (f !== null) {
        var bar = el("span", "pipeline-bar"), fill = el("span");
        fill.style.width = Math.min(100, Math.round(f * 1000) / 10) + "%";
        bar.appendChild(fill);
        bar.setAttribute("aria-hidden", "true");
        box.appendChild(bar);
      }
      box.appendChild(el("span", "", f === null ? "–" : (f * 100).toFixed(1) + " %"));
      share.appendChild(box);
      tr.appendChild(td("td", st.lost.length ? st.lost.map(function (x) { return x.label + " " + fmtNumber(x.count); }).join("; ") : "–"));
      tbody.appendChild(tr);
      before = st.count;
    });
    table.appendChild(cap); table.appendChild(head); table.appendChild(tbody);
    // On a narrow screen the table scrolls inside its own region (never the page); the region is
    // named and focusable, so the keyboard can scroll it.
    var wrap = el("div", "table-wrap");
    wrap.setAttribute("role", "region");
    wrap.setAttribute("aria-label", "Hashes through the pipeline");
    wrap.setAttribute("tabindex", "0");
    wrap.appendChild(table);
    body.appendChild(wrap);
  }

  // A share across steps is only meaningful over one period: steps that cover different periods
  // are never shown.
  var MISALIGNED = "The steps cover different periods; try again.";
  function misaligned() { var e = new Error("misaligned"); e.misaligned = true; return e; }

  var PIPELINE_RANGES = [["hour", "Hour", "last hour"], ["day", "Day", "last day"], ["week", "Week", "last week"]];

  function startPipeline() {
    var sec = first("[data-pipeline]");
    if (!sec) return;
    var base = sec.getAttribute("data-series-url") || "", bar = sec.querySelector(".chart-controls"),
      status = sec.querySelector(".chart-status"), body = sec.querySelector(".pipeline-body"), asof = sec.querySelector(".chart-asof");
    var token = 0, buttons = {};
    var say = function (text, isError) { status.textContent = text; status.className = "chart-status" + (isError ? " error" : ""); status.hidden = !text; };
    var load = function (range) {
      var t = ++token, groups = pipelineGroups();
      PIPELINE_RANGES.forEach(function (r) { buttons[r[0]].setAttribute("aria-pressed", r[0] === range[0] ? "true" : "false"); });
      say("Loading…", false);
      Promise.all(groups.map(function (g) { return seriesOnce(seriesURL(base, "telemetry", g, range[0], "")); })).then(function (list) {
        // The groups are cached separately (server and here), so they can cover different buckets.
        // The steps are compared with each other: ask again, with an explicit end, only the groups
        // whose window is not the latest one.
        var common = commonWindow(list), redo = [];
        if (!common) return list;
        list.forEach(function (s, i) { var k = seriesWindow(s); if (k !== null && k !== common.key) redo.push(i); });
        if (!redo.length) return list;
        if (!common.end) throw misaligned();
        return Promise.all(redo.map(function (i) { return seriesOnce(seriesURL(base, "telemetry", groups[i], range[0], common.end)); })).then(function (fixed) {
          var out = list.slice();
          redo.forEach(function (i, j) { out[i] = fixed[j]; });
          return out;
        }, function () { throw misaligned(); }); // no aligned answer, whatever the reason: no table
      }).then(function (list) {
        if (t !== token) return;
        if (!windowsAligned(list)) throw misaligned();
        var by = {};
        groups.forEach(function (g, i) { by[g] = list[i]; });
        var caption = combinedFreshness(list.map(function (s) { return s.freshness; }));
        renderPipeline(body, range[2], by);
        if (asof) { asof.textContent = caption.text; asof.className = "chart-asof" + (caption.stale ? " stale" : ""); asof.hidden = !caption.text; }
        say("", false);
      }).catch(function (err) {
        if (t !== token) return;
        while (body.firstChild) body.removeChild(body.firstChild);
        if (asof) { asof.textContent = ""; asof.hidden = true; }
        if (err && err.misaligned) {
          // forget these answers, or "try again" would be served the same mismatch from the memo
          groups.forEach(function (g) { delete memo[seriesURL(base, "telemetry", g, range[0], "")]; });
          say(MISALIGNED, true);
          return;
        }
        var st = failureStatus(err);
        say(st === 0 ? "Could not reach the server." : problemMessage(st, true), st !== 404);
      });
    };
    PIPELINE_RANGES.forEach(function (r) {
      var b = el("button", "btn small ghost", r[1]);
      b.type = "button";
      b.addEventListener("click", function () { load(r); });
      buttons[r[0]] = b;
      if (bar) bar.appendChild(b);
    });
    load(PIPELINE_RANGES[1]);
  }

  doc.addEventListener("click", function (ev) { if (!openConfirm(ev, doc)) closeConfirm(ev); });

  var cards = [];
  function start() {
    startTiles();
    startPipeline();
    var nodes = doc.querySelectorAll("[data-chart]");
    for (var i = 0; i < nodes.length; i++) cards.push(new Card(nodes[i]));
    cards.forEach(function (c) {
      // a group that is opened again is drawn at its real width
      if (c.details) c.details.addEventListener("toggle", function () { c.redraw(); });
      c.load();
    });
  }
  function retheme() {
    cards.forEach(function (c) { c.redraw(); });
    sparks.forEach(drawSpark);
  }

  if (doc.readyState === "loading") doc.addEventListener("DOMContentLoaded", start); else start();
  if (root.matchMedia) {
    var mq = root.matchMedia("(prefers-color-scheme: light)");
    if (mq.addEventListener) mq.addEventListener("change", retheme);
  }
  if (root.MutationObserver) new root.MutationObserver(retheme).observe(doc.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
  var resizeTimer = 0;
  root.addEventListener("resize", function () { root.clearTimeout(resizeTimer); resizeTimer = root.setTimeout(retheme, 200); });
})(typeof window !== "undefined" ? window : this);
