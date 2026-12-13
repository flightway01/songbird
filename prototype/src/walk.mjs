// List the readable text files of a repo. Read-only: never writes inside the repo.
import { execFileSync } from 'node:child_process';
import { existsSync, readdirSync, readFileSync, lstatSync } from 'node:fs';
import { join, extname } from 'node:path';

export const SKIP_DIRS = new Set(['.git', 'node_modules', 'target', 'dist', 'build', 'out', '.astro', '.wrangler', 'vendor', '.next']);
export const LOCKFILES = new Set([
  'package-lock.json', 'yarn.lock', 'pnpm-lock.yaml', 'bun.lockb', 'bun.lock', 'Cargo.lock', 'Gemfile.lock',
  'poetry.lock', 'composer.lock', 'go.sum', 'Pipfile.lock', 'uv.lock', 'Package.resolved', 'flake.lock',
]);
export const SOURCE_EXT = new Set(['rs', 'ts', 'tsx', 'js', 'mjs', 'jsx', 'py', 'go', 'java', 'kt', 'swift', 'rb', 'c', 'h', 'cpp', 'cs', 'php']);
export const MAX_BYTES = 200 * 1024;
export const MAX_LINE = 300;

const extOf = (p) => extname(p).slice(1).toLowerCase();

function skippedPath(rel) {
  const parts = rel.split('/');
  if (parts.slice(0, -1).some((d) => SKIP_DIRS.has(d))) return true;
  return LOCKFILES.has(parts[parts.length - 1]) || parts[parts.length - 1].endsWith('.lock');
}

function gitList(root) {
  const out = execFileSync('git', ['-C', root, 'ls-files', '-z', '--cached', '--others', '--exclude-standard'], {
    encoding: 'utf8', maxBuffer: 256 * 1024 * 1024, stdio: ['ignore', 'pipe', 'ignore'],
  });
  return out.split('\0').filter(Boolean);
}

function walkList(root) {
  const out = [];
  const stack = [''];
  while (stack.length) {
    const rel = stack.pop();
    let entries;
    try { entries = readdirSync(join(root, rel), { withFileTypes: true }); } catch { continue; }
    for (const e of entries) {
      const r = rel ? `${rel}/${e.name}` : e.name;
      if (e.isSymbolicLink()) continue;
      if (e.isDirectory()) { if (!SKIP_DIRS.has(e.name)) stack.push(r); }
      else if (e.isFile()) out.push(r);
    }
  }
  return out.sort();
}

/**
 * Returns [{path, ext, lines, source, text}] for files that pass every filter.
 * `text` is kept in memory only; callers must not persist it wholesale.
 */
export function listFiles(root) {
  const isGit = existsSync(join(root, '.git'));
  let rels;
  if (isGit) {
    try { rels = gitList(root); } catch { rels = walkList(root); }
  } else rels = walkList(root);
  const files = [];
  for (const rel of rels) {
    if (skippedPath(rel)) continue;
    const abs = join(root, rel);
    let st;
    try { st = lstatSync(abs); } catch { continue; }
    if (!st.isFile() || st.size > MAX_BYTES) continue;
    let buf;
    try { buf = readFileSync(abs); } catch { continue; }
    if (buf.subarray(0, 8000).includes(0)) continue; // binary
    const text = buf.toString('utf8');
    const lines = text.split('\n');
    if (lines.some((l) => l.length > MAX_LINE)) continue; // minified / generated
    const ext = extOf(rel);
    files.push({ path: rel, ext, lines: lines.length, source: SOURCE_EXT.has(ext), text });
  }
  files.sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
  return { files, git: isGit };
}
