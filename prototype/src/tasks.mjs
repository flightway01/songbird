// eval: auto-graded tasks built from each repo's own code. Deterministic for a given seed.
import { basename, extname } from 'node:path';
import { listFiles } from './walk.mjs';
import { stripThink } from './models.mjs';
import { topDir } from './map.mjs';

export const KINDS = ['build', 'verify', 'research'];
export const WINDOW = 30;
const LETTERS = 'ABCDEFGH';

// ------------------------------------------------------------------ deterministic randomness
export function hashString(s) {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) { h ^= s.charCodeAt(i); h = Math.imul(h, 16777619); }
  return h >>> 0;
}
export function rng(seed) {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}
export function shuffle(arr, rand) {
  const a = arr.slice();
  for (let i = a.length - 1; i > 0; i--) { const j = Math.floor(rand() * (i + 1)); [a[i], a[j]] = [a[j], a[i]]; }
  return a;
}

// ------------------------------------------------------------------ line helpers
export function isComment(line) {
  const t = line.trim();
  return /^(\/\/|#|\/\*|\*|--|<!--|"""|''')/.test(t);
}
const isCode = (l) => l.trim() !== '' && !isComment(l);

/** Candidate windows (start indices) of a file, in shuffled order. */
function windows(lines, rand, tries = 4) {
  if (lines.length < WINDOW) return [];
  const starts = new Set();
  for (let k = 0; k < tries; k++) starts.add(Math.floor(rand() * (lines.length - WINDOW + 1)));
  return [...starts].filter((s) => lines.slice(s, s + WINDOW).filter(isCode).length >= 15);
}

// ------------------------------------------------------------------ build: fill the missing line
export function buildTarget(win, rand) {
  const counts = new Map();
  for (const l of win) counts.set(l.trim(), (counts.get(l.trim()) || 0) + 1);
  const cands = [];
  for (let i = 10; i < 20; i++) {
    const t = win[i].trim();
    if (t.length < 25 || t.length > 100) continue;
    if (isComment(win[i]) || /^[\W_]+$/.test(t)) continue;
    if (!t.includes('(') && !t.includes('=')) continue;
    if (counts.get(t) !== 1) continue;
    cands.push(i);
  }
  return cands.length ? cands[Math.floor(rand() * cands.length)] : -1;
}

export function normalizeLine(s) {
  let t = stripThink(s);
  t = t.replace(/^```[^\n]*\n?/gm, '').replace(/```/g, '').replace(/`/g, '');
  return t.trim().replace(/\s+/g, ' ');
}

export function editSimilarity(a, b) {
  if (a === b) return 1;
  const m = a.length, n = b.length;
  if (!m || !n) return 0;
  let prev = Array.from({ length: n + 1 }, (_, j) => j);
  for (let i = 1; i <= m; i++) {
    const cur = [i];
    for (let j = 1; j <= n; j++) cur[j] = Math.min(prev[j] + 1, cur[j - 1] + 1, prev[j - 1] + (a[i - 1] === b[j - 1] ? 0 : 1));
    prev = cur;
  }
  return Math.round((1 - prev[n] / Math.max(m, n)) * 1000) / 1000;
}

function makeBuild(repoName, f, start, idx, lang) {
  const win = f.lines.slice(start, start + WINDOW);
  const shown = win.map((l, i) => (i === idx ? '<<MISSING LINE>>' : l)).join('\n');
  return {
    prompt: `This is a 30-line excerpt from ${f.path} in the ${repoName} repository (${lang}). One line has been replaced with <<MISSING LINE>>.\n\n${shown}\n\nWrite the missing line exactly as it appears in the original file.\nAnswer format: reply with only the missing line of code on one line, no explanation, no code fences.`,
    answer: win[idx].trim(),
    meta: { file: f.path, line: start + idx + 1 },
  };
}

// ------------------------------------------------------------------ verify: find the planted bug
export const MUTATIONS = [
  { name: '=== -> !==', re: /===/, to: '!==' },
  { name: '!== -> ===', re: /!==/, to: '===' },
  { name: '== -> !=', re: /(?<![=!<>])==(?!=)/, to: '!=' },
  { name: '!= -> ==', re: /!=(?!=)/, to: '==' },
  { name: '< -> <=', re: / < /, to: ' <= ' },
  { name: '<= -> <', re: / <= /, to: ' < ' },
  { name: '> -> >=', re: / > /, to: ' >= ' },
  { name: '>= -> >', re: / >= /, to: ' > ' },
  { name: '&& -> ||', re: / && /, to: ' || ' },
  { name: '|| -> &&', re: / \|\| /, to: ' && ' },
  { name: '+ 1 -> - 1', re: /\+ 1\b/, to: '- 1' },
  { name: '- 1 -> + 1', re: /- 1\b/, to: '+ 1' },
  { name: 'true -> false', re: /\btrue\b/, to: 'false' },
  { name: 'false -> true', re: /\bfalse\b/, to: 'true' },
];

export function mutationCandidates(win) {
  const out = [];
  for (let i = 0; i < win.length; i++) {
    const l = win[i];
    if (!isCode(l) || /["'`]/.test(l)) continue;
    for (const m of MUTATIONS) if (m.re.test(l)) out.push({ i, m });
  }
  return out;
}

function makeVerify(repoName, f, start, pick, lang) {
  const win = f.lines.slice(start, start + WINDOW);
  const mutated = win.slice();
  mutated[pick.i] = win[pick.i].replace(pick.m.re, pick.m.to);
  const width = String(WINDOW).length;
  const shown = mutated.map((l, i) => `${String(i + 1).padStart(width, ' ')} | ${l}`).join('\n');
  return {
    prompt: `This is a 30-line excerpt from ${f.path} in the ${repoName} repository (${lang}). Exactly one line has had a single operator or literal changed, which introduces a bug.\n\n${shown}\n\nWhich line number contains the planted bug?\nAnswer format: reply with only the line number (1-30), nothing else.`,
    answer: String(pick.i + 1),
    meta: { file: f.path, line: start + pick.i + 1, mutation: pick.m.name, original: win[pick.i].trim(), mutated: mutated[pick.i].trim() },
  };
}

// ------------------------------------------------------------------ research: which file defines this
export const normName = (s) => String(s).toLowerCase().replace(/[^a-z0-9]/g, '');

export function researchSymbols(symbols) {
  const files = new Map();
  for (const s of symbols) {
    if (!files.has(s.name)) files.set(s.name, new Map());
    if (!files.get(s.name).has(s.file)) files.get(s.name).set(s.file, s);
  }
  const out = [];
  for (const [name, byFile] of files) {
    if (name.length < 6 || byFile.size !== 1) continue;
    const s = [...byFile.values()][0];
    const nb = normName(basename(s.file, extname(s.file)));
    const ns = normName(name);
    if (!nb || !ns || nb.includes(ns) || ns.includes(nb)) continue;
    out.push(s);
  }
  return out.sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
}

const KIND_WORDS = { fn: 'function', type: 'type (struct, enum or trait)', function: 'function', class: 'class', def: 'function', func: 'function', const: 'exported constant' };

function makeResearch(repoName, sym, allPaths, rand, profile) {
  const ext = extname(sym.file);
  const others = allPaths.filter((p) => p !== sym.file);
  const same = shuffle(others.filter((p) => extname(p) === ext), rand);
  const diff = shuffle(others.filter((p) => extname(p) !== ext), rand);
  const decoys = [...same, ...diff].slice(0, 7);
  if (decoys.length < 7) return null;
  const options = shuffle([sym.file, ...decoys], rand);
  const answer = LETTERS[options.indexOf(sym.file)];
  const ctx = profile
    ? `Repository summary: ${profile.summary}\nAreas:\n${(profile.areas || []).map((a) => `- ${a.path}: ${a.purpose}`).join('\n')}\n\n`
    : '';
  return {
    prompt: `${ctx}In the ${repoName} repository, which file defines the ${KIND_WORDS[sym.kind] || 'symbol'} \`${sym.name}\`?\n\n${options.map((p, i) => `${LETTERS[i]}) ${p}`).join('\n')}\n\nAnswer format: reply with only the letter (A-H), nothing else.`,
    answer,
    meta: { file: sym.file, line: sym.line, symbol: sym.name, options },
  };
}

// ------------------------------------------------------------------ graders
export function grade(task, reply) {
  const raw = String(reply ?? '');
  const clean = stripThink(raw);
  if (task.kind === 'build') {
    const got = normalizeLine(raw);
    const want = task.answer.trim().replace(/\s+/g, ' ');
    return { read: got, pass: got === want, similarity: editSimilarity(got, want) };
  }
  if (task.kind === 'verify') {
    const m = clean.match(/\d+/);
    const got = m ? String(Number(m[0])) : null;
    return { read: got, pass: got === task.answer };
  }
  if (task.kind === 'research') {
    const m = clean.match(/\b([A-H])\b/);
    const got = m ? m[1] : null;
    return { read: got, pass: got === task.answer };
  }
  throw new Error(`unknown kind ${task.kind}`);
}

// ------------------------------------------------------------------ generation
const LANG_BY_EXT = { rs: 'Rust', ts: 'TypeScript', tsx: 'TypeScript', js: 'JavaScript', mjs: 'JavaScript', jsx: 'JavaScript', py: 'Python', go: 'Go', java: 'Java', kt: 'Kotlin', swift: 'Swift', rb: 'Ruby', c: 'C', h: 'C', cpp: 'C++', cs: 'C#', php: 'PHP' };

/**
 * Generate tasks for one repo. `files` are walk results (with text); `repoMap` is the map.json entry
 * (symbols, profile). Returns {tasks, shortfall:{kind: missing}}.
 */
export function generateForRepo(repoName, files, repoMap, { seed = 1, perCell = 8 } = {}) {
  const tasks = [];
  const shortfall = {};
  const src = files.filter((f) => f.source).map((f) => ({ ...f, lines: f.text.split('\n') }));
  for (const kind of KINDS) {
    const rand = rng(hashString(`${seed}|${repoName}|${kind}`));
    const made = [];
    if (kind === 'research') {
      const syms = shuffle(researchSymbols(repoMap?.symbols || []), rand);
      const allPaths = (repoMap?.files || files).filter((f) => f.source ?? true).map((f) => f.path);
      const usedFiles = new Set();
      for (const pass of [0, 1]) {
        for (const s of syms) {
          if (made.length >= perCell) break;
          if (made.some((t) => t.meta.symbol === s.name)) continue;
          if (pass === 0 && usedFiles.has(s.file)) continue;
          const t = makeResearch(repoName, s, allPaths, rand, repoMap?.profile);
          if (!t) continue;
          usedFiles.add(s.file);
          made.push(t);
        }
      }
    } else {
      for (const f of shuffle(src, rand)) {
        if (made.length >= perCell) break;
        const lang = LANG_BY_EXT[f.ext] || f.ext;
        for (const start of windows(f.lines, rand)) {
          const win = f.lines.slice(start, start + WINDOW);
          if (kind === 'build') {
            const idx = buildTarget(win, rand);
            if (idx >= 0) { made.push(makeBuild(repoName, f, start, idx, lang)); break; }
          } else {
            const cands = mutationCandidates(win);
            if (cands.length) { made.push(makeVerify(repoName, f, start, cands[Math.floor(rand() * cands.length)], lang)); break; }
          }
        }
      }
    }
    made.forEach((t, i) => tasks.push({ id: `${repoName}:${kind}:${i + 1}`, repo: repoName, kind, area: topDir(t.meta.file), ...t }));
    if (made.length < perCell) shortfall[kind] = perCell - made.length;
  }
  return { tasks, shortfall };
}

export function runEval(config, map, { log = console.log } = {}) {
  const out = { createdAt: new Date().toISOString(), seed: config.seed, tasksPerCell: config.tasksPerCell, shortfall: {}, tasks: [] };
  for (const r of map.repos) {
    if (r.error) continue;
    const { files } = listFiles(r.root);
    const { tasks, shortfall } = generateForRepo(r.name, files, r, { seed: config.seed, perCell: config.tasksPerCell });
    out.tasks.push(...tasks);
    if (Object.keys(shortfall).length) out.shortfall[r.name] = shortfall;
    const counts = Object.fromEntries(KINDS.map((k) => [k, tasks.filter((t) => t.kind === k).length]));
    log(`${r.name}: ${JSON.stringify(counts)}${Object.keys(shortfall).length ? ` shortfall ${JSON.stringify(shortfall)}` : ''}`);
  }
  return out;
}
