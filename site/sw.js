// Keeps this page in the browser, so that the next visit does not have to wait for the network.
// At each visit the server is asked quietly if something is new. If so, the new version is fetched as a whole and shown from the next visit on.
// A reload always asks the server and shows the newest version at once.
// To turn this off, replace the whole file by this one line: addEventListener('install', () => skipWaiting());
const HOME = registration.scope, MINE = `page ${HOME} `, from = new Map(); let latest, line = Promise.resolve();
const names = async () => (await caches.keys()).filter(k => k.startsWith(MINE)).sort().reverse();
// The newest copy. The page itself is saved last, so a copy without it was cut off half way and does not count.
const copy = () => latest ||= (async () => { for (const k of await names()) { const c = await caches.open(k); if (await c.match(HOME)) return c; } })();
const answer = (c, q) => c.then(c => c?.match(q, { ignoreVary: true })).then(r => !r ? fetch(q) : q.destination === 'worker' ? new Response(r.body, r) : r);   // a worker has to see the address it was asked by, not that of the copy

addEventListener('install', () => skipWaiting());
addEventListener('fetch', e => {
  const q = e.request, next = e.resultingClientId;
  if (q.mode === 'navigate') {
    if (q.method !== 'GET' || q.url.split('#')[0] !== HOME) return;
    e.waitUntil(new Promise(r => setTimeout(r, 2500)).then(() => look()));   // from here and not from the page: a page with a mistake in it can so be replaced too
    if (q.cache !== 'default') return;   // a reload
    const c = copy(); from.set(next, c); if (from.size > 30) from.delete(from.keys().next().value); e.respondWith(answer(c, q)); return;
  }
  // The page and its files always come from the same copy, so that two versions are never mixed
  const own = from.get(e.clientId); if (own && q.method === 'GET' && q.url.startsWith(HOME)) { if (next) from.set(next, own); e.respondWith(answer(own, q)); }
});
addEventListener('message', e => e.waitUntil(look(e.data)));   // the page sends the list of the files it has used. This makes the first copy, and later adds what is missing in it
const look = list => line = line.then(() => renew(list)).catch(() => {});   // one after the other
async function renew(list) {
  const old = await copy(), had = old ? (await old.keys()).map(q => q.url) : [], fresh = (list || []).filter(u => u.startsWith(HOME) && !/\?|\/(_vercel|api)\/|\/sw\.js/.test(u) && !had.includes(u));
  if (list ? !fresh.length : !old) return;
  const got = new Map(), mark = r => r?.headers.get('etag'), get = async u => { if (got.has(u)) return; const r = await fetch(u, { cache: 'no-cache' }); if (r.ok) got.set(u, r); else if (r.status !== 404 || u === HOME) throw new Error(u); };
  await Promise.all([...new Set([HOME, ...had, ...fresh])].map(get)); if (old && (await Promise.all([...got].map(async ([u, r]) => mark(r) && mark(r) === mark(await old.match(u))))).every(Boolean)) return;
  // Something is new. Files that are named in the page or in a script belong to it too, also those that this visit did not need
  for (let i = 0, all; all = [...got], i < all.length; i++) { const [u, r] = all[i]; if (u !== HOME && !u.endsWith('.js')) continue; const t = await r.clone().text(); await Promise.all([...t.matchAll(u === HOME ? /<(?:script|link)[^>]* (?:src|href)="([^"#?:]+\.(?:js|css))"(?! noModule)/g : /"static\/(chunks\/[\w.-]+\.js)"/g)].map(m => new URL(u === HOME ? m[1] : '_next/static/' + m[1], HOME).href).filter(u => u.startsWith(HOME)).map(get)); }
  const was = await names(), c = await caches.open(MINE + Date.now()), home = got.get(HOME); got.delete(HOME);
  await Promise.all([...got].map(([u, r]) => c.put(u, r))); await c.put(HOME, home); latest = undefined;
  for (const k of was.slice(1)) await caches.delete(k);   // the one before stays for pages that are still open
}
