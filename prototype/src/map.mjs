// map: static facts for each repo + a short profile written by the mapper model (bounded loop).
import { existsSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { listFiles } from './walk.mjs';
import { ask } from './models.mjs';
import { repoNames } from './config.mjs';

const LANG = {
  rs: 'Rust', ts: 'TypeScript', tsx: 'TypeScript', js: 'JavaScript', mjs: 'JavaScript', jsx: 'JavaScript', py: 'Python',
  go: 'Go', java: 'Java', kt: 'Kotlin', swift: 'Swift', rb: 'Ruby', c: 'C', h: 'C', cpp: 'C++', cs: 'C#', php: 'PHP',
};

const VIS = String.raw`(?:pub(?:\([^)]*\))?\s+)?`;
export const SYMBOL_RULES = [
  { kind: 'fn', re: new RegExp(String.raw`^\s*${VIS}(?:default\s+)?(?:const\s+)?(?:async\s+)?(?:unsafe\s+)?(?:extern\s+"[^"]*"\s+)?fn\s+([A-Za-z_]\w*)`) },
  { kind: 'type', re: new RegExp(String.raw`^\s*${VIS}(?:struct|enum|trait)\s+([A-Za-z_]\w*)`) },
  { kind: 'function', re: /^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)/ },
  { kind: 'class', re: /^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?(?:public\s+|private\s+|final\s+)*class\s+([A-Za-z_$][\w$]*)/ },
  { kind: 'def', re: /^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)/ },
  { kind: 'func', re: /^\s*func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)/ },
  { kind: 'const', re: /^\s*export\s+const\s+([A-Za-z_$][\w$]*)\s*=/ },
];

export function extractSymbols(path, text) {
  const out = [];
  const lines = text.split('\n');
  for (let i = 0; i < lines.length; i++) {
    for (const r of SYMBOL_RULES) {
      const m = lines[i].match(r.re);
      if (m) { out.push({ name: m[1], kind: r.kind, file: path, line: i + 1 }); break; }
    }
  }
  return out;
}

export function topDir(path) {
  const i = path.indexOf('/');
  return i === -1 ? '.' : path.slice(0, i);
}

function readHead(abs, n) {
  try { return readFileSync(abs, 'utf8').split('\n').slice(0, n).join('\n'); } catch { return null; }
}

export function detectTestCommands(root, files) {
  const cmds = [];
  const paths = new Set(files.map((f) => f.path));
  const shallow = (name) => [...paths].filter((p) => (p === name || p.endsWith(`/${name}`)) && p.split('/').length <= 2);
  for (const p of shallow('package.json')) {
    try {
      const pkg = JSON.parse(readFileSync(join(root, p), 'utf8'));
      const dir = p.includes('/') ? `(in ${p.split('/')[0]}) ` : '';
      for (const s of Object.keys(pkg.scripts || {})) if (/test/i.test(s)) cmds.push(`${dir}${s === 'test' ? 'npm test' : `npm run ${s}`}`);
    } catch { /* ignore bad manifest */ }
  }
  for (const p of shallow('Cargo.toml')) cmds.push(p.includes('/') ? `(in ${p.split('/')[0]}) cargo test` : 'cargo test');
  for (const name of ['Justfile', 'justfile']) {
    const t = existsSync(join(root, name)) ? readHead(join(root, name), 2000) : null;
    if (t) for (const m of t.matchAll(/^([A-Za-z][\w-]*)[^\n:=]*:(?!=)/gm)) if (/test/i.test(m[1])) cmds.push(`just ${m[1]}`);
  }
  const mk = existsSync(join(root, 'Makefile')) ? readHead(join(root, 'Makefile'), 2000) : null;
  if (mk) for (const m of mk.matchAll(/^([A-Za-z][\w.-]*)\s*:(?!=)/gm)) if (/test/i.test(m[1])) cmds.push(`make ${m[1]}`);
  return [...new Set(cmds)];
}

export function staticFacts(root, name) {
  const { files, git } = listFiles(root);
  const languages = {};
  const dirs = {};
  const symbols = [];
  for (const f of files) {
    const d = topDir(f.path);
    dirs[d] = (dirs[d] || 0) + 1;
    if (f.source) {
      const l = LANG[f.ext];
      languages[l] = (languages[l] || 0) + f.lines;
      symbols.push(...extractSymbols(f.path, f.text));
    }
  }
  const sortedLangs = Object.fromEntries(Object.entries(languages).sort((a, b) => b[1] - a[1]));
  return {
    facts: {
      name,
      root,
      git,
      fileCount: files.length,
      languages: sortedLangs,
      topDirs: Object.fromEntries(Object.entries(dirs).sort((a, b) => b[1] - a[1])),
      testCommands: detectTestCommands(root, files),
      files: files.map((f) => ({ path: f.path, lines: f.lines, source: f.source })),
      symbols,
    },
    files,
  };
}

export function fileTree(files, maxLines = 200) {
  const top = new Map();
  const rootFiles = [];
  for (const f of files) {
    const parts = f.path.split('/');
    if (parts.length === 1) { rootFiles.push(parts[0]); continue; }
    if (!top.has(parts[0])) top.set(parts[0], { count: 0, sub: new Map(), files: [] });
    const t = top.get(parts[0]);
    t.count++;
    if (parts.length === 2) t.files.push(parts[1]);
    else t.sub.set(parts[1], (t.sub.get(parts[1]) || 0) + 1);
  }
  const lines = [];
  for (const [d, t] of [...top].sort()) {
    lines.push(`${d}/ (${t.count} files)`);
    for (const [s, c] of [...t.sub].sort()) lines.push(`  ${d}/${s}/ (${c} files)`);
    for (const f of t.files.slice(0, 15)) lines.push(`  ${d}/${f}`);
    if (t.files.length > 15) lines.push(`  ... ${t.files.length - 15} more files in ${d}/`);
  }
  for (const f of rootFiles) lines.push(f);
  if (lines.length > maxLines) return [...lines.slice(0, maxLines - 1), `... ${lines.length - maxLines + 1} more lines`].join('\n');
  return lines.join('\n');
}

const MAPPER_SYSTEM = `You are mapping a software repository so a router can describe it.
You may look at files before answering. Each turn, reply with exactly one of:
  READ <path>      (you will get the first 120 lines of that file; at most 6 reads; path must come from the tree)
  PROFILE {json}   (finish)
The PROFILE JSON must be: {"summary": "<2-3 sentences>", "areas": [{"path": "<dir or file>", "purpose": "<short>"}], "stack": ["..."], "conventions": ["..."]}
Reply with nothing else.`;

export function parseProfile(text) {
  const i = text.indexOf('PROFILE');
  if (i === -1) return null;
  const rest = text.slice(i + 7);
  const a = rest.indexOf('{');
  const b = rest.lastIndexOf('}');
  if (a === -1 || b <= a) return null;
  let j;
  try { j = JSON.parse(rest.slice(a, b + 1)); } catch { return null; }
  if (!j || typeof j.summary !== 'string' || !Array.isArray(j.areas)) return null;
  return {
    summary: j.summary.trim(),
    areas: j.areas.filter((x) => x && typeof x.path === 'string').map((x) => ({ path: x.path, purpose: String(x.purpose ?? '') })),
    stack: Array.isArray(j.stack) ? j.stack.map(String) : [],
    conventions: Array.isArray(j.conventions) ? j.conventions.map(String) : [],
  };
}

/** Bounded agent loop. Returns {profile|null, turns, reads, error?}. */
export async function profileRepo(mapper, facts, files, { timeoutMs, maxReads = 6, log = () => {}, askImpl = ask } = {}) {
  const root = facts.root;
  const readme = files.find((f) => /^readme(\.\w+)?$/i.test(f.path))?.path
    || ['README.md', 'readme.md', 'README'].find((n) => existsSync(join(root, n)));
  const readmeHead = readme ? readHead(join(root, readme), 80) : null;
  const manifests = ['package.json', 'Cargo.toml', 'pyproject.toml', 'go.mod', 'Package.swift', 'Gemfile', 'pom.xml']
    .filter((n) => existsSync(join(root, n)))
    .map((n) => `--- ${n} (head) ---\n${readHead(join(root, n), 40)}`);
  const first = [
    `Repository: ${facts.name}`,
    `Languages by line count: ${JSON.stringify(facts.languages)}`,
    `File tree (top two levels):\n${fileTree(files)}`,
    readmeHead ? `--- README head ---\n${readmeHead}` : '(no README)',
    ...manifests,
  ].join('\n\n');
  const index = new Map(files.map((f) => [f.path, f]));
  const messages = [{ role: 'user', content: first }];
  let reads = 0;
  let turns = 0;
  const maxTurns = maxReads + 2;
  while (turns < maxTurns) {
    turns++;
    let r;
    try { r = await askImpl(mapper, { system: MAPPER_SYSTEM, messages, maxTokens: mapper.maxTokens }, { timeoutMs }); }
    catch (e) { return { profile: null, turns, reads, error: `${e.type || 'error'}: ${e.message}` }; }
    const text = r.text;
    messages.push({ role: 'assistant', content: text || '(empty)' });
    const prof = parseProfile(text);
    if (prof) return { profile: prof, turns, reads };
    const m = text.match(/READ\s+`?([^\s`]+)`?/);
    if (m && reads < maxReads) {
      reads++;
      const p = m[1].replace(/^\.\//, '');
      const f = index.get(p);
      log(`  read ${p}${f ? '' : ' (not in index)'}`);
      messages.push({ role: 'user', content: f ? `--- ${p} (first 120 lines) ---\n${f.text.split('\n').slice(0, 120).join('\n')}\n\n${maxReads - reads} reads left.` : `${p} is not in the file index. ${maxReads - reads} reads left.` });
    } else {
      messages.push({ role: 'user', content: reads >= maxReads ? 'No reads left. Reply now with PROFILE followed by the JSON.' : 'Reply with READ <path> or PROFILE followed by valid JSON, nothing else.' });
    }
  }
  const last = messages.filter((m) => m.role === 'assistant').at(-1)?.content ?? '';
  return { profile: null, turns, reads, error: `no valid PROFILE JSON within the turn budget (last reply starts: ${JSON.stringify(last.slice(0, 160))})` };
}

export async function runMap(config, { log = console.log, askImpl } = {}) {
  const names = repoNames(config.repos);
  const mapper = config.models.find((m) => m.id === config.mapper);
  const out = { createdAt: new Date().toISOString(), mapper: config.mapper ?? null, repos: [] };
  for (let i = 0; i < config.repos.length; i++) {
    const root = config.repos[i];
    if (!existsSync(root)) { log(`skip ${root}: not found`); out.repos.push({ name: names[i], root, error: 'not found' }); continue; }
    const t0 = Date.now();
    const { facts, files } = staticFacts(root, names[i]);
    log(`${names[i]}: ${facts.fileCount} files, ${facts.symbols.length} symbols, languages ${Object.keys(facts.languages).join(', ') || '-'}`);
    let profileInfo = { profile: null, turns: 0, reads: 0, error: mapper ? null : `mapper "${config.mapper}" is not in models` };
    if (mapper) profileInfo = await profileRepo(mapper, facts, files, { timeoutMs: config.timeoutMs, log, askImpl });
    const rec = {
      ...facts,
      profile_source: profileInfo.profile ? 'model' : 'static',
      profile: profileInfo.profile,
      profile_turns: profileInfo.turns,
      profile_reads: profileInfo.reads,
      ...(profileInfo.error && !profileInfo.profile ? { profile_error: profileInfo.error } : {}),
      map_ms: Date.now() - t0,
    };
    log(`  profile: ${rec.profile_source}${rec.profile_error ? ` (${rec.profile_error})` : ''} in ${Math.round(rec.map_ms / 1000)}s, ${rec.profile_reads} reads`);
    out.repos.push(rec);
  }
  return out;
}
