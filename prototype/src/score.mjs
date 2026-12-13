// score: run every configured model on the eval tasks, grade, write results.jsonl.
import { existsSync, readFileSync, writeFileSync, appendFileSync } from 'node:fs';
import { join } from 'node:path';
import { ask } from './models.mjs';
import { grade, KINDS } from './tasks.mjs';
import { readJson, writeJson } from './config.mjs';

const SYSTEM = 'You are answering a short code question about a real repository. Follow the answer format exactly.';

export function readResults(path) {
  if (!existsSync(path)) return [];
  return readFileSync(path, 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l));
}

/** First N tasks of each (repo, kind) cell, in eval order. */
export function limitTasks(tasks, limit) {
  if (!limit) return tasks;
  const n = new Map();
  return tasks.filter((t) => {
    const k = `${t.repo}|${t.kind}`;
    n.set(k, (n.get(k) || 0) + 1);
    return n.get(k) <= limit;
  });
}

export async function probe(model, { timeoutMs, askImpl = ask } = {}) {
  try {
    const r = await askImpl(model, { user: 'Reply with the word OK.', maxTokens: model.kind === 'anthropic' ? 64 : 1024 }, { timeoutMs });
    return { ok: true, ms: r.ms };
  } catch (e) {
    return { ok: false, error: `${e.type || 'error'}: ${e.message}` };
  }
}

export async function runScore(config, dir, { models: only, limit, log = console.log, askImpl = ask } = {}) {
  const evalSet = readJson(join(dir, 'eval.json'));
  const tasks = limitTasks(evalSet.tasks, limit);
  const models = config.models.filter((m) => !only || only.includes(m.id));
  if (only) for (const id of only) if (!config.models.some((m) => m.id === id)) throw new Error(`--models: "${id}" is not in the config`);
  const resultsPath = join(dir, 'results.jsonl');
  const statusPath = join(dir, 'status.json');
  // Re-running a model replaces its old answers; answers of models not in this run are kept.
  const runIds = new Set(models.map((m) => m.id));
  const kept = readResults(resultsPath).filter((r) => !runIds.has(r.model));
  writeFileSync(resultsPath, kept.map((r) => JSON.stringify(r)).join('\n') + (kept.length ? '\n' : ''));
  const status = readJson(statusPath, {});

  for (const m of models) {
    log(`probe ${m.id} ...`);
    const p = await probe(m, { timeoutMs: config.timeoutMs, askImpl });
    if (!p.ok) {
      status[m.id] = { status: 'not_run', error: p.error, at: new Date().toISOString() };
      log(`  not_run: ${p.error}`);
      writeJson(statusPath, status);
      continue;
    }
    log(`  ok (${p.ms} ms). ${tasks.length} tasks`);
    const t0 = Date.now();
    let passed = 0, done = 0, errors = 0;
    for (const t of tasks) {
      const rec = { task: t.id, repo: t.repo, kind: t.kind, area: t.area, model: m.id, expected: t.answer };
      try {
        const r = await askImpl(m, { system: SYSTEM, user: t.prompt }, { timeoutMs: config.timeoutMs });
        const g = grade(t, r.text);
        Object.assign(rec, { raw: r.text, read: g.read, pass: g.pass, ms: r.ms, tokensIn: r.tokensIn, tokensOut: r.tokensOut, finish: r.finish });
        if (g.similarity !== undefined) rec.similarity = g.similarity;
      } catch (e) {
        Object.assign(rec, { raw: null, read: null, pass: false, ms: e.ms ?? null, tokensIn: null, tokensOut: null, error: `${e.type || 'error'}: ${e.message}` });
        errors++;
      }
      appendFileSync(resultsPath, JSON.stringify(rec) + '\n');
      done++;
      if (rec.pass) passed++;
      log(`  ${String(done).padStart(3)}/${tasks.length} ${t.id.padEnd(36)} ${rec.pass ? 'PASS' : 'fail'} ${rec.ms ?? '-'}ms${rec.error ? ` (${rec.error})` : ''}`);
    }
    status[m.id] = { status: 'ran', tasks: done, passed, errors, ms: Date.now() - t0, at: new Date().toISOString() };
    writeJson(statusPath, status);
  }
  const results = readResults(resultsPath);
  log('\n' + summaryTable(results, config));
  return { results, status };
}

export function summaryTable(results, config) {
  const modelIds = config.models.map((m) => m.id).filter((id) => results.some((r) => r.model === id));
  const cells = [...new Set(results.map((r) => `${r.repo}\u0000${r.kind}`))].sort((a, b) => {
    const [ra, ka] = a.split('\u0000'); const [rb, kb] = b.split('\u0000');
    return ra === rb ? KINDS.indexOf(ka) - KINDS.indexOf(kb) : ra < rb ? -1 : 1;
  });
  const rows = [['repo', 'kind', ...modelIds]];
  for (const c of cells) {
    const [repo, kind] = c.split('\u0000');
    rows.push([repo, kind, ...modelIds.map((id) => {
      const rs = results.filter((r) => r.repo === repo && r.kind === kind && r.model === id);
      return rs.length ? `${rs.filter((r) => r.pass).length}/${rs.length}` : '-';
    })]);
  }
  return formatRows(rows);
}

export function formatRows(rows) {
  const w = rows[0].map((_, i) => Math.max(...rows.map((r) => String(r[i]).length)));
  return rows.map((r) => r.map((c, i) => String(c).padEnd(w[i])).join('  ').trimEnd()).join('\n');
}
