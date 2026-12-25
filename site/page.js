import { makeDisk, COLORS } from './disk.js';

const $ = (s, r = document) => r.querySelector(s), $$ = (s, r = document) => [...r.querySelectorAll(s)];
const clamp = (v, a = 0, b = 1) => Math.max(a, Math.min(b, v)), mix = (a, b, t) => a + (b - a) * t, ease = t => t * t * (3 - 2 * t);
let active = 'hero';   // the part of the page that writes on the disk
const calm = matchMedia('(prefers-reduced-motion: reduce)').matches, tall = matchMedia('(max-width: 760px), (max-aspect-ratio: 21/20)'), phone = () => tall.matches, TAU = Math.PI * 2;

/* ---------- what two requests do to one row ---------- */
// A block is a stretch of time in one request: { from, to, kind, left, right }. Times are milliseconds.
const DUR = 19, SPAN = 42, AMOUNT = { a: 50, b: 30 }, start = { a: 0, b: 7 };
const block = (from, to, left, right, kind = 'run') => ({ from, to, left, right, kind });

function race({ a, b }) {
  const at = { a, b }, second = b >= a ? 'b' : 'a', first = second === 'b' ? 'a' : 'b', lost = at[second] < at[first] + DUR;
  const saw = { [first]: 100, [second]: lost ? 100 : 100 + AMOUNT[first] }, F = first.toUpperCase(), G = second.toUpperCase();
  const go = n => [block(at[n], at[n] + DUR, `<em>reads </em><b>${saw[n]}</b>`, `<em>writes </em><b>${saw[n] + AMOUNT[n]}</b>`)];
  return {
    a: go('a'), b: go('b'), lost, red: lost ? [at[second], at[first] + DUR] : null, end: at[second] + DUR,
    money: [[-9, 100], [at[first] + DUR, 100 + AMOUNT[first]], [at[second] + DUR, saw[second] + AMOUNT[second]]],
    say: lost ? `${F}'s ${AMOUNT[first]} is gone. ${G} had already read 100, so it wrote ${100 + AMOUNT[second]}. PostgreSQL said OK.` : `Safe, with ${at[second] - at[first] - DUR} ms to spare. ${G} started after ${F} was done, so it read ${saw[second]}.`,
  };
}
const retry = [block(7, 20, '<em>reads </em><b>100</b>', 'stopped', 'stop'), block(22, 41, '<em>reads </em><b>150</b>', '<em>writes </em><b>180</b>')], plainA = [block(0, 19, '<em>reads </em><b>100</b>', '<em>writes </em><b>150</b>')];
const FIXES = [
  ['Lock the read', 'SELECT balance FROM accounts WHERE id = $1 FOR UPDATE',
    { a: plainA, b: [block(7, 19, 'waits', '', 'wait'), block(19, 38, '<em>reads </em><b>150</b>', '<em>writes </em><b>180</b>')], end: 38, money: [[-9, 100], [19, 150], [38, 180]], say: 'B waits at its read until A is done, so it reads 150.' }],
  ['Relative update', 'UPDATE accounts SET balance = balance + $1 WHERE id = $2',
    { a: [block(0, 10, '', '<em>adds </em><b>50</b>')], b: [block(7, 10, '', '', 'wait'), block(10, 20, '', '<em>adds </em><b>30</b>')], end: 20, money: [[-9, 100], [10, 150], [20, 180]], say: 'There is no read that can go stale. PostgreSQL adds 30 to whatever is there.' }],
  ['SERIALIZABLE', 'BEGIN ISOLATION LEVEL SERIALIZABLE;  -- and retry on error 40001',
    { a: plainA, b: retry, end: 41, money: [[-9, 100], [19, 150], [41, 180]], say: 'PostgreSQL stops B with error 40001. B runs again and reads 150.' }],
  ['Let IsoWatch do it', 'mon.ProtectFrom(anomaly)  // only "deposit" runs at SERIALIZABLE, with retries',
    { a: plainA, b: retry, end: 41, money: [[-9, 100], [19, 150], [41, 180]], say: 'Only the transactions that lost a write move to SERIALIZABLE, and the retry comes built in.' }],
];

/* ---------- the time line ---------- */
// One for the first screen (you can drag it) and a small one next to the fixes.
function timeline(root, drag) {
  const lane = n => `<div class="lane" style="--c:var(--${n})"><div class="who"><b class="key">${n.toUpperCase()}</b><span>POST /deposit <em>+${AMOUNT[n]}</em></span></div><div class="rail" data-n="${n}"></div></div>`;
  $('.tl', root).innerHTML = lane('a') + lane('b') + '<div class="axis">' + [0, 10, 20, 30, 40].map(m => `<i style="left:${m / SPAN * 100}%"></i><span style="left:${m / SPAN * 100}%">${m ? m : '0 ms'}</span>`).join('') + '</div>';
  const rails = $$('.rail', root), row = $('.row', root), num = $('.num', row), want = $('.want', row), say = $('p', row), x = ms => ms / SPAN * 100 + '%';
  let sc, parts = [];
  return {
    get scene() { return sc; },
    set(next) {
      sc = next; parts = [];
      for (const rail of rails) {
        const n = rail.dataset.n;
        sc[n].forEach((k, i) => {
          const el = rail.children[i] || rail.appendChild(document.createElement(drag ? 'button' : 'div')), red = sc.red && [clamp((sc.red[0] - k.from) / (k.to - k.from)), clamp((sc.red[1] - k.from) / (k.to - k.from))];
          el.className = `bar ${k.kind}`; el.style.left = x(k.from); el.style.width = x(k.to - k.from);
          el.innerHTML = `<u>${red ? `<i style="left:${red[0] * 100}%;right:${100 - red[1] * 100}%"></i>` : ''}</u>${k.left ? `<span>${k.left}</span>` : '<s></s>'}${k.right ? `<span>${k.right}</span>` : ''}`;
          parts.push([el, k]);
        });
        while (rail.children.length > sc[n].length && !rail.lastChild.classList.contains('hint')) rail.lastChild.remove();
      }
    },
    draw(t) {
      for (const [el, k] of parts) { const p = clamp((t - k.from) / (k.to - k.from)); el.style.clipPath = p >= 1 ? '' : `inset(-4px ${100 - p * 100}% -4px 0)`; el.style.visibility = p > 0 ? '' : 'hidden'; }
      const done = t >= sc.end; num.textContent = sc.money.filter(m => t >= m[0]).pop()[1]; row.classList.toggle('lost', !!(done && sc.lost));
      want.textContent = done ? (sc.lost ? 'should be 180' : '') : ''; say.textContent = done ? sc.say : 'Both requests are running.';
    },
  };
}
const main = timeline($('#hero'), true), again = timeline($('#again'));
main.set(race(start)); again.set(race({ a: 0, b: 7 }));
const stage = { hero: { tl: main, T: calm ? 99 : -1.3, speed: 7.5 }, alert: { tl: again, T: 99, speed: 13 } };
for (const s of Object.values(stage)) s.tl.draw(s.T);   // the first picture, before the 3D part has loaded

// drag a request along the time line, or move it with the arrow keys
const hint = document.createElement('div'); hint.className = 'hint off'; hint.innerHTML = 'drag to save it <svg viewBox="0 0 34 8" aria-hidden="true"><path d="M0 4h32M28.500 .5 32.500 4l-4 3.500"/></svg>'; hint.style.left = (start.b + DUR) / SPAN * 100 + 1.6 + '%'; $('#hero [data-n=b]').append(hint);
let hold = null, touched = false;
for (const rail of $$('#hero .rail')) {
  const n = rail.dataset.n, bar = rail.firstChild; bar.setAttribute('role', 'slider'); bar.setAttribute('aria-label', `Start of request ${n.toUpperCase()} in milliseconds`); bar.setAttribute('aria-valuemin', 0); bar.setAttribute('aria-valuemax', SPAN - DUR); bar.setAttribute('aria-valuenow', start[n]);
  const move = v => { v = clamp(Math.round(v), 0, SPAN - DUR); touched = true; hint.classList.add('off'); stage.hero.T = 99; if (v === start[n]) return; start[n] = v; bar.setAttribute('aria-valuenow', v); main.set(race(start)); };
  bar.addEventListener('pointerdown', e => { bar.setPointerCapture(e.pointerId); hold = { x: e.clientX, v: start[n], w: rail.clientWidth }; });
  bar.addEventListener('pointermove', e => { if (hold && bar.hasPointerCapture(e.pointerId)) move(hold.v + (e.clientX - hold.x) / hold.w * SPAN); });
  bar.addEventListener('keydown', e => { const k = { ArrowRight: 1, ArrowUp: 1, ArrowLeft: -1, ArrowDown: -1 }[e.key]; if (k) { e.preventDefault(); move(start[n] + k); } });
}

// pick a fix and the same two requests run again
// (the first state of these lists is in the page already, so that nothing below them moves)
$('#fixes').textContent = '';
FIXES.forEach(([name, sql, scene], i) => {
  const b = document.createElement('button'); b.textContent = name; $('#fixes').append(b);
  b.onclick = () => { $$('#fixes button').forEach(o => o.classList.toggle('on', o === b)); $('#fix').textContent = sql; again.set(scene); stage.alert.T = calm ? 99 : -.6; $('#last').textContent = 'You got account 1 back to 180. Your own database is next. IsoWatch is free and open source.'; };
});

/* ---------- four ways to write it: guess, and the balance answers ---------- */
const WAYS = [
  ['Read it, then write it', 'SELECT balance ...; UPDATE accounts SET balance = 150;', 130, 'Both read 100 before either one writes. The last write wins.'],
  ['The same, in a transaction', 'BEGIN; SELECT ...; UPDATE ... SET balance = 150; COMMIT;', 130, 'BEGIN does not help. With the default setting, both still read 100.'],
  ['Add it in the UPDATE', 'UPDATE accounts SET balance = balance + 50;', 180, 'PostgreSQL adds to whatever is there when its turn comes.'],
  ['Let the ORM save it', 'account.balance += 50; account.save();', 130, 'It looks like one step, but it reads 100 first and saves 150 later.'],
];
$('#ways').textContent = '';
for (const [name, sql, end, why] of WAYS) {
  const li = document.createElement('li'); li.innerHTML = `<button><span><b>${name}</b><code>${sql}</code></span><span class="why"></span><i>?</i></button>`; $('#ways').append(li);
  const b = li.firstChild, num = $('i', b), text = $('.why', b);
  b.onclick = () => { b.onclick = null; [[0, 100], [380, 150], [760, end]].forEach(([wait, n]) => setTimeout(() => { num.textContent = n; b.className = 'open'; if (n !== end) return; text.textContent = why; b.classList.toggle('bad', end < 180); }, calm ? 0 : wait)); };
}

/* ---------- the game: ten pairs, some overlap by a hair ---------- */
if (matchMedia('(hover: none)').matches) $('#word').textContent = 'Some overlap by only 1 ms.';
const press = $('#press'), word = $('#word'), you = $('#you'), iso = $('#iso'), GAPS = [-6, 2, -2, 1, -3, 4, -1, -2, 2, -1];   // minus = overlap in ms, plus = pause between the two
const game = { on: false, T: 0, pairs: [], i: -1, hit: 0, wrong: 0, real: 0, end: 0, lights: [] };
function play() {
  const order = GAPS.map(g => [Math.random(), g]).sort((a, b) => a[0] - b[0]).map(o => o[1]); let t = 3;
  game.pairs = order.map((gap, i) => { const d = [9, 11, 7][i % 3], e = [8, 6, 10][i % 3], first = Math.random() < .5 ? 'a' : 'b', a = { n: first, from: t, to: t + d }, b = { n: first === 'a' ? 'b' : 'a', from: t + d + gap, to: t + d + gap + e }; t = b.to + 7; return { two: [a, b], gap, call: false, shown: false }; });
  Object.assign(game, { on: true, T: 0, i: -1, hit: 0, wrong: 0, real: 0, end: t }); you.textContent = iso.textContent = 0; press.textContent = 'Overlap'; word.textContent = 'Watch the two tracks.';
}
function judge() {
  if (!game.on) return play();
  const p = game.pairs.find(p => !p.shown && game.T >= p.two[1].from - Math.max(0, p.gap) - .5); if (!p || p.call) return;
  p.call = true; const lost = p.gap < 0;
  if (lost) { game.hit++; you.textContent = game.hit; word.textContent = `Caught it. ${-p.gap} ms together, and a deposit is gone.`; } else { game.wrong++; word.textContent = `That pair was fine. There were ${p.gap} ms between them.`; }
}
function gameStep(dt) {
  if (!game.on) return; game.T += dt * 13;
  for (const p of game.pairs) if (!p.shown && game.T >= p.two[1].to + 3.5) { p.shown = true; if (p.gap < 0) { game.real++; iso.textContent = game.real; if (!p.call) word.textContent = `That one got past you. They overlapped for ${-p.gap} ms.`; } else if (!p.call) word.textContent = `Right to wait. There were ${p.gap} ms between them, so nothing was lost.`; }
  if (game.T > game.end) { game.on = false; press.textContent = 'Again'; word.textContent = verdict(game.real, game.real - game.hit, game.wrong); }
}
function verdict(all, missed, wrong) {
  const why = 'it reads version numbers, not the clock.', false_ = wrong ? `, with ${wrong} false alarm${wrong > 1 ? 's' : ''}` : '';
  if (missed === all) return `All ${all} got past you${false_}, and here you knew they were coming. None got past IsoWatch: ${why}`;
  if (missed) return `${missed > 1 ? missed + ' deposits' : 'One deposit'} got past you${false_}, and you were watching. None got past IsoWatch: ${why}`;
  if (wrong) return `You caught all ${all}, but blamed ${wrong} pair${wrong > 1 ? 's' : ''} that did nothing wrong. IsoWatch blames none: ${why}`;
  return `All ${all}, and no false alarm. Now do that for every row, all day and all night.`;
}
press.onclick = judge;
addEventListener('keydown', e => { if (e.code !== 'Space' || active !== 'try' || e.repeat || /BUTTON|A/.test(document.activeElement.tagName) && document.activeElement !== press) return; e.preventDefault(); judge(); press.classList.add('down'); setTimeout(() => press.classList.remove('down'), 110); });

/* ---------- the disk and the camera ---------- */
let D = null, ready = false;
const canvas = $('#disk'), still = $('#still'), flat = on => document.documentElement.classList.toggle('flat', on);
let room = null; const wide = () => (room ||= [still.clientWidth || innerWidth, still.clientHeight || innerHeight])[0], high = () => (wide(), room[1]);   // read once for each window size
const sans = "'Albert Sans'";
const build = async () => { try { D = await makeDisk(canvas, { sans }); flat(false); } catch { D = null; flat(true); } };   // no WebGL: still pictures instead
await Promise.race([document.fonts.load(`600 40px ${sans}`), new Promise(r => setTimeout(r, 1200))]); await build();
canvas.addEventListener('webglcontextlost', e => { e.preventDefault(); D = null; flat(true); fresh(); }); canvas.addEventListener('webglcontextrestored', () => { build().then(fresh); });
// x = where the disk stands, in half screens from the middle. On wide screens it comes from left or right,
// the place of that edge of the disk as a part of the screen width, so it keeps clear of the words.
// most = the largest radius as a part of the width. y, z = the point we look at. az, el, di = where from.
// open = platters apart. away = arms gone. how = lights of the row versions. dim = 0 hides it.
const WIDE = {
  hero: { left: .4, y: -.15, z: -.98, az: 0, el: 31, di: 12.4, open: 0, away: 0, how: 0, dim: 1 },
  how: { right: .47, y: 0, z: -.88, az: 0, el: 23, di: 19.8, open: 1.24, away: 1, how: 1, dim: 1 },
  try: { left: .44, y: -.1, z: -.35, az: 0, el: 50, di: 13.6, open: 0, away: 0, how: 0, dim: 1 },
  cost: { left: .55, most: .56, y: -.5, z: .3, az: 30, el: 13, di: 7.4, open: .3, away: 0, how: 0, dim: 1 },
  alert: { left: .53, most: .5, y: -1.2, z: .05, az: -6, el: 26, di: 6.9, open: 0, away: 0, how: 0, dim: 1 },
  off: { left: .4, y: -1.8, z: .8, az: -8, el: 20, di: 6.2, open: 0, away: 0, how: 0, dim: 0 },
  end: { x: 0, y: 0, z: 1.42, az: 0, el: 7, di: 8.2, open: 0, away: 1, how: 0, dim: 1 },
};
const TAN = Math.tan(12 * Math.PI / 180), DEG = Math.PI / 180, view = {}, parts = $$('[data-view]'), keys = Object.keys(WIDE.end);
function place() {
  const w = wide(), h = high();
  if (phone()) return upright();
  const k = Math.max(1, 1 + (1.75 * h / w - 1) * .7);
  for (const [n, v] of Object.entries(WIDE)) {
    const di = Math.max(v.di * k, v.most ? 3.15 * h / (2 * TAN * v.most * w) : 0), r = 3.15 * h / (2 * TAN * di * w);
    view[n] = { ...v, di, x: v.left ? (v.left + r) * 2 - 1 : v.right ? (v.right - r) * 2 - 1 : v.x };
  }
}
// Upright screens: the disk goes into the free space between the words, as large as it fits there.
function upright() {
  const box = (s, root) => { const r = $(s).getBoundingClientRect(), o = $(root).getBoundingClientRect(); return [r.top - o.top, r.bottom - o.top]; }, h = innerHeight;
  view.hero = fit(WIDE.hero, box('.acts', '#hero')[1] + 16, box('#hero .row', '#hero')[0] + 46, 34, .62, .09);
  view.how = fit({ ...WIDE.how, open: .9 }, box('.lead', '.pin')[1] + 10, box('.vers', '.pin')[0] - 10, 25, .445);
  view.try = fit(WIDE.try, box('#try > div', '#try')[1] + 4, h + 44, 46, .6, .05);
  view.alert = fit(WIDE.alert, 16, box('#alert > div', '#alert')[0] + 60, 30, .62, .06);
  view.off = view.cost = { ...view.alert, dim: 0 };
  view.end = fit(WIDE.end, box('#end .acts', '#end')[1] + 30, h + 60, 13, .62);
}
// top, bottom = free space in pixels. el = how steep we look down. big = largest radius, left = left edge, both as parts of the width.
function fit(v, top, bottom, el, big, left) {
  const w = wide(), h = high(), s = Math.sin(el * DEG), c = Math.cos(el * DEG), deep = (1.035 + 2 * v.open) / 3, free = Math.max(120, bottom - top); let R = big * w, di, up, down;
  for (let i = 0; i < 8; i++) { di = 3 * h / (2 * TAN * R); up = R * s * di / (di + 3 * c); down = R * (s + deep * c) * di / (di - 3 * c); R *= Math.min(1, free / (up + down)); }
  const px = 2 * TAN * di / h, lift = ((top + bottom + up - down) / 2 - h / 2) * px;
  return { ...v, az: 0, el, di, x: left == null ? 0 : (left + R / w) * 2 - 1, y: lift * s, z: lift * c, px };
}
const call = $('#call'); let marks = [], near;
// A slow machine draws fewer dots, and gets them back when it has time again. If fewer dots do not help (a busy computer, a screen that saves power), it goes back to all of them and stays there.
const SHARE = [1, .85, .72, .6], tune = {
  at: 0, n: 0, sum: 0, good: 0, wait: 8, first: 0, climbed: 0, fixed: false,
  add(real) {
    if (tune.fixed) return false; tune.sum += Math.min(.1, real); if (++tune.n < 30) return false; const mean = tune.sum / tune.n, was = tune.at; tune.n = tune.sum = 0; tune.climbed = Math.max(0, tune.climbed - 1);
    if (mean > .027) { tune.good = 0; if (tune.climbed) { tune.wait = Math.min(200, tune.wait * 3); tune.climbed = 0; } if (!tune.at) tune.first = mean; if (tune.at < SHARE.length - 1) tune.at++; else if (mean > tune.first * .8) { tune.at = 0; tune.fixed = true; } }
    else if (mean < .019 && tune.at) { if (++tune.good >= tune.wait) { tune.good = 0; tune.at--; tune.climbed = 6; } } else tune.good = 0;
    return tune.at !== was;
  },
};
// Every dot of the screen gets its own, up to two for each unit of length and 2.6 million in all.
const size = () => D && D.size(wide(), high(), Math.min(2, devicePixelRatio || 1, Math.sqrt(2.6e6 / (wide() * high()))) * SHARE[tune.at]);
function measure() {
  const vh = innerHeight; marks = parts.filter(e => e.offsetHeight).map(e => { const y = e.offsetTop, h = e.offsetHeight; return { v: e.dataset.view, id: e.id, a: y, b: Math.max(y, y + h - vh) }; });
  place(); size(); if (D && !phone()) rows();
  // where the headline's first line ends and how large the callout is, so that the two never touch
  const r = document.createRange(), t = call.children[1]; r.selectNodeContents($('h1').firstChild); const q = r.getBoundingClientRect(); call.classList.remove('tight'); near = { right: q.right + 16, top: q.top + scrollY + q.height * .3, w: t.offsetWidth, h: t.offsetHeight };
}
function look(v) {
  const el = v.el * DEG, az = v.az * DEG, di = v.di, x = -v.x * TAN * di * wide() / high();
  D.cam.position.set(x + Math.sin(az) * di * Math.cos(el), v.y - Math.cos(az) * di * Math.cos(el), v.z + di * Math.sin(el)); D.cam.lookAt(x, v.y, v.z); D.cam.updateMatrixWorld();
}
// the camera for a scroll position: still while a part fills the screen, moving between parts
function viewAt(y) {
  let i = marks.findIndex(m => y < m.a); if (i < 0) i = marks.length; const m = marks[i - 1] || marks[0], n = marks[i]; let from = view[m.v];
  if (from.px && m.v === 'hero') { const d = clamp(y, m.a, m.b) - m.a, e = from.el * DEG; from = { ...from, y: from.y - d * from.px * Math.sin(e), z: from.z - d * from.px * Math.cos(e) }; }   // on a phone it moves up with the words
  if (!n || y <= m.b) return { ...from, id: m.id, p: m.b > m.a ? clamp((y - m.a) / (m.b - m.a)) : 0 };
  const t = ease(clamp((y - m.b) / (n.a - m.b))), out = { id: t < .5 ? m.id : n.id, p: t < .5 ? 1 : 0 }; for (const k of keys) out[k] = mix(from[k], view[n.v][k], t); return out;
}
const flatPoint = p => { p.project(D.cam); return [(p.x + 1) / 2 * wide(), (1 - p.y) / 2 * high()]; };
// put each version next to its platter
const vers = $$('.vers li');
function rows() { look(view.how); const left = innerWidth * .57; vers.forEach((li, i) => { const [x, y] = flatPoint(D.edge(i, view.how.open)); li.style.top = y + 'px'; li.firstChild.style.width = Math.max(0, left - 18 - x) + 'px'; }); }

/* ---------- lights ---------- */
function raceLights(sc, T, w) {
  const list = []; if (w <= .01) return list;
  for (const n of 'ab') for (const k of sc[n]) {
    const e = Math.min(k.to, T, D.st.now); if (e <= k.from) continue;
    const cut = sc.red ? [k.from, clamp(sc.red[0], k.from, e), clamp(sc.red[1], k.from, e), e] : [k.from, e];
    for (let i = 0; i < cut.length - 1; i++) if (cut[i + 1] > cut[i] + .01) { const red = sc.red && i === 1; list.push({ from: D.angle(cut[i]), to: D.angle(cut[i + 1]), r: D.RAD[n], color: red ? COLORS.bad : COLORS[n], w: w * (red ? 1.15 : { run: 1, stop: .3, wait: .16 }[k.kind]) }); }
  }
  return list;
}
function gameLights(w) {
  const list = []; if (w <= .01) return list;
  for (const p of game.pairs) { const [a, b] = p.two, red = p.gap < 0 && (p.shown || p.call) ? [b.from, a.to] : null;
    for (const k of p.two) { const e = Math.min(k.to, game.T); if (e <= k.from || game.T - k.to > 44) continue; const cut = red ? [k.from, clamp(red[0], k.from, e), clamp(red[1], k.from, e), e] : [k.from, e];
      for (let i = 0; i < cut.length - 1; i++) if (cut[i + 1] > cut[i] + .01) list.push({ from: D.angle(cut[i]), to: D.angle(cut[i + 1]), r: D.RAD[k.n], color: red && i === 1 ? COLORS.bad : COLORS[k.n], w: w * clamp((44 - (game.T - cut[i + 1])) / 10) }); } }
  return list;
}
function versionLights(p, w) {
  if (w <= .01) return [[], [], []];
  const go = (a, b) => ease(clamp((p - a) / (b - a))), from = -1.1, ring = (r, color, t) => ({ from: from - TAU * 1.01 * t, to: from, r, color, w: t > .001 ? w : 0 });
  const seen = go(.02, .16), one = go(.26, .46), two = go(.56, .78), red = go(.72, .86);
  return [
    [{ from: from - 2.2 * seen, to: from, r: D.RAD.a, color: COLORS.a, w: w * Math.min(1, seen * 20) }, { from: from - 2.2 * seen, to: from, r: D.RAD.b, color: COLORS.b, w: w * Math.min(1, seen * 20) }],
    [{ ...ring(D.RAD.a, COLORS.a, one), w: w * (1 - red) * Math.min(1, one * 20) }, { ...ring(D.RAD.a, COLORS.bad, one), w: w * 1.1 * red }],
    [ring(D.RAD.b, COLORS.b, two)],
  ];
}

/* ---------- every frame ---------- */
let born = 0, now = 0, tilt = 0, tiltTo = 0, sy = scrollY, drawn = {};
function step(dt, real) {
  sy = calm ? scrollY : sy + (scrollY - sy) * (1 - Math.exp(-real * 11)); if (Math.abs(scrollY - sy) < .3) sy = scrollY;
  const v = viewAt(sy); if (v.id === 'hero' || v.id === 'alert' || v.id === 'try') active = v.id; gameStep(dt);
  for (const [id, s] of Object.entries(stage)) {
    if (s.T < s.tl.scene.end + 2) s.T += dt * (s.T < 0 ? 1.7 : s.speed); const key = s.tl.scene; if (drawn[id] !== key || s.T < key.end + 2 || !s.over) { s.tl.draw(s.T); drawn[id] = key; s.over = s.T >= key.end + 2; }
  }
  if (!touched && stage.hero.T >= stage.hero.tl.scene.end) hint.classList.remove('off');
  const on = v.id === 'how' ? (v.p > .54 ? 3 : v.p > .24 ? 2 : v.p > 0 || v.how > .9 ? 1 : 0) : 0; vers.forEach((li, i) => { li.classList.toggle('on', i < on); li.classList.toggle('gone', i === 1 && v.p > .72 && on === 3); });
  if (!D || !ready) return;
  born = calm ? 1 : Math.min(1, born + real / .5); canvas.style.opacity = v.dim * ease(born); still.style.opacity = born < 1 ? v.dim : 0; if (v.dim < .01) return;
  const toy = active === 'try' && (game.on || game.pairs.length), s = stage[active] || stage.hero, sc = s.tl.scene, end = sc.end + 1.6, want = toy ? game.T : clamp(s.T, 0, end), was = now; now = toy && Math.abs(want - now) < 3 || !toy && s.T < end ? want : now + (want - now) * (1 - Math.exp(-dt * 9)); if (Math.abs(want - now) < .002 || calm) now = want;
  const st = D.st; st.now = now; st.turn += Math.abs(now - was) < 12 ? (now - was) * D.PER : 0; if (!calm) st.turn += dt * .1;
  tilt += (tiltTo - tilt) * (1 - Math.exp(-dt * 4)); st.tilt = tilt + (calm ? 0 : Math.sin(performance.now() / 5200) * .05); st.open = v.open; st.away = v.away;
  const [l0, l1, l2] = versionLights(v.p, v.how); D.rings(0, v.how > .5 ? l0 : toy ? gameLights(1 - v.how * 2) : raceLights(sc, s.T, 1 - v.how * 2)); D.rings(1, l1); D.rings(2, l2);
  for (const n of 'ab') {
    const A = D.arms[n], k = toy ? game.pairs.flatMap(p => p.two).find(b => b.n === n && game.T >= b.from && game.T < b.to) : sc[n].find(b => s.T >= b.from && s.T < b.to && b.kind !== 'wait'), first = sc[n][0].from, last = sc[n][sc[n].length - 1].to, inn = clamp((s.T - first + 1.2) / 1.2);
    A.r = mix(3.32, D.RAD[n], ease(inn)); A.beam.on.value = k ? 1 : .45; A.beam.t.value = k ? 1.2 - ((toy ? game.T : s.T) - k.from) * .9 : s.T >= last && s.T < last + 3 ? (s.T - last) * .9 - .2 : -1;
    D.spot[n].material.opacity = (k ? 1 : .5) * clamp(1 - v.away * 4); D.spot[n].visible = inn > .9 && v.away < .24;
  }
  look(v); D.render();
  const show = active === 'hero' && v.id === 'hero' && sc.lost && s.T >= sc.end && !phone() ? clamp(1 - (sy / innerHeight) * 5) : 0; call.style.opacity = show;
  if (show) { const [x, y] = flatPoint(D.point((D.angle(sc.red[0]) + D.angle(sc.red[1])) / 2, D.RAD.a + .09)), h = clamp(y - 64, 44, 190); call.style.transform = `translate(${x.toFixed(1)}px, ${(y + sy).toFixed(1)}px)`; call.children[0].style.height = h + 'px'; call.children[1].style.top = -h + 'px'; const ms = `${sc.red[1] - sc.red[0]} ms`, b = $('b', call); if (b.textContent !== ms) b.textContent = ms; call.classList.toggle('tight', x - near.w < near.right && y + sy - h + near.h > near.top); }
}
let last = 0;
const frame = n => {
  const real = (n - last) / 1000 || 0; last = n; step(Math.min(.1, real), Math.min(.4, real)); requestAnimationFrame(frame);
  if (D && ready && n > 4000 && tune.add(real)) size();
};
addEventListener('pointermove', e => { tiltTo = (e.clientX / innerWidth - .5) * .9 + (e.clientY / innerHeight - .5) * .35; }, { passive: true });

/* ---------- results ---------- */
const SHEET = [
  ['Does it miss any?', [['Lost deposits, five runs of 640', 'counted exactly, all five'], ['Rooms booked twice, in four tests', '378 of 381 found']]],
  ['Does it raise false alarms?', [['The fixed code, with FOR UPDATE', '0 alerts'], ['SERIALIZABLE, where nothing can go wrong', '0 alerts']]],
  ['Does it find bugs in real apps?', [['Gitea, 30 comments on one issue at once', 'it stored 4, IsoWatch caught it'], ['SQL it could follow there, app unchanged', '98%']]],
  ['Will it slow my app down?', [['Extra time per transaction, Go library', '20 to 55 microseconds'], ['Transactions one core can check', '500,000 per second']]],
  ['What can it not do?', [['Stop the very first one', 'it has to see it once'], ['Run on PostgreSQL 17 or older', 'it needs 18'], ['See every race on new rows', 'some are missed']]],
];
$('#sheet').innerHTML = SHEET.map(([t, r]) => `<div class="group"><h3>${t}</h3><ul>${r.map(([a, b]) => `<li><span>${a}</span><b>${b}</b></li>`).join('')}</ul></div>`).join('');
// 640 lines, 582 of them lost
const strip = $('#strip'), order = Array.from({ length: 640 }, (_, i) => [Math.sin(i * 91.7 + 3) * 43758.5 % 1, i]).sort((a, b) => a[0] - b[0]), kept = new Set(order.slice(0, 58).map(o => o[1]));
let grown = calm ? 1 : 0;
// blocks of 20, in rows of the same length
function drawStrip() {
  const d = Math.min(2, devicePixelRatio || 1), w = strip.clientWidth, W = Math.floor(w * d), rows = w > 900 ? 2 : w > 430 ? 4 : 8, tall = [62, 0, 40, 0, 0, 0, 28][rows - 2], blocks = 32 / rows;
  const step = Math.floor((W - (blocks - 1) * 5 * d) / (640 / rows)), thick = Math.max(1, Math.round(step * .38)), side = (W - (blocks * 20 - 1) * step - thick) / (blocks - 1);
  strip.style.height = rows * tall - 8 + 'px'; strip.width = W; strip.height = Math.round((rows * tall - 8) * d); const g = strip.getContext('2d');
  for (let i = 0; i < 640; i++) { const p = clamp(grown * 1.5 - i / 640 * .5), ok = kept.has(i), n = i % (640 / rows), k = Math.round((tall - 8) * d * (ok ? 1 : .8) * ease(p)); g.fillStyle = ok ? '#f3eef7' : p >= 1 ? '#d8403a' : '#6d6179'; g.fillRect(n * step + Math.round(Math.floor(n / 20) * side), Math.round((Math.floor(i / (640 / rows)) * tall + tall - 8) * d) - k, thick, k); }
}
new IntersectionObserver((e, o) => { if (!e[0].isIntersecting) return; o.disconnect(); const t0 = performance.now(); (function run(t) { grown = calm ? 1 : clamp((t - t0) / 1500); drawStrip(); if (grown < 1) requestAnimationFrame(run); })(t0); }, { threshold: .4 }).observe(strip);

/* ---------- install ---------- */
const TABS = [
  ['Go app', `go get github.com/DCchoudhury15/isowatch/capture@latest

mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts", "orders"},
    Sink:   capture.NewOTelSink(nil),
})
db := mon.Wrap(pool) // same Exec, Query and QueryRow as your pool

// database/sql, GORM or sqlx instead of pgx:
sqlDB := sql.OpenDB(mon.WrapConnector(stdlib.GetConnector(*cfg)))`],
  ['go test', `m := isowatchtest.New(t, pool, isowatchtest.Tables("accounts"))

isowatchtest.Concurrently(t, 20, func(i int) error {
    return m.Do(t.Context(), pool, pgx.TxOptions{}, deposit)
})
// the test fails if any deposit was lost`],
  ['Any language', `docker run -p 6432:6432 -e PGPASSWORD \\
    ghcr.io/dcchoudhury15/isowatch-proxy:latest \\
    -upstream db.internal:5432 \\
    -dsn 'postgres://isowatch@db.internal:5432/app' \\
    -tables accounts,orders

# Ruby, Python, Java, Node: point the app at proxy-host:6432`],
  ['Try the demo', `git clone https://github.com/DCchoudhury15/isowatch && cd isowatch
make demo-up      # PostgreSQL 18, Jaeger, the collector and a demo bank
make demo-load    # 200 deposits at once through the buggy code

# open http://localhost:16686 and look for the red traces`],
];
const code = $('#code'), copy = $('#copy'), esc = s => s.replace(/&/g, '&amp;').replace(/</g, '&lt;');
const show = i => { $$('#tabs button').forEach((b, j) => b.classList.toggle('on', i === j)); code.dataset.raw = TABS[i][1]; code.innerHTML = esc(TABS[i][1]).replace(/(^|\s)((?:#|\/\/) .*)$/gm, '$1<span class="c">$2</span>'); };
$('#tabs').textContent = ''; TABS.forEach(([name], i) => { const b = document.createElement('button'); b.textContent = name; b.onclick = () => show(i); $('#tabs').append(b); }); show(0);
copy.onclick = async () => { try { await navigator.clipboard.writeText(code.dataset.raw); copy.textContent = 'Copied'; } catch { copy.textContent = 'Press Ctrl C'; getSelection().selectAllChildren(code); } setTimeout(() => { copy.textContent = 'Copy'; }, 1400); };

// on a phone the address bar comes and goes, and that is no new screen size
let was = [0, 0]; const fresh = () => { room = null; was = [innerWidth, innerHeight]; measure(); if (grown) drawStrip(); };
addEventListener('resize', () => { if (innerWidth === was[0] && Math.abs(innerHeight - was[1]) < 130 && matchMedia('(hover: none)').matches) return; fresh(); });
document.fonts.ready.then(fresh); fresh(); requestAnimationFrame(frame);
if (D) { look(viewAt(scrollY)); D.warm().catch(() => {}).then(() => { ready = true; }); }
