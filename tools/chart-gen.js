// Regenerates the two route-chart drawings (wide and tall) and writes them into site/index.html.
// Run from anywhere:  node tools/chart-gen.js
// Change the repos, the routes or the geometry here, run it, and the page is updated. Nothing else reads this file.
const fs = require('fs');
const path = require('path');

const f = n => +n.toFixed(1);
const GAP = 2.4; // distance between neighbouring routes inside the bundle

const repos = ['payments-api', 'web-app', 'infra', 'data-jobs'];

// One entry per route, in bundle order (top to bottom on the wide chart, left to right on the tall one).
// r = repo index, d = destination, s = sample-task number (matches data-route in the task list).
// Slots 0..9 end at "Your machines" (two per machine), slots 10..13 end at the frontier model.
const slots = [
  { r: 1, d: 'own' }, { r: 0, d: 'own' }, { r: 2, d: 'own', s: 3 }, { r: 0, d: 'own' }, { r: 3, d: 'own' },
  { r: 1, d: 'own', s: 1 }, { r: 2, d: 'own' }, { r: 0, d: 'own' }, { r: 1, d: 'own' }, { r: 2, d: 'own' },
  { r: 0, d: 'frontier', s: 2 }, { r: 3, d: 'frontier', s: 4 }, { r: 1, d: 'frontier' }, { r: 3, d: 'frontier' },
];
const perRepo = repos.map((_, ri) => slots.map((s, k) => ({ ...s, k })).filter(s => s.r === ri));

const routeEl = r =>
  `<path class="route ${r.d}"${r.s ? ` data-route="${r.s}"` : ''} data-from="${repos[r.r]}" data-hit="${r.d === 'own' ? Math.floor(r.k / 2) : 'f'}" pathLength="1" style="--i:${r.k}" d="${r.p}"/>`;
const squares = (pts, size) =>
  pts.map(([x, y], i) => `<rect${i < 5 ? ` data-n="${i}"` : ''} x="${f(x - size / 2)}" y="${f(y - size / 2)}" width="${size}" height="${size}"/>`).join('');
const links = (pts, edges) =>
  edges.map(([a, b]) => `<line x1="${pts[a][0]}" y1="${pts[a][1]}" x2="${pts[b][0]}" y2="${pts[b][1]}"/>`).join('');

function wide() {
  const W = 1200, H = 372, FS = 21, S = 14;
  const repoY = [50, 148, 246, 344];
  const sx = 186, wx0 = 560, wx1 = 640, mid = 190, by0 = mid - 13 * GAP / 2;
  // Five machines receive routes (two each, zigzag column); two more sit idle in the pool.
  const M = [[972, 34], [1004, 62], [972, 90], [1004, 118], [972, 146]];
  const pool = [...M, [1042, 48], [1042, 104]];
  const edges = [[0, 1], [1, 2], [2, 3], [3, 4], [1, 5], [1, 6], [3, 6], [5, 6]];
  const far = { cx: 968, cy: 336, r: 17 };

  const routes = [];
  perRepo.forEach((list, ri) => list.forEach((s, j) => {
    const sy = repoY[ri] - 7 + (j - (list.length - 1) / 2) * 5;
    const by = by0 + s.k * GAP;
    let ex, ey;
    if (s.d === 'own') { const m = M[Math.floor(s.k / 2)]; ex = m[0] - S / 2; ey = m[1] + (s.k % 2 ? 2.6 : -2.6); }
    else { ex = far.cx - far.r - 1; ey = far.cy + (s.k - 10 - 1.5) * 4.2; }
    const c1 = (wx0 - sx) * 0.55, c2 = (ex - wx1) * 0.55;
    const p = `M${sx} ${f(sy)}C${f(sx + c1)} ${f(sy)} ${f(wx0 - c1)} ${f(by)} ${wx0} ${f(by)}L${wx1} ${f(by)}C${f(wx1 + c2)} ${f(by)} ${f(ex - c2)} ${f(ey)} ${f(ex)} ${f(ey)}`;
    routes.push({ ...s, p });
  }));
  routes.sort((a, b) => a.k - b.k);

  const tY = by0 - 10;
  const repoText = repos.map((n, i) => `<text class="repo" x="0" y="${repoY[i]}">${n}</text>`).join('');
  return `<svg class="chart-wide" viewBox="0 0 ${W} ${H}" data-wx="600" aria-hidden="true" focusable="false" font-size="${FS}">
<g class="routes" fill="none" stroke-linecap="round">${routes.map(routeEl).join('')}</g>
<g class="labels">${repoText}
<path class="mark" d="M591 ${f(tY - 14)}h18l-9 14z"/><text class="router" x="600" y="${f(tY - 24)}" text-anchor="middle">Songbird</text>
<g class="mesh">${links(pool, edges)}</g><g class="node">${squares(pool, S)}</g><text class="dest own" x="965" y="186">Your machines</text>
<circle class="node" data-n="f" cx="${far.cx}" cy="${far.cy}" r="${far.r}"/><text class="dest frontier" x="998" y="${far.cy + 7}">Frontier model</text></g>
</svg>`;
}

function tall() {
  const W = 360, H = 500, FS = 16, S = 12;
  const cw = 10.4; // generous width of one mono character at this size, so routes never touch a label
  const L = [
    { x: 12, y: 30, a: 'start' },  // payments-api
    { x: 12, y: 74, a: 'start' },  // web-app
    { x: 348, y: 30, a: 'end' },   // infra
    { x: 348, y: 74, a: 'end' },   // data-jobs
  ];
  const wy0 = 236, wy1 = 286, bx0 = 180 - 13 * GAP / 2;
  const M = [[34, 418], [62, 392], [90, 418], [118, 392], [146, 418]];
  const pool = [...M, [62, 446], [118, 446]];
  const edges = [[0, 1], [1, 2], [2, 3], [3, 4], [0, 5], [2, 5], [2, 6], [4, 6], [5, 6]];
  const far = { cx: 288, cy: 400, r: 13 };

  const routes = [];
  perRepo.forEach((list, ri) => list.forEach((s, j) => {
    const lab = L[ri], w = repos[ri].length * cw;
    const sx = lab.a === 'start' ? lab.x + w + 10 : lab.x - w - 10;
    const sy = lab.y - 5 + (j - (list.length - 1) / 2) * 4;
    const bx = bx0 + s.k * GAP;
    let ex, ey;
    if (s.d === 'own') { const m = M[Math.floor(s.k / 2)]; ex = m[0] + (s.k % 2 ? 2.4 : -2.4); ey = m[1] - S / 2; }
    else { ex = far.cx + (s.k - 10 - 1.5) * 4.2; ey = far.cy - far.r - 1; }
    const dx = bx - sx;
    const p = `M${f(sx)} ${f(sy)}C${f(sx + dx * 0.9)} ${f(sy)} ${f(bx)} ${f(sy + (wy0 - sy) * 0.35)} ${f(bx)} ${wy0}L${f(bx)} ${wy1}C${f(bx)} ${f(wy1 + (ey - wy1) * 0.6)} ${f(ex)} ${f(ey - (ey - wy1) * 0.45)} ${f(ex)} ${f(ey)}`;
    routes.push({ ...s, p });
  }));
  routes.sort((a, b) => a.k - b.k);

  const tx = bx0 - 10, my = (wy0 + wy1) / 2;
  const repoText = repos.map((n, i) => `<text class="repo" x="${L[i].x}" y="${L[i].y}"${L[i].a === 'end' ? ' text-anchor="end"' : ''}>${n}</text>`).join('');
  return `<svg class="chart-tall" viewBox="0 0 ${W} ${H}" data-wy="${(wy0 + wy1) / 2}" aria-hidden="true" focusable="false" font-size="${FS}">
<g class="routes" fill="none" stroke-linecap="round">${routes.map(routeEl).join('')}</g>
<g class="labels">${repoText}
<path class="mark" d="M${f(tx - 13)} ${f(my - 9)}v18l13 -9z"/><text class="router" x="${f(tx - 19)}" y="${f(my + 6)}" text-anchor="end">Songbird</text>
<g class="mesh">${links(pool, edges)}</g><g class="node">${squares(pool, S)}</g><text class="dest own" x="12" y="484">Your machines</text>
<circle class="node" data-n="f" cx="${far.cx}" cy="${far.cy}" r="${far.r}"/><text class="dest frontier" x="${far.cx}" y="${far.cy + 40}" text-anchor="middle">Frontier model</text></g>
</svg>`;
}

const htmlPath = path.join(__dirname, '..', 'site', 'index.html');
const html = fs.readFileSync(htmlPath, 'utf8');
const block = /<svg class="chart-wide"[\s\S]*<\/svg>/;
if (!block.test(html)) throw new Error('Could not find the chart in site/index.html');
fs.writeFileSync(htmlPath, html.replace(block, () => wide() + '\n' + tall()));
console.log('Chart written to site/index.html');
