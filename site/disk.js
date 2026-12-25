// The object on the page: a hard disk. Two arms, one for each request, write light on the top platter.
// The point under the heads is now. Older light lies further along, clockwise.
import * as T from './three.module.min.js';

export const COLORS = { a: '#f3bf73', b: '#85cbe8', bad: '#ff3a33' };

const PI = Math.PI, TAU = PI * 2, DEG = PI / 180;
const clamp = (v, a, b) => Math.max(a, Math.min(b, v));
const V = (x, y, z) => new T.Vector3(x, y, z);

// Turn a profile [r, z] around the z axis. round[i] = 1 gives segment i smooth normals (a small bevel), 2 leaves it out.
function turn(P, round, seg = 240) {
  const n = P.length - 1, N = [];
  for (let i = 0; i < n; i++) {
    const dr = P[i + 1][0] - P[i][0], dz = P[i + 1][1] - P[i][1], l = Math.hypot(dr, dz) || 1;
    N.push([-dz / l, dr / l]);
  }
  const pos = [], nor = [], uv = [], groups = [[], []];
  for (let i = 0; i < n; i++) {
    if (round[i] === 2) continue;
    const a = round[i] ? N[(i - 1 + n) % n] : N[i], b = round[i] ? N[(i + 1) % n] : N[i], o = pos.length / 3;
    for (let j = 0; j <= seg; j++) {
      const t = j / seg * TAU, c = Math.cos(t), s = Math.sin(t);
      for (const [p, m, v] of [[P[i], a, 0], [P[i + 1], b, 1]]) {
        pos.push(p[0] * c, p[0] * s, p[1]); nor.push(m[0] * c, m[0] * s, m[1]); uv.push(j / seg * 24, v);
      }
      if (j < seg) { const q = o + j * 2; groups[round[i]].push(q, q + 1, q + 3, q, q + 3, q + 2); }
    }
  }
  const g = new T.BufferGeometry();
  g.setAttribute('position', new T.Float32BufferAttribute(pos, 3));
  g.setAttribute('normal', new T.Float32BufferAttribute(nor, 3));
  g.setAttribute('uv', new T.Float32BufferAttribute(uv, 2));
  g.setIndex([...groups[0], ...groups[1]]);
  g.addGroup(0, groups[0].length, 0); g.addGroup(groups[0].length, groups[1].length, 1);
  return g;
}

// A flat ring that knows the angle and the radius of every point.
function flat(r0, r1, seg = 240) {
  const pos = [], nor = [], uv = [], pol = [], ix = [];
  for (let j = 0; j <= seg; j++) {
    const t = j / seg * TAU, c = Math.cos(t), s = Math.sin(t);
    for (const [r, v] of [[r0, 0], [r1, 1]]) { pos.push(r * c, r * s, 0); nor.push(0, 0, 1); uv.push(j / seg * 24, v); pol.push(t, r); }
    if (j < seg) { const q = j * 2; ix.push(q, q + 1, q + 3, q, q + 3, q + 2); }
  }
  const g = new T.BufferGeometry();
  g.setAttribute('position', new T.Float32BufferAttribute(pos, 3));
  g.setAttribute('normal', new T.Float32BufferAttribute(nor, 3));
  g.setAttribute('uv', new T.Float32BufferAttribute(uv, 2));
  g.setAttribute('pol', new T.Float32BufferAttribute(pol, 2));
  g.setIndex(ix);
  return g;
}

const MAX = 14;
// The highlight on turned metal: bright where the half vector stands across the direction of turning.
const SWEEP = `
uniform vec3 uL[3]; uniform vec4 uLc[3]; varying vec3 vTan;
vec3 sweep(vec3 n, vec3 v) {
  vec3 t = normalize(vTan), c = vec3(0.);
  for (int i = 0; i < 3; i++) { vec3 h = normalize(uL[i] + v); float th = dot(t, h); c += uLc[i].rgb * (pow(max(0., 1. - th * th), uLc[i].w) * .8 + .2 * pow(max(0., 1. - th * th), uLc[i].w * .18)) * pow(max(dot(n, h), 0.), 2.); }
  return c;
}
`;
const LIGHT = `
uniform vec4 uArc[${MAX}];   // start angle, end angle, radius, strength
uniform vec4 uCol[${MAX}];   // color, half width
uniform float uData, uMir, uTurn; uniform sampler2D uMirror; uniform vec2 uRes;
varying vec2 vPol;
float rnd(vec2 p) { return fract(sin(dot(p, vec2(127.1, 311.7))) * 43758.5453); }
float turnDist(float a, float m) { return abs(mod(vPol.x + uTurn - m + 3.14159265, 6.2831853) - 3.14159265) - a; }
// fine tracks: k = which one, returns how much of this pixel is on a track
float tracks(float x, float w) { float f = abs(fract(x) - .5) * 2.; return mix(1. - smoothstep(.5 - w, .5 + w, f), .5, smoothstep(.45, 1.1, w)); }
float bed = 0.;
vec3 written(float lit) {
  vec3 c = vec3(0.); float r = vPol.y, near = 1.;
  for (int i = 0; i < ${MAX}; i++) {
    vec4 a = uArc[i]; if (a.w <= 0.) continue;
    float h = uCol[i].w, along = turnDist((a.y - a.x) * .5, (a.x + a.y) * .5) * a.z, across = r - a.z;
    float d = length(vec2(max(along, 0.), max(abs(across) - h, 0.)));
    c += uCol[i].rgb * a.w * (.13 * exp(-d / .035) + .06 * exp(-d / .16));
    float aa = max(fwidth(r), .0008), in1 = (1. - smoothstep(-aa, aa, abs(across) - h)) * (1. - smoothstep(-aa, aa, along));
    if (in1 > 0.) {
      float x = (across + h) / .026, k = floor(x), l = tracks(x, fwidth(r) / .026);
      float bit = .5 + .5 * step(.3, rnd(vec2(floor((vPol.x + uTurn - a.x) * a.z / .045 + k * .37), k + floor(a.z * 31.))));
      c += (uCol[i].rgb * (.5 + .7 * bit) + vec3(.05) * bit) * a.w * l * in1;
    }
    near *= smoothstep(h, h + .07, abs(across)); bed = max(bed, min(1., a.w) * exp(-d / .06));
  }
  // what other requests left on the disk: hairlines that show where the light falls
  float x = r / .042, k = floor(x), seg = vPol.x / 6.2831853 * floor(8. + 6. * rnd(vec2(k, 3.))), s = floor(seg), f = fract(seg);
  float q = rnd(vec2(k, s)), a0 = rnd(vec2(s, k)) * .4, a1 = a0 + .12 + .45 * q, w = fwidth(r) / .042;
  float l = (1. - smoothstep(.07 - w * .5, .07 + w, abs(fract(x) - .5))) * min(1., .16 / max(w, .01));
  float on = step(.45, q) * smoothstep(a0, a0 + .008, f) * (1. - smoothstep(a1, a1 + .008, f)) * smoothstep(1.3, 1.42, r) * (1. - smoothstep(2.78, 2.86, r));
  c += vec3(.62, .54, .74) * l * on * near * uData * (.10 + 1.1 * lit) * (.4 + .6 * q);
  return c;
}`;

// Gives the page a moment, so that it can be read and scrolled while things are built. Only every few milliseconds, and without the 4 ms that setTimeout adds each time.
const bell = new MessageChannel(), due = []; let since = 0; bell.port1.onmessage = () => { since = performance.now(); due.shift()(); };
const rest = () => performance.now() - since < 5 ? undefined : new Promise(r => { due.push(r); bell.port2.postMessage(0); });
// The light of a small scene for all others: what PMREMGenerator.fromScene does, but in steps, because all at once it holds up the page.
// The texture is given back at once, so that surfaces can be made with it. It has its light when `done` is over.
function lightOf(R, e, blur) {
  const p = new T.PMREMGenerator(R); p._setSize(256); const t = p._allocateTargets(), small = new T.Mesh(p._lodPlanes[0], p._blurMaterial), eye = new T.PerspectiveCamera(); t.depthBuffer = true;
  R.setRenderTarget(t); const blurred = R.compileAsync(small, eye); R.setRenderTarget(null);
  const done = Promise.all([prepare(R, e, eye, t), blurred]).then(async () => { await quiet(R); p._sceneToCubeUV(e, .1, 100, t); await rest(); p._blur(t, 0, 0, blur); await rest(); p._applyPMREM(t); p._cleanup(t); });
  return { texture: t.texture, done, free: () => p.dispose() };
}
// The graphics chip gets the programs for all surfaces of a scene ready, one kind after the other, and the page is free in between.
async function prepare(R, scene, cam, to, part = scene) {
  const all = [], seen = new Set(), list = [];
  part.traverse(o => { if (!o.material) return; const k = [[o.material].flat().map(m => m.uuid), o.isInstancedMesh, !!o.instanceColor, o.receiveShadow, Object.keys(o.geometry.attributes)].join(); if (!seen.has(k)) { seen.add(k); list.push(o); } });
  for (const o of list) { R.setRenderTarget(to); all.push(R.compileAsync(o, cam, scene)); R.setRenderTarget(null); await rest(); }
  return Promise.all(all);
}
// Waits until the graphics chip has done all it was asked for so far. The page is free meanwhile; a direct question would make it stand still.
async function quiet(R) {
  const g = R.getContext(); if (!g.fenceSync) return; const s = g.fenceSync(g.SYNC_GPU_COMMANDS_COMPLETE, 0); g.flush();
  for (let i = 0; i < 120 && !g.isContextLost() && g.getSyncParameter(s, g.SYNC_STATUS) !== g.SIGNALED; i++) await new Promise(r => setTimeout(r, 4)); g.deleteSync(s);
}
export async function makeDisk(canvas, opt = {}) {
  // a canvas that has its size before it is drawn on is made only once
  const box = document.querySelector('#still'), w0 = box.clientWidth || innerWidth, h0 = box.clientHeight || innerHeight, dpr = Math.min(2, devicePixelRatio || 1, Math.sqrt(2.6e6 / (w0 * h0))); canvas.width = Math.ceil(w0 * dpr - .01); canvas.height = Math.ceil(h0 * dpr - .01);
  const R = new T.WebGLRenderer({ canvas, antialias: true, alpha: true, powerPreference: 'high-performance' });
  R.debug.checkShaderErrors = false; R.toneMapping = T.NeutralToneMapping; R.toneMappingExposure = 1;
  await rest(); const S = new T.Scene(), cam = new T.PerspectiveCamera(24, 1, .1, 80); cam.up.set(0, 0, 1);
  const dev = new T.Group(); S.add(dev);

  // Studio: a dark room with soft panels. The disk and the arms each get their own.
  const lights = [], studio = (low, top, panels, blur) => {
    const e = new T.Scene();
    e.add(new T.Mesh(new T.SphereGeometry(30, 48, 24), new T.ShaderMaterial({
      side: T.BackSide, uniforms: { a: { value: V(...low) }, b: { value: V(...top) } },
      vertexShader: 'varying vec3 p; void main() { p = normalize(position); gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.); }',
      fragmentShader: 'uniform vec3 a, b; varying vec3 p; void main() { gl_FragColor = vec4(mix(a, b, smoothstep(.1, 1., p.z * .5 + .5)), 1.); }',
    })));
    for (const [w, h, x, y, z, c, i] of panels) { const o = new T.Mesh(new T.PlaneGeometry(w, h), new T.MeshBasicMaterial({ color: new T.Color(c).multiplyScalar(i), side: T.DoubleSide })); o.position.set(x, y, z); o.up.set(0, 0, 1); o.lookAt(0, 0, 0); e.add(o); }
    const l = lightOf(R, e, blur); lights.push(l); return l.texture;
  };
  const room = studio([.006, .004, .010], [.075, .055, .105], [[14, 3, -5, 11, 9, '#d9c8f2', .42], [3, 9, -12, 0, 4, '#c9b2ee', .5]], .04);
  S.environment = studio([.02, .016, .028], [.50, .47, .56], [[7, 3, -5, 8, 7, '#ffffff', 2.6], [3, 5, 9, 3, 4, '#d8c6ff', 1.7], [9, 1.6, 2, -11, 1.6, '#fff4ea', 2.4], [2, 7, -10, -2, 3, '#eadcff', 1.6]], .04);
  const sweepU = { uL: { value: [V(0, 0, 1), V(0, 0, 1), V(0, 0, 1)] }, uLc: { value: [new T.Vector4(.92, .84, 1.02, 90), new T.Vector4(.34, .24, .50, 34), new T.Vector4(.42, .37, .44, 130)] } }, lamps = [V(-.62, .62, .55), V(.75, .35, .5), V(.35, -.8, .55)];
  S.environmentIntensity = 1;

  const phys = (color, roughness, more) => new T.MeshPhysicalMaterial({ color, metalness: 1, roughness, ...more });
  const silver = phys('#c6c2cd', .34), satin = phys('#8f8899', .38, { envMap: room, envMapIntensity: 1.6 }), bright = phys('#f4f1f8', .18), black = phys('#1c1822', .45), ceramic = new T.MeshPhysicalMaterial({ color: '#0b0810', roughness: .3, metalness: .2 });

  await rest();
  /* ---------- platters ---------- */
  const R0 = 1.0, R1 = 3.0, H = .07, GAP = .5, Z = [0, -GAP, -GAP * 2];
  const mirror = { uMirror: { value: null }, uRes: { value: new T.Vector2(1, 1) } }, uTurn = { value: 0 };
  const U = Z.map((_, i) => ({ ...mirror, uTurn, uArc: { value: Array.from({ length: MAX }, () => new T.Vector4()) }, uCol: { value: Array.from({ length: MAX }, () => new T.Vector4()) }, uData: { value: 1 }, uMir: { value: i ? 0 : 1 }, uDim: { value: 1 } }));
  const spin = [], plat = [], lower = [];
  const profile = (r0, r1, h, c) => turn([[r0 + c, -h / 2], [r0, -h / 2 + c], [r0, h / 2 - c], [r0 + c, h / 2], [r1 - c, h / 2], [r1, h / 2 - c], [r1, -h / 2 + c], [r1 - c, -h / 2], [r0 + c, -h / 2]], [1, 0, 1, 2, 1, 0, 1, 0]);
  const bodyGeo = profile(R0, R1, H, .018), faceGeo = flat(R0 + .018, R1 - .018);
  Z.forEach((z, i) => {
    const g = new T.Group(), s = new T.Group(); g.position.z = z; g.add(s); dev.add(g); spin.push(s); plat.push(g);
    const edge = phys('#e9e4ef', .2), under = phys('#6b6078', .3, { envMap: room });
    s.add(new T.Mesh(bodyGeo, [under, edge]));
    const m = phys('#b3a6c4', .13, { envMap: room });
    m.onBeforeCompile = sh => {
      Object.assign(sh.uniforms, sweepU, U[i]);
      sh.vertexShader = 'attribute vec2 pol; varying vec2 vPol; varying vec3 vTan;\n' + sh.vertexShader.replace('#include <begin_vertex>', '#include <begin_vertex>\nvPol = pol; vTan = normalize(normalMatrix * vec3(-position.y, position.x, 0.));');
      sh.fragmentShader = SWEEP + LIGHT + 'uniform float uDim;\n' + sh.fragmentShader
        .replace('#include <opaque_fragment>', `vec3 sw = sweep(normalize(vNormal), normalize(vViewPosition)) * uDim; outgoingLight += sw * vec3(.90, .84, .98);
          vec4 mir = texture2D(uMirror, gl_FragCoord.xy / uRes) * uMir; outgoingLight = mix(outgoingLight, mir.rgb * vec3(.66, .60, .74), mir.a * .86);
          vec3 wr = written(min(1., dot(sw, vec3(.5)))); outgoingLight = outgoingLight * (1. - .72 * bed) + wr * uDim;\n#include <opaque_fragment>`);
    };
    const f = new T.Mesh(faceGeo, m); f.position.z = H / 2; s.add(f); if (i) lower.push({ U: U[i], mats: [edge, under, m] });
  });
  const TOP = H / 2;

  // the same light on the turned metal of the hub
  satin.onBeforeCompile = sh => {
    Object.assign(sh.uniforms, sweepU);
    sh.vertexShader = 'varying vec3 vTan;\n' + sh.vertexShader.replace('#include <begin_vertex>', '#include <begin_vertex>\nvTan = normalize(normalMatrix * vec3(-position.y, position.x, 0.));');
    sh.fragmentShader = SWEEP + sh.fragmentShader.replace('#include <opaque_fragment>', 'outgoingLight += sweep(normalize(vNormal), normalize(vViewPosition)) * .8;\n#include <opaque_fragment>');
  };

  await rest();
  /* ---------- the hub ---------- */
  const hub = new T.Group(); hub.position.z = TOP; spin[0].add(hub);
  hub.add(new T.Mesh(turn([[.30, .10], [.32, .13], [.86, .13], [.89, .10], [.89, .075], [.90, .06], [1.05, .06], [1.07, .04], [1.07, 0]], [1, 0, 1, 0, 1, 0, 1, 0]), [satin, bright]));
  hub.add(new T.Mesh(turn([[0, .05], [.24, .05], [.26, .06], [.30, .06], [.30, .10]], [0, 1, 0, 0]), [black, silver]));
  {
    const star = new T.Shape(); for (let i = 0; i <= 60; i++) { const a = i / 60 * TAU, r = .047 + .009 * Math.cos(a * 6); star[i ? 'lineTo' : 'moveTo'](Math.cos(a) * r, Math.sin(a) * r); }
    const head = turn([[0, .045], [.085, .045], [.105, .03], [.108, 0]], [0, 1, 0], 40), hole = new T.ShapeGeometry(star), dark = new T.MeshBasicMaterial({ color: '#07040b' });
    for (let i = 0; i < 6; i++) { const a = i / 6 * TAU, g = new T.Group(); g.position.set(Math.cos(a) * .6, Math.sin(a) * .6, .13); g.rotation.z = a * 2.3; g.add(new T.Mesh(head, [silver, bright])); const h = new T.Mesh(hole, dark); h.position.z = .0465; g.add(h); hub.add(g); }
  }
  for (const i of [1, 2]) { const m = phys('#b9adc8', .3, { envMapIntensity: .5 }), c = new T.Mesh(turn([[1.0, H / 2], [1.0, GAP - H / 2 - .02], [1.02, GAP - H / 2], [1.10, GAP - H / 2], [1.12, GAP - H / 2 - .02], [1.12, H / 2]], [0, 1, 0, 1, 0]), [m, bright]); plat[i].add(c); lower[i - 1].mats.push(m); }

  await rest();
  /* ---------- the arms ---------- */
  const D = 3.92, L = 3.27, PIV = (opt.pivot ?? -52) * DEG, pivot = new T.Group(); pivot.position.set(Math.cos(PIV) * D, Math.sin(PIV) * D, 0);
  const reach = r => Math.acos(clamp((D * D + L * L - r * r) / (2 * D * L), -1, 1));            // turn of the arm that puts its head at radius r
  const HEAD = PIV - Math.acos((D * D + 2.2 * 2.2 - L * L) / (2 * D * 2.2));                      // where the heads are, seen from the middle
  const alu = (color, more) => {
    const m = phys(color, .36, more);
    m.onBeforeCompile = sh => {
      sh.vertexShader = 'varying vec3 vLoc;\n' + sh.vertexShader.replace('#include <begin_vertex>', '#include <begin_vertex>\nvLoc = position;');
      sh.fragmentShader = 'varying vec3 vLoc;\n' + sh.fragmentShader.replace('#include <opaque_fragment>', 'float gr = fract(sin(floor(vLoc.y * 170.) * 12.9898) * 43758.5453) - .5; outgoingLight *= (.34 + .78 * smoothstep(-.3, 2.3, vLoc.x)) * (1. + .10 * gr * (1. - smoothstep(.4, 1.4, fwidth(vLoc.y * 170.))));\n#include <opaque_fragment>');
    };
    return m;
  };
  const armShape = (() => {
    const s = new T.Shape(), a = 2.18;                                                           // along +x from the pivot
    s.moveTo(-.36, -.36); s.bezierCurveTo(-.1, -.56, .25, -.5, .62, -.33); s.lineTo(a, -.115); s.quadraticCurveTo(a + .05, -.11, a + .05, -.06); s.lineTo(a + .05, .06); s.quadraticCurveTo(a + .05, .11, a, .115); s.lineTo(.62, .33); s.bezierCurveTo(.25, .5, -.1, .56, -.36, .36); s.bezierCurveTo(-.56, .2, -.56, -.2, -.36, -.36);
    const w = new T.Path(); w.moveTo(.72, -.185); w.lineTo(1.62, -.068); w.quadraticCurveTo(1.68, 0, 1.62, .068); w.lineTo(.72, .185); w.quadraticCurveTo(.60, .19, .60, .10); w.lineTo(.60, -.10); w.quadraticCurveTo(.60, -.19, .72, -.185); s.holes.push(w);
    return s;
  })();
  const armGeo = new T.ExtrudeGeometry(armShape, { depth: .07, bevelEnabled: true, bevelSize: .014, bevelThickness: .014, bevelSegments: 3, curveSegments: 18 });
  const loadGeo = drop => {                                                                       // thin steel from the arm down to the platter
    const s = new T.Shape(), e = 1.30; s.moveTo(.17, -.106); s.lineTo(.26, -.104); s.lineTo(1.10, -.036); s.lineTo(1.16, -.046); s.lineTo(1.26, -.046); s.lineTo(1.27, -.014); s.lineTo(e + .05, -.010); s.lineTo(e + .05, .010); s.lineTo(1.27, .014); s.lineTo(1.26, .046); s.lineTo(1.16, .046); s.lineTo(1.10, .036); s.lineTo(.26, .104); s.lineTo(.17, .106); s.closePath();
    const h = new T.Path(); h.moveTo(.36, -.056); h.lineTo(.74, -.026); h.lineTo(.74, .026); h.lineTo(.36, .056); h.closePath(); s.holes.push(h);
    const g = new T.ExtrudeGeometry(s, { depth: .012, bevelEnabled: true, bevelSize: .004, bevelThickness: .003, bevelSegments: 1 }); g.rotateY(Math.asin(drop / 1.3)); return g;
  };
  const arms = {};
  function arm(name, h, color) {                                                                  // h = height over the platter
    const g = new T.Group(), body = new T.Mesh(armGeo, [alu('#221b2b'), bright]); body.position.z = h; g.add(body);
    const load = new T.Mesh(loadGeo(h - .018 - .05), [phys('#e6e2ec', .2), bright]); load.position.set(2.0, 0, h - .018); g.add(load);
    const sl = new T.Mesh(new T.BoxGeometry(.10, .082, .036), ceramic); sl.position.set(L - .05, 0, .026); g.add(sl);
    const lamp = new T.Mesh(new T.BoxGeometry(.018, .1, .012), new T.MeshBasicMaterial({ color, toneMapped: false })); lamp.position.set(L + .004, 0, .02); g.add(lamp);
    const beam = new T.ShaderMaterial({ uniforms: { c: { value: new T.Color(color) }, on: { value: .5 }, t: { value: -1 } }, transparent: true, toneMapped: false, vertexShader: 'varying vec2 u; void main() { u = uv; gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.); }', fragmentShader: 'uniform vec3 c; uniform float on, t; varying vec2 u; void main() { float p = exp(-pow((u.x - t) / .10, 2.)); gl_FragColor = vec4(c * (.55 * on + 1.3 * p) + vec3(.4) * p, .25 + .75 * max(on, p)); }' });
    const line = new T.Mesh(new T.PlaneGeometry(1.48, .017), beam); line.position.set(1.31, .245, h + .0855); line.rotation.z = -.139; g.add(line);
    const c = document.createElement('canvas'); c.width = c.height = 128; const x = c.getContext('2d'); x.font = `600 118px 'Albert Sans', sans-serif`; x.textAlign = 'center'; x.textBaseline = 'middle'; x.fillStyle = color; x.fillText(name.toUpperCase(), 64, 70);   // index.html carries these two letters
    const tx = new T.CanvasTexture(c); tx.anisotropy = 8; const letter = new T.Mesh(new T.PlaneGeometry(.17, .17), new T.MeshBasicMaterial({ map: tx, transparent: true, depthWrite: false, toneMapped: false })); letter.position.set(1.94, 0, h + .0857); letter.rotation.z = PI; g.add(letter);
    arms[name] = { g, lamp, beam: beam.uniforms, r: 3.25 };
    return g;
  }
  const up = new T.Group(); up.position.z = TOP; pivot.add(up); up.add(arm('a', .13, COLORS.a), arm('b', .30, COLORS.b));
  await rest();
  // the bearing they share, and the arms that belong to the lower platters
  const post = new T.Group(); up.add(post);
  post.add(new T.Mesh(turn([[0, .50], [.10, .50], [.12, .48], [.12, .455], [.27, .455], [.30, .43], [.30, -1.6]], [0, 1, 0, 0, 1, 0]), [silver, bright]));
  const low = new T.Group(); pivot.add(low); for (const z of [-GAP / 2 - .04, -GAP * 1.5 - .04]) { const m = new T.Mesh(armGeo, [alu('#221b2b', { envMapIntensity: .55 }), phys('#cfc6da', .25, { envMapIntensity: .6 })]); m.position.z = z; low.add(m); }
  dev.add(pivot);
  const mirrored = new T.Group(); mirrored.scale.z = -1; mirrored.position.copy(pivot.position); mirrored.position.z = TOP; dev.add(mirrored);
  const twin = {}; for (const n of 'ab') { twin[n] = arms[n].g.clone(); mirrored.add(twin[n]); } mirrored.add(post.clone());
  mirrored.traverse(o => o.layers.set(1));

  // light of the head on the surface
  const spot = {}; {
    const c = document.createElement('canvas'); c.width = c.height = 128; const g = c.getContext('2d'), q = g.createRadialGradient(64, 64, 0, 64, 64, 64); q.addColorStop(0, 'rgba(255,255,255,1)'); q.addColorStop(.18, 'rgba(255,255,255,.42)'); q.addColorStop(.5, 'rgba(255,255,255,.09)'); q.addColorStop(1, 'rgba(255,255,255,0)'); g.fillStyle = q; g.fillRect(0, 0, 128, 128);
    const t = new T.CanvasTexture(c); for (const n of 'ab') { const m = new T.Mesh(new T.PlaneGeometry(.7, .7), new T.MeshBasicMaterial({ map: t, color: COLORS[n], transparent: true, depthWrite: false, blending: T.AdditiveBlending, toneMapped: false })); m.position.z = TOP + .01; m.renderOrder = 3; dev.add(m); spot[n] = m; }
  }

  /* ---------- state ---------- */
  const PER = (opt.per ?? 6) * DEG, st = { now: 0, turn: 0, open: 0, away: 0, tilt: 0 }, out = V(Math.cos(PIV), Math.sin(PIV), 0), home = pivot.position.clone();
  const RAD = { a: 2.48, b: 2.02 };
  let rt = null, warmed = null;
  const api = {
    R, S, cam, dev, arms, spot, plat, st, PER, HEAD, RAD, TOP, U, spin, pivot,
    // light on platter i: [{ from, to, r, half, color, w }], from and to as angles
    rings(i, list) { const { uArc, uCol } = U[i]; for (let k = 0; k < MAX; k++) { const s = list[k], a = uArc.value[k], c = uCol.value[k]; if (!s) { a.w = 0; continue; } const q = new T.Color(s.color); a.set(s.from, s.to, s.r, s.w ?? 1); c.set(q.r, q.g, q.b, s.half ?? .075); } },
    // the angle of a moment, given that st.now is under the heads
    angle(ms) { return HEAD - (st.now - ms) * PER; },
    // one drawn dot is one dot of the screen, so the browser never has to stretch the picture
    size(w, h, dpr) { const W = Math.ceil(w * dpr - .01), HH = Math.ceil(h * dpr - .01); if (rt && rt.width === W && rt.height === HH) return; if (canvas.width !== W || canvas.height !== HH) R.setSize(W, HH, false); canvas.style.width = W / dpr + 'px'; canvas.style.height = HH / dpr + 'px'; rt?.dispose(); rt = new T.WebGLRenderTarget(W, HH, { samples: 4, type: T.HalfFloatType }); mirror.uMirror.value = rt.texture; mirror.uRes.value.set(W, HH); cam.aspect = w / h; cam.updateProjectionMatrix(); },
    // the right edge of platter i when the stack is open that far
    edge(i, open) { return dev.localToWorld(V(R1, 0, Z[i] - open * i)); },
    point(a, r, i = 0) { return dev.localToWorld(V(Math.cos(a) * r, Math.sin(a) * r, plat[i].position.z + TOP)); },
    // the graphics chip gets its programs ready in the background, and the page can be read and scrolled meanwhile
    warm() { return warmed ||= ready(); },
    render() {
      for (const s of spin) s.rotation.z = -st.turn; uTurn.value = -st.turn;
      pivot.position.copy(home).addScaledVector(out, st.away * 9); mirrored.position.set(pivot.position.x, pivot.position.y, TOP); pivot.visible = mirrored.visible = st.away < .98;
      const lit = clamp(st.open / .9, 0, 1); for (const l of lower) { l.U.uDim.value = .4 + .55 * lit; l.mats.forEach((m, i) => { m.envMapIntensity = [.55, .5, .5, .5][i] + [.45, .4, .5, .4][i] * lit; }); }
      for (const n of 'ab') {
        const A = arms[n], t = PIV + PI + reach(A.r); A.g.rotation.z = t; twin[n].rotation.z = t;
        const s = spot[n], hx = pivot.position.x + Math.cos(t) * (L + .01), hy = pivot.position.y + Math.sin(t) * (L + .01); s.position.x = hx; s.position.y = hy;
      }
      low.rotation.z = PIV + PI + reach(2.62);
      cam.updateMatrixWorld(); lamps.forEach((l, i) => { const a = st.tilt * [1, .7, 1.2][i], c = Math.cos(a), s = Math.sin(a); sweepU.uL.value[i].set(l.x * c - l.y * s, l.x * s + l.y * c, l.z).normalize().transformDirection(cam.matrixWorldInverse); });
      plat[1].position.z = Z[1] - st.open; plat[2].position.z = Z[2] - st.open * 2;
      const bg = R.getClearAlpha(); R.setClearColor(0, 0); cam.layers.set(1); R.setRenderTarget(rt); R.clear(); R.render(S, cam); R.setRenderTarget(null); cam.layers.set(0); R.render(S, cam);
    },
  };
  async function ready() {
    const to = rt || new T.WebGLRenderTarget(4, 4, { samples: 4, type: T.HalfFloatType });
    cam.updateMatrixWorld(); await Promise.race([Promise.all(lights.map(l => l.done)).then(() => prepare(R, S, cam, to, mirrored)).then(() => prepare(R, S, cam, null)), new Promise(r => setTimeout(r, 4000))]); lights.forEach(l => l.free()); await quiet(R);
    for (const p of [...R.info.programs]) { p.getUniforms(); p.getAttributes(); await rest(); }   // asked here one by one, so that the first picture is quick
  }
  api.warm().catch(() => {}); return api;
}
