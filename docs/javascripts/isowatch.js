/* Interactive parts of the docs. Runs on every page load, also on the in-place
   page loads of the theme's instant navigation. */

/* Two deposits on one row of PostgreSQL at READ COMMITTED. This part has no
   page in it, so it can be checked against a real server: for every order of
   the two requests it gives the balance PostgreSQL 18 and the alert IsoWatch
   gave for the same order. */
var IsoRace = (function () {
  "use strict";

  var AMOUNT = { A: 50, B: 30 };
  var STEPS = { "read-write": 3, "for-update": 3, relative: 2 };

  function start(mode) {
    return {
      mode: mode,
      order: "",
      // The row's versions, oldest first. ok: committed.
      versions: [{ x: 760, balance: 100, by: null, ok: true }],
      lock: null,
      next: 761,
      waited: false,
      A: { at: 0, waits: false, read: null, wrote: null },
      B: { at: 0, waits: false, read: null, wrote: null },
      lost: null
    };
  }

  function other(who) { return who === "A" ? "B" : "A"; }
  function newest(s) { return s.versions[s.versions.length - 1]; }
  function committed(s) {
    for (var i = s.versions.length - 1; i >= 0; i--) if (s.versions[i].ok) return s.versions[i];
  }
  function kind(s, who) {
    var at = s[who].at;
    if (s.mode === "relative") return ["write", "commit"][at];
    return ["read", "write", "commit"][at];
  }
  function finished(s, who) { return s[who].at === STEPS[s.mode]; }
  function done(s) { return finished(s, "A") && finished(s, "B"); }

  function act(s, who) {
    var me = s[who], what = kind(s, who);
    var locks = what === "write" || (what === "read" && s.mode === "for-update");
    if (locks && s.lock === other(who)) { me.waits = s.waited = true; return; }
    me.waits = false;
    if (locks) s.lock = who;
    if (what === "read") me.read = committed(s);
    if (what === "write") {
      var old = newest(s);
      var base = s.mode === "relative" ? old : me.read;
      me.wrote = { x: s.next++, balance: base.balance + AMOUNT[who], by: who, ok: false, replaced: old, stale: base !== old };
      s.versions.push(me.wrote);
    }
    if (what === "commit") {
      me.wrote.ok = true;
      s.lock = null;
    }
    me.at++;
    if (what === "commit" && s[other(who)].waits) act(s, other(who));
    if (done(s)) {
      ["A", "B"].forEach(function (w) { if (s[w].wrote.stale) s.lost = { by: w, of: other(w), read: s[w].read, replaced: s[w].wrote.replaced }; });
    }
  }

  // press runs the next line of one request. It does nothing when that
  // request waits for a lock or is finished.
  function press(s, who) {
    if (s[who].waits || finished(s, who)) return false;
    s.order += who;
    act(s, who);
    return true;
  }

  // orders lists every order you can press the buttons in.
  function orders(mode) {
    var out = [];
    (function go(order) {
      var s = replay(mode, order);
      if (done(s)) { out.push(order); return; }
      ["A", "B"].forEach(function (w) { if (!s[w].waits && !finished(s, w)) go(order + w); });
    })("");
    return out;
  }
  function replay(mode, order) {
    var s = start(mode);
    order.split("").forEach(function (w) { press(s, w); });
    return s;
  }

  return { start: start, press: press, done: done, finished: finished, kind: kind, committed: committed, newest: newest, orders: orders, replay: replay, other: other, AMOUNT: AMOUNT };
})();

if (typeof module !== "undefined" && module.exports) module.exports = IsoRace;

if (typeof document !== "undefined") (function () {
  "use strict";

  var SQL = {
    "read-write": {
      A: ["SELECT balance FROM accounts WHERE id = 1", "UPDATE accounts SET balance = {n} WHERE id = 1", "COMMIT"],
      B: ["SELECT balance FROM accounts WHERE id = 1", "UPDATE accounts SET balance = {n} WHERE id = 1", "COMMIT"]
    },
    "for-update": {
      A: ["SELECT balance FROM accounts WHERE id = 1 FOR UPDATE", "UPDATE accounts SET balance = {n} WHERE id = 1", "COMMIT"],
      B: ["SELECT balance FROM accounts WHERE id = 1 FOR UPDATE", "UPDATE accounts SET balance = {n} WHERE id = 1", "COMMIT"]
    },
    relative: {
      A: ["UPDATE accounts SET balance = balance + 50 WHERE id = 1", "COMMIT"],
      B: ["UPDATE accounts SET balance = balance + 30 WHERE id = 1", "COMMIT"]
    }
  };

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function setupRace(root) {
    if (root.dataset.ready) return;
    root.dataset.ready = "1";
    var modes = root.querySelectorAll("[data-mode]");
    var lane = { A: root.querySelector(".iw-lane.a"), B: root.querySelector(".iw-lane.b") };
    var stack = root.querySelector(".iw-versions");
    var number = root.querySelector(".iw-balance b");
    var say = root.querySelector(".iw-say");
    var score = root.querySelector(".iw-score");
    var again = root.querySelector(".iw-again");
    var mode = "read-write", s, tried = {};

    function reset(m) {
      if (m) mode = m;
      s = IsoRace.start(mode);
      draw();
    }

    function press(who) {
      if (!IsoRace.press(s, who)) return;
      if (IsoRace.done(s)) {
        (tried[mode] = tried[mode] || {})[s.order] = !s.lost;
      }
      draw();
    }

    function drawLane(who) {
      var box = lane[who], list = box.querySelector("ol"), me = s[who];
      list.textContent = "";
      SQL[mode][who].forEach(function (sql, i) {
        var li = el("li");
        var known = me.wrote ? me.wrote.balance : me.read ? me.read.balance + IsoRace.AMOUNT[who] : null;
        li.appendChild(el("code", "", sql.replace("{n}", known === null ? "read + " + IsoRace.AMOUNT[who] : known)));
        if (i < me.at) {
          li.className = "done";
          if (/^SELECT/.test(sql)) li.appendChild(el("span", "", "got " + me.read.balance + ", version " + me.read.x));
          if (sql === "COMMIT") li.appendChild(el("span", "", "OK"));
        } else if (i === me.at && me.waits) {
          li.className = "waits";
          li.appendChild(el("span", "", "waits for " + IsoRace.other(who) + " to commit"));
        } else if (i === me.at) {
          li.className = "next";
        }
        list.appendChild(li);
      });
      var b = box.querySelector("button"), end = IsoRace.finished(s, who);
      b.disabled = end || me.waits;
      b.textContent = end ? who + " is done" : me.waits ? who + " is waiting" : "Run " + who + "'s next line";
    }

    function draw() {
      modes.forEach(function (m) { m.setAttribute("aria-pressed", m.dataset.mode === mode ? "true" : "false"); });
      drawLane("A");
      drawLane("B");

      stack.textContent = "";
      s.versions.forEach(function (v) {
        var li = el("li", v.by ? v.by.toLowerCase() : "");
        if (!v.ok) li.classList.add("open");
        var lostHere = s.lost && s.lost.replaced === v;
        if (lostHere) li.classList.add("lost");
        li.appendChild(el("i", "", String(v.x)));
        li.appendChild(el("b", "", String(v.balance)));
        li.appendChild(el("span", "", lostHere ? s.lost.by + " never read this one" : !v.by ? "where it starts" : v.ok ? "written by " + v.by : "by " + v.by + ", not committed"));
        stack.appendChild(li);
      });

      var now = IsoRace.committed(s).balance, over = IsoRace.done(s);
      number.textContent = now;
      root.classList.toggle("bad", !!s.lost);
      root.classList.toggle("good", over && !s.lost);

      say.textContent = "";
      if (over && s.lost) {
        say.appendChild(el("b", "", "It should be 180. " + s.lost.of + "'s " + IsoRace.AMOUNT[s.lost.of] + " is gone, and both got OK."));
        say.appendChild(el("span", "", " IsoWatch reports a lost update: " + s.lost.by + " read version " + s.lost.read.x + ", then replaced version " + s.lost.replaced.x + "."));
      } else if (over) {
        say.appendChild(el("b", "", "100 + 50 + 30 = 180. Both deposits are there."));
        say.appendChild(el("span", "", (s.waited ? " One request had to wait for the other." : " One request finished before the other started.") + " IsoWatch says nothing, because nothing is wrong."));
      } else if (s.A.waits || s.B.waits) {
        var w = s.A.waits ? "A" : "B";
        say.appendChild(el("span", "", w + " wants the row, but " + IsoRace.other(w) + " has it locked until it commits. Run " + IsoRace.other(w) + "."));
      } else if (!s.order) {
        say.appendChild(el("span", "", "Two people put money in one account. You decide who goes when."));
      } else {
        say.appendChild(el("span", "", "Keep going, in any order you like."));
      }

      var all = IsoRace.orders(mode), good = all.filter(function (o) { return !IsoRace.replay(mode, o).lost; }).length;
      var seen = Object.keys(tried[mode] || {}), kept = seen.filter(function (o) { return tried[mode][o]; }).length;
      score.textContent = mode === "read-write"
        ? (seen.length ? "You tried " + seen.length + " of " + all.length + " orders and kept both deposits in " + kept + "." : "Only " + good + " of the " + all.length + " orders keep both deposits. Can you find them?")
        : "All " + all.length + " orders keep both deposits. Try to break it.";
      again.hidden = !s.order;
    }

    modes.forEach(function (m) { m.addEventListener("click", function () { reset(m.dataset.mode); }); });
    ["A", "B"].forEach(function (w) { lane[w].querySelector("button").addEventListener("click", function () { press(w); }); });
    again.addEventListener("click", function () { reset(); });
    reset();
  }

  // A list of steps on the left, the text of the chosen one on the right.
  function setupWalk(root) {
    if (root.dataset.ready) return;
    root.dataset.ready = "1";
    var tabs = root.querySelectorAll(".iw-names button");
    var panels = root.querySelectorAll(".iw-part");
    if (!tabs.length || tabs.length !== panels.length) return;
    root.classList.add("js");

    function select(i, focus) {
      tabs.forEach(function (t, j) {
        t.setAttribute("aria-selected", i === j ? "true" : "false");
        t.tabIndex = i === j ? 0 : -1;
      });
      panels.forEach(function (p, j) { p.hidden = i !== j; });
      if (focus) tabs[i].focus();
    }
    tabs.forEach(function (t, i) {
      t.addEventListener("click", function () { select(i); });
      t.addEventListener("keydown", function (e) {
        var n = tabs.length;
        if (e.key === "ArrowDown" || e.key === "ArrowRight") { e.preventDefault(); select((i + 1) % n, true); }
        if (e.key === "ArrowUp" || e.key === "ArrowLeft") { e.preventDefault(); select((i - 1 + n) % n, true); }
      });
    });
    select(0);
  }

  function init() {
    document.querySelectorAll(".iw-play").forEach(setupRace);
    document.querySelectorAll(".iw-walk").forEach(setupWalk);
  }

  if (window.document$ && typeof window.document$.subscribe === "function") window.document$.subscribe(init);
  else if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
  else init();
})();
