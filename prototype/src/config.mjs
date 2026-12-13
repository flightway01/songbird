// Config and state-dir helpers shared by the CLI and the server.
import { existsSync, readFileSync, mkdirSync, writeFileSync } from 'node:fs';
import { resolve, basename } from 'node:path';

export const DEFAULTS = {
  passBar: 0.8,
  minGraded: 4,
  tasksPerCell: 8,
  seed: 1,
  timeoutMs: 120000,
};

export class UserError extends Error {}

export function loadConfig(path = 'songbird.config.json') {
  const p = resolve(path);
  if (!existsSync(p)) throw new UserError(`Config not found: ${p} (copy songbird.config.example.json)`);
  let cfg;
  try { cfg = JSON.parse(readFileSync(p, 'utf8')); } catch (e) { throw new UserError(`Config is not valid JSON (${p}): ${e.message}`); }
  return normalizeConfig(cfg);
}

export function normalizeConfig(cfg) {
  const c = { ...DEFAULTS, ...cfg };
  if (!Array.isArray(c.repos)) throw new UserError('config.repos must be a list of absolute paths');
  if (!Array.isArray(c.models) || c.models.length === 0) throw new UserError('config.models must be a non-empty list');
  const ids = new Set();
  for (const m of c.models) {
    if (!m.id || !m.kind) throw new UserError('every model needs "id" and "kind"');
    if (m.kind !== 'openai' && m.kind !== 'anthropic') throw new UserError(`model ${m.id}: kind must be "openai" or "anthropic"`);
    if (ids.has(m.id)) throw new UserError(`duplicate model id ${m.id}`);
    ids.add(m.id);
    if (!m.where) m.where = m.kind === 'anthropic' ? 'frontier' : 'local';
  }
  c.repos = c.repos.map((r) => resolve(r));
  return c;
}

/** Short, unique display names for repos (basename, de-duplicated). */
export function repoNames(repos) {
  const seen = new Map();
  return repos.map((r) => {
    const b = basename(r);
    const n = (seen.get(b) || 0) + 1;
    seen.set(b, n);
    return n === 1 ? b : `${b}-${n}`;
  });
}

export function stateDir(dir = '.songbird') {
  const d = resolve(dir);
  mkdirSync(d, { recursive: true });
  return d;
}

export function readJson(path, fallback) {
  if (!existsSync(path)) {
    if (fallback !== undefined) return fallback;
    throw new UserError(`Missing ${path}. Run the earlier step first.`);
  }
  return JSON.parse(readFileSync(path, 'utf8'));
}

export function writeJson(path, data) {
  writeFileSync(path, JSON.stringify(data, null, 2) + '\n');
}
