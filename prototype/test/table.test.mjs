import { test } from 'node:test';
import assert from 'node:assert/strict';
import { buildTable, decide, lookup, renderTable } from '../src/table.mjs';
import { normalizeConfig } from '../src/config.mjs';

delete process.env.SONGBIRD_TEST_KEY;
const base = {
  repos: ['/x/r1'],
  passBar: 0.8,
  minGraded: 4,
  models: [
    { id: 'small', kind: 'openai', baseUrl: 'http://x', where: 'local' },
    { id: 'big', kind: 'openai', baseUrl: 'http://x', where: 'local' },
    { id: 'frontier', kind: 'anthropic', where: 'frontier', apiKeyEnv: 'SONGBIRD_TEST_KEY' },
  ],
};
const cfg = normalizeConfig(base);
const cfgNoFrontier = normalizeConfig({ ...base, models: base.models.slice(0, 2) });

function results(spec) {
  // spec: {model: {kind: [passed, graded]}}
  const out = [];
  for (const [model, kinds] of Object.entries(spec)) {
    for (const [kind, [p, g]] of Object.entries(kinds)) {
      for (let i = 0; i < g; i++) out.push({ repo: 'r1', kind, model, pass: i < p });
    }
  }
  return out;
}

test('a local model at or above the bar with enough graded wins', () => {
  const r = decide({ small: { passed: 7, graded: 8 } }, cfg, {}, { kind: 'build', scope: 'in r1' });
  assert.equal(r.model, 'small');
  assert.equal(r.reason, 'small passed 7 of 8 build tasks in r1');
});

test('exactly the pass bar passes; just under does not', () => {
  assert.equal(decide({ small: { passed: 4, graded: 5 } }, cfg, {}, { kind: 'build', scope: 'in r1' }).model, 'small');
  assert.equal(decide({ small: { passed: 7, graded: 9 } }, cfg, {}, { kind: 'build', scope: 'in r1' }).model, 'frontier');
});

test('min graded: a perfect score on too few tasks does not pass', () => {
  const r = decide({ small: { passed: 3, graded: 3 }, big: { passed: 4, graded: 4 } }, cfg, {}, { kind: 'verify', scope: 'in r1' });
  assert.equal(r.model, 'big');
});

test('config order is preference order when several pass', () => {
  const r = decide({ small: { passed: 8, graded: 10 }, big: { passed: 10, graded: 10 } }, cfg, {}, { kind: 'build', scope: 'in r1' });
  assert.equal(r.model, 'small');
});

test('escalates to frontier with best-local and unscored wording', () => {
  const r = decide({ small: { passed: 3, graded: 8 }, big: { passed: 1, graded: 8 } }, cfg, {}, { kind: 'verify', scope: 'in r1' });
  assert.equal(r.model, 'frontier');
  assert.equal(r.reason, 'no local model reached 80% on verify tasks in r1 (best: small, 3 of 8); frontier not scored (no key)');
  const r2 = decide({ small: { passed: 3, graded: 8 } }, cfg, { frontier: { status: 'not_run', error: 'unreachable: no key: env X is not set' } }, { kind: 'verify', scope: 'in r1' });
  assert.match(r2.reason, /frontier not scored \(no key\)$/);
  const r3 = decide({ small: { passed: 3, graded: 8 } }, cfg, { frontier: { status: 'ran' } }, { kind: 'verify', scope: 'in r1' });
  assert.doesNotMatch(r3.reason, /not scored/);
});

test('without a frontier model, routes to the best-scoring local and says so', () => {
  const r = decide({ small: { passed: 1, graded: 8 }, big: { passed: 5, graded: 8 } }, cfgNoFrontier, {}, { kind: 'research', scope: 'in r1' });
  assert.equal(r.model, 'big');
  assert.match(r.reason, /no frontier model configured, so using the best-scoring local model big/);
  assert.equal(decide({}, cfgNoFrontier, {}, { kind: 'build', scope: 'in r1' }).model, null);
});

test('buildTable: cells, pooled kind rows, default, not_run models left out', () => {
  const res = results({ small: { build: [8, 8], verify: [2, 8] }, big: { build: [4, 8], verify: [6, 8] } });
  const status = { small: { status: 'ran' }, big: { status: 'ran' }, frontier: { status: 'not_run', error: 'unreachable: no key: env SONGBIRD_TEST_KEY is not set' } };
  const t = buildTable(cfg, res, status, { tasks: [{ repo: 'r1' }] });
  const cell = (k) => t.cells.find((c) => c.kind === k);
  assert.equal(cell('build').route.model, 'small');
  assert.equal(cell('verify').route.model, 'frontier');
  assert.equal(cell('research').route.model, 'frontier');
  assert.match(cell('research').route.reason, /no local model was graded/);
  assert.deepEqual(t.kinds.find((k) => k.kind === 'verify').stats, { small: { passed: 2, graded: 8 }, big: { passed: 6, graded: 8 } });
  assert.equal(t.default.model, 'frontier');
  assert.ok(t.not_run.frontier);
  assert.ok(!('frontier' in cell('build').stats));
  assert.equal(lookup(t, 'r1', 'build').model, 'small');
  assert.equal(lookup(t, null, 'build').model, 'frontier');
  assert.match(renderTable(t), /not_run/);
});

test('lookup with no frontier and unknown repo uses the pooled kind row', () => {
  const res = results({ small: { build: [8, 8] } });
  const t = buildTable(cfgNoFrontier, res, { small: { status: 'ran' } }, { tasks: [{ repo: 'r1' }] });
  const r = lookup(t, null, 'build');
  assert.equal(r.model, 'small');
  assert.match(r.reason, /^repo unknown; pooled build row: small passed 8 of 8 build tasks across all repos/);
});
