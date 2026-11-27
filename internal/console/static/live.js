// Live view of a running update: consumes the server-sent event stream at data-stream and keeps
// a CLI-style progress table and timeline current. Reloads once when the update finishes, so the
// final outputs and resources (rendered by the server) appear.
(function () {
  "use strict";
  var root = document.getElementById("live");
  if (!root || !window.EventSource) return;

  var start = parseInt(root.dataset.start, 10) || 0;
  var stepsEl = document.getElementById("live-steps");
  var logEl = document.getElementById("live-log");
  var statusEl = document.getElementById("live-status");
  var countsEl = document.getElementById("live-counts");
  var elapsedEl = document.getElementById("live-elapsed");
  var connEl = document.getElementById("live-conn");

  var clockSkew = 0;           // server clock minus browser clock, in seconds
  var rows = {};               // urn -> latest step plus timing
  var order = [];              // urns in first-seen order
  var seenLines = {};          // seq -> true (dedupe on reconnect)
  var finished = false;
  var dirty = false;

  function now() { return Date.now() / 1000 + clockSkew; }

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  function fmtDur(s) {
    s = Math.max(0, Math.round(s));
    return s < 60 ? s + "s" : Math.floor(s / 60) + "m " + (s % 60) + "s";
  }

  // ---- progress table ----

  function applyStep(s) {
    var r = rows[s.urn];
    if (!r) {
      r = rows[s.urn] = { seq: -1, firstTs: s.ts };
      order.push(s.urn);
    }
    if (s.seq < r.seq) return; // out-of-order event: never move a resource backwards
    r.seq = s.seq;
    if (s.cleanup && s.phase === "done" && r.outcome) {
      // Deleting the replaced original finished: show the resource's real outcome again.
      r.step = r.outcome;
      schedule();
      return;
    }
    if (s.phase === "pending") r.pendingSince = s.ts;
    if (s.phase !== "pending" && r.pendingSince && !s.cleanup) r.took = s.ts - r.pendingSince;
    r.step = s;
    if (s.phase !== "pending" && !s.cleanup) r.outcome = s;
    if (s.parent) r.parent = s.parent;
    schedule();
  }

  function render() {
    dirty = false;
    var children = {}, roots = [];
    order.forEach(function (urn) {
      var p = rows[urn].parent;
      if (p && rows[p]) (children[p] = children[p] || []).push(urn);
      else roots.push(urn);
    });

    var frag = document.createDocumentFragment();
    var counts = {}, pending = 0;
    function walk(urn, depth) {
      var r = rows[urn], s = r.step;
      var tr = el("tr", "st-" + s.phase + (s.label === "unchanged" || s.label === "" ? " same" : ""));
      tr.appendChild(el("td", "sym " + s.cls, s.label === "unchanged" || s.label === "" ? "" : s.sym));
      var typeTd = el("td", "type");
      if (depth > 0) typeTd.appendChild(el("span", "tree", "│  ".repeat(depth - 1) + "└─ "));
      typeTd.appendChild(document.createTextNode(s.type));
      tr.appendChild(typeTd);
      tr.appendChild(el("td", "name", s.name));

      var status = s.label;
      if (s.phase === "pending") {
        pending++;
        if (status) status += " (" + fmtDur(now() - (r.pendingSince || r.firstTs)) + ")…";
      } else if (r.took != null && r.took >= 1 && s.label !== "unchanged") {
        status += " (" + fmtDur(r.took) + ")";
      }
      var stTd = el("td", "stat " + (s.phase === "failed" ? "bad" : s.phase === "pending" ? "pending" : s.cls));
      if (s.phase === "pending" && s.label) stTd.appendChild(el("span", "spin"));
      stTd.appendChild(document.createTextNode(status));
      if (s.diffs) stTd.appendChild(el("span", "muted", s.diffs));
      tr.appendChild(stTd);
      frag.appendChild(tr);

      if (s.phase !== "pending" && s.label && s.label !== "unchanged") {
        counts[s.label] = (counts[s.label] || 0) + 1;
      }
      (children[urn] || []).forEach(function (c) { walk(c, depth + 1); });
    }
    roots.forEach(function (u) { walk(u, 0); });

    stepsEl.replaceChildren(frag);
    if (!order.length) {
      var tr = el("tr", "placeholder");
      var td = el("td", "muted", "Waiting for the engine…");
      td.colSpan = 4;
      tr.appendChild(td);
      stepsEl.appendChild(tr);
    }

    countsEl.replaceChildren();
    Object.keys(counts).forEach(function (label) {
      countsEl.appendChild(el("span", "chg", counts[label] + " " + label));
      countsEl.appendChild(document.createTextNode(" "));
    });
    if (pending) countsEl.appendChild(el("span", "chg same", pending + " in progress"));
  }

  function schedule() {
    if (!dirty) { dirty = true; requestAnimationFrame(render); }
  }

  // ---- timeline ----

  function addLine(l) {
    if (seenLines[l.seq]) return;
    seenLines[l.seq] = true;
    var li = el("li", l.cls);
    li.dataset.seq = l.seq;
    li.appendChild(el("span", "t", start && l.ts ? "+" + Math.max(0, l.ts - start) + "s" : ""));
    li.appendChild(el("span", "sym", l.sym));
    li.appendChild(el("span", "txt", l.text));
    // Keep sequence order even if a batch arrives late.
    var next = null, items = logEl.children;
    for (var i = items.length - 1; i >= 0; i--) {
      if (parseInt(items[i].dataset.seq, 10) > l.seq) next = items[i]; else break;
    }
    var stick = window.innerHeight + window.scrollY >= document.body.scrollHeight - 40;
    logEl.insertBefore(li, next);
    if (stick && !next) li.scrollIntoView({ block: "nearest" });
  }

  // ---- status ----

  var badgeClass = { succeeded: "ok", running: "running", failed: "bad", cancelled: "warn" };
  function setStatus(st) {
    statusEl.replaceChildren();
    var b = el("span", "badge " + (badgeClass[st] || "muted"));
    if (st === "running") b.appendChild(el("span", "dot"));
    b.appendChild(document.createTextNode(st));
    statusEl.appendChild(b);
  }

  setInterval(function () {
    if (finished) return;
    if (start) elapsedEl.textContent = "running for " + fmtDur(now() - start);
    for (var u in rows) { if (rows[u].step.phase === "pending") { schedule(); break; } }
  }, 1000);

  // ---- stream ----

  var es = new EventSource(root.dataset.stream);
  es.addEventListener("step", function (e) { applyStep(JSON.parse(e.data)); });
  es.addEventListener("line", function (e) { addLine(JSON.parse(e.data)); });
  es.addEventListener("status", function (e) {
    var d = JSON.parse(e.data);
    if (d.now) clockSkew = d.now - Date.now() / 1000;
    setStatus(d.status);
  });
  es.addEventListener("done", function (e) {
    finished = true;
    es.close();
    setStatus(JSON.parse(e.data).status);
    connEl.className = "livetag off";
    connEl.textContent = "finished — loading results…";
    setTimeout(function () { location.reload(); }, 1200);
  });
  es.onopen = function () { connEl.classList.remove("off"); };
  es.onerror = function () {
    if (!finished) connEl.classList.add("off"); // EventSource retries on its own
  };
})();
