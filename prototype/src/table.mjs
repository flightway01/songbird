// table: routing table + policy. Cell = (repo, kind).
import { KINDS } from './tasks.mjs';
import { formatRows } from './score.mjs';

const pct = (x) => `${Math.round(x * 100)}%`;

function statsFor(results, filter, modelIds) {
  const s = {};
  for (const id of modelIds) {
    const rs = results.filter((r) => r.model === id && filter(r));
    if (rs.length) s[id] = { passed: rs.filter((r) => r.pass).length, graded: rs.length };
  }
  return s;
}

export function passes(st, config) {
  return !!st && st.graded >= config.minGraded && st.passed / st.graded >= config.passBar;
}

function frontierNote(frontier, status) {
  if (!frontier) return null;
  const st = status?.[frontier.id];
  if (st?.status === 'ran') return null;
  if (st?.status === 'not_run') return /no key/.test(st.error || '') ? `${frontier.id} not scored (no key)` : `${frontier.id} not scored (${st.error})`;
  const hasKey = Boolean(frontier.apiKeyEnv && process.env[frontier.apiKeyEnv]);
  return hasKey ? `${frontier.id} not scored` : `${frontier.id} not scored (no key)`;
}

/**
 * Pick the route for one cell.
 * stats: {modelId: {passed, graded}}; where: "kind tasks in repo" phrase pieces.
 */
export function decide(stats, config, status, { kind, scope }) {
  const locals = config.models.filter((m) => m.where !== 'frontier');
  const frontier = config.models.find((m) => m.where === 'frontier') || null;
  const where = `${kind} tasks ${scope}`;
  for (const m of locals) {
    const st = stats[m.id];
    if (passes(st, config)) return { model: m.id, reason: `${m.id} passed ${st.passed} of ${st.graded} ${where}`, escalated: false };
  }
  // best local: highest pass rate, then more graded, then config order
  let best = null;
  for (const m of locals) {
    const st = stats[m.id];
    if (!st) continue;
    const r = st.passed / st.graded;
    if (!best || r > best.r || (r === best.r && st.graded > best.st.graded)) best = { id: m.id, st, r };
  }
  const bestTxt = best ? `best: ${best.id}, ${best.st.passed} of ${best.st.graded}` : 'no local model was graded';
  const thin = locals.filter((m) => stats[m.id] && stats[m.id].graded < config.minGraded).map((m) => m.id);
  let reason = `no local model reached ${pct(config.passBar)} on ${where} (${bestTxt})`;
  if (thin.length) reason += `; fewer than ${config.minGraded} graded for ${thin.join(', ')}`;
  if (frontier) {
    const note = frontierNote(frontier, status);
    return { model: frontier.id, reason: note ? `${reason}; ${note}` : reason, escalated: true };
  }
  if (best) return { model: best.id, reason: `${reason}; no frontier model configured, so using the best-scoring local model ${best.id}`, escalated: false, fallback: true };
  return { model: null, reason: `${reason}; no frontier model configured and nothing scored`, escalated: false };
}

export function buildTable(config, results, status, evalSet) {
  const ran = config.models.map((m) => m.id).filter((id) => status?.[id]?.status !== 'not_run');
  const repos = [...new Set((evalSet?.tasks || results).map((t) => t.repo))];
  const cells = [];
  for (const repo of repos) {
    for (const kind of KINDS) {
      const stats = statsFor(results, (r) => r.repo === repo && r.kind === kind, ran);
      cells.push({ repo, kind, stats, route: decide(stats, config, status, { kind, scope: `in ${repo}` }) });
    }
  }
  const kinds = KINDS.map((kind) => {
    const stats = statsFor(results, (r) => r.kind === kind, ran);
    return { repo: null, kind, stats, route: decide(stats, config, status, { kind, scope: 'across all repos' }) };
  });
  const frontier = config.models.find((m) => m.where === 'frontier');
  let fallback;
  if (frontier) {
    const note = frontierNote(frontier, status);
    fallback = { model: frontier.id, reason: `repo unknown, so using the frontier model${note ? `; ${note}` : ''}` };
  } else {
    fallback = { model: null, reason: 'repo unknown and no frontier model configured; using the pooled row for the task kind' };
  }
  const notRun = Object.fromEntries(Object.entries(status || {}).filter(([, v]) => v.status === 'not_run').map(([k, v]) => [k, v.error]));
  return {
    createdAt: new Date().toISOString(),
    passBar: config.passBar,
    minGraded: config.minGraded,
    models: config.models.map((m) => ({ id: m.id, where: m.where, scored: status?.[m.id]?.status === 'ran' })),
    not_run: notRun,
    cells,
    kinds,
    default: fallback,
  };
}

/** Route lookup for a classified request. */
export function lookup(table, repo, kind) {
  if (repo) {
    const c = table.cells.find((x) => x.repo === repo && x.kind === kind);
    if (c) return { ...c.route, row: `${repo}/${kind}` };
  }
  const k = table.kinds.find((x) => x.kind === kind);
  if (table.default.model) {
    return { model: table.default.model, reason: repo ? `repo "${repo}" is not in the table; ${table.default.reason.replace(/^repo unknown, so /, '')}` : table.default.reason, row: 'default' };
  }
  return { ...k.route, reason: `${repo ? `repo "${repo}" is not in the table` : 'repo unknown'}; pooled ${kind} row: ${k.route.reason}`, row: `*/${kind}` };
}

export function renderTable(table) {
  const ids = table.models.filter((m) => m.scored).map((m) => m.id);
  const fmt = (s) => (s ? `${s.passed}/${s.graded}` : '-');
  const rows = [['repo', 'kind', ...ids, 'route', 'reason']];
  for (const c of [...table.cells, ...table.kinds]) rows.push([c.repo ?? '(all repos)', c.kind, ...ids.map((id) => fmt(c.stats[id])), c.route.model ?? '(none)', c.route.reason]);
  rows.push(['(unknown repo)', '*', ...ids.map(() => ''), table.default.model ?? '(pooled row)', table.default.reason]);
  let out = formatRows(rows);
  const nr = Object.entries(table.not_run);
  if (nr.length) out += `\n\nnot_run (left out of the table): ${nr.map(([k, v]) => `${k}: ${v}`).join('; ')}`;
  out += `\npass bar ${pct(table.passBar)}, at least ${table.minGraded} graded`;
  return out;
}
