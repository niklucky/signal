// Signal UI behaviour. No inline scripts: the CSP only allows 'self'.
(function () {
  "use strict";

  // --- confirm before destructive form submits -----------------------------
  document.addEventListener("submit", function (e) {
    var msg = e.target.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) e.preventDefault();
  });

  // --- repeatable form rows (headers, assertions) ---------------------------
  document.addEventListener("click", function (e) {
    var add = e.target.closest("[data-add]");
    if (add) {
      var name = add.getAttribute("data-add");
      var tpl = document.getElementById("tpl-" + name);
      var box = document.getElementById(name);
      if (tpl && box) {
        var node = tpl.content.firstElementChild.cloneNode(true);
        box.appendChild(node);
        syncAssertion(node);
        var first = node.querySelector("input, select");
        if (first) first.focus();
      }
      return;
    }
    var rm = e.target.closest("[data-remove]");
    if (rm) rm.closest(".row").remove();
  });

  // --- assertion rows: only offer operators valid for the source ------------
  var labels = {
    eq: "equals", neq: "not equals", lt: "<", lte: "≤", gt: ">", gte: "≥", "in": "in",
    contains: "contains", not_contains: "not contains", matches: "matches regex",
    exists: "exists", not_exists: "not exists", valid: "is valid", not_blank: "is not blank"
  };
  var paths = {
    http: { header: "Header name", json: "JSON path, e.g. data.items.#" },
    browser: {
      selector: "CSS selector, e.g. #checkout",
      js_errors: "only matching (regex, optional)",
      console_errors: "only matching (regex, optional)",
      failed_requests: "only URLs matching (regex, optional)"
    }
  };
  var needsPath = {};
  var noValue = { exists: true, not_exists: true, not_blank: true };

  var form = document.getElementById("check-form");
  var sourceOps = {};
  if (form) {
    needsPath = paths[form.getAttribute("data-type")] || paths.http;
    try { sourceOps = JSON.parse(form.getAttribute("data-source-ops") || "{}"); } catch (_) {}
    form.querySelectorAll(".assertion-row").forEach(syncAssertion);
    form.addEventListener("change", function (e) {
      if (e.target.matches("[data-source]")) syncAssertion(e.target.closest(".row"));
    });
  }

  function syncAssertion(row) {
    if (!row || !row.classList.contains("assertion-row")) return;
    var source = row.querySelector("[data-source]").value;
    var opSel = row.querySelector("[data-op]");
    var path = row.querySelector("[data-path]");
    var value = row.querySelector("[data-value]");
    var ops = sourceOps[source] || [];
    var current = opSel.value;
    opSel.innerHTML = "";
    ops.forEach(function (op) {
      var o = document.createElement("option");
      o.value = op;
      o.textContent = labels[op] || op;
      if (op === current) o.selected = true;
      opSel.appendChild(o);
    });
    path.hidden = !needsPath[source];
    path.placeholder = needsPath[source] || "";
    if (!needsPath[source]) path.value = "";
    value.rows = source === "json_schema" ? 6 : 1;
    value.placeholder = source === "json_schema" ? '{"type": "object", "required": ["status"]}' : "expected value";
    var hideValue = !!noValue[opSel.value];
    value.style.visibility = hideValue ? "hidden" : "";
    opSel.onchange = function () { value.style.visibility = noValue[opSel.value] ? "hidden" : ""; };
  }

  // --- response time chart --------------------------------------------------
  var chartEl = document.getElementById("chart");
  if (chartEl && window.uPlot) {
    fetch(chartEl.getAttribute("data-src"), { credentials: "same-origin" })
      .then(function (r) { return r.json(); })
      .then(function (d) { drawChart(chartEl, d); })
      .catch(function () { chartEl.textContent = "Failed to load chart data."; });
  }

  var palette = ["#3c71f7", "#1f9d55", "#d68a1f", "#8e44ad", "#16a2b8", "#c0392b", "#5d6d7e"];

  function drawChart(el, d) {
    if (!d.x || d.x.length === 0) {
      el.innerHTML = '<p class="muted">No data in this period.</p>';
      return;
    }
    var axisColor = getComputedStyle(document.body).color;
    var gridColor = "rgba(128,128,128,0.15)";
    var series = [{}];
    var data = [d.x];
    d.series.forEach(function (s, i) {
      series.push({
        label: s.label, stroke: palette[i % palette.length], width: 1.5,
        spanGaps: true, points: { show: d.x.length < 120 },
        value: function (_, v) { return v == null ? "–" : v.toFixed(0) + " ms"; }
      });
      data.push(s.data);
    });
    series.push({
      label: "failures", scale: "fail", stroke: "#d64545", fill: "rgba(214,69,69,0.35)",
      paths: uPlot.paths.bars({ size: [0.9, 12] }), points: { show: false },
      value: function (_, v) { return v == null ? "–" : String(v); }
    });
    data.push(d.failures);

    var opts = {
      width: el.clientWidth, height: 300, series: series,
      scales: { x: { time: true }, fail: { range: [0, Math.max(4, d.max_failures * 4)] } },
      axes: [
        { stroke: axisColor, grid: { stroke: gridColor } },
        { stroke: axisColor, grid: { stroke: gridColor }, size: 60, values: function (_, vals) { return vals.map(function (v) { return v + " ms"; }); } },
        { scale: "fail", show: false }
      ],
      legend: { live: true }
    };
    el.innerHTML = "";
    var plot = new uPlot(opts, data, el);
    window.addEventListener("resize", function () { plot.setSize({ width: el.clientWidth, height: 300 }); });
  }
})();
