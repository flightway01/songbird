import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { listFiles } from '../src/walk.mjs';
import { staticFacts, parseProfile, detectTestCommands } from '../src/map.mjs';
import { generateForRepo, grade, KINDS } from '../src/tasks.mjs';
import { makeFixtureRepo } from './fake.mjs';

const root = makeFixtureRepo('fixture');
const { facts, files } = staticFacts(root, 'fixture');
const repoMap = { ...facts, profile: { summary: 'A fixture.', areas: [{ path: 'src', purpose: 'js' }] } };

test('walk skips node_modules, dist, lockfiles, minified and binary files', () => {
  const paths = listFiles(root).files.map((f) => f.path);
  assert.ok(paths.includes('src/alpha.js'));
  assert.ok(paths.includes('lib/gamma.rs'));
  for (const bad of ['node_modules/dep/index.js', 'dist/bundle.js', 'package-lock.json', 'src/min.js', 'src/blob.js']) assert.ok(!paths.includes(bad), bad);
});

test('static facts: languages, test commands, symbols', () => {
  assert.ok(facts.languages.JavaScript > 0 && facts.languages.Rust > 0);
  assert.deepEqual(detectTestCommands(root, files).sort(), ['npm run test:unit', 'npm test']);
  assert.ok(facts.symbols.some((s) => s.kind === 'fn' && s.name === 'run_alpha_stage0'));
  assert.ok(facts.symbols.some((s) => s.kind === 'function' && s.name.startsWith('handle')));
  assert.ok(facts.symbols.some((s) => s.kind === 'type' && s.name.endsWith('Registry')));
});

test('parseProfile accepts PROFILE json and rejects junk', () => {
  assert.equal(parseProfile('PROFILE {"summary":"x","areas":[{"path":"src","purpose":"y"}],"stack":[],"conventions":[]}').summary, 'x');
  assert.equal(parseProfile('PROFILE {not json}'), null);
  assert.equal(parseProfile('READ src/a.js'), null);
});

test('task generation is deterministic and seed-dependent', () => {
  const a = generateForRepo('fixture', files, repoMap, { seed: 1, perCell: 6 });
  const b = generateForRepo('fixture', files, repoMap, { seed: 1, perCell: 6 });
  const c = generateForRepo('fixture', files, repoMap, { seed: 2, perCell: 6 });
  assert.deepEqual(a, b);
  assert.notDeepEqual(a.tasks.map((t) => t.prompt), c.tasks.map((t) => t.prompt));
  for (const k of KINDS) assert.equal(a.tasks.filter((t) => t.kind === k).length, 6, k);
  assert.deepEqual(a.shortfall, {});
});

test('shortfall is recorded when a repo cannot fill a cell', () => {
  const r = generateForRepo('fixture', files, repoMap, { seed: 1, perCell: 500 });
  assert.ok(r.shortfall.build > 0 && r.shortfall.verify > 0 && r.shortfall.research > 0);
});

const { tasks } = generateForRepo('fixture', files, repoMap, { seed: 1, perCell: 4 });
const build = tasks.find((t) => t.kind === 'build');
const verify = tasks.find((t) => t.kind === 'verify');
const research = tasks.find((t) => t.kind === 'research');

test('build task: answer is the real line, grader handles fences and <think>', () => {
  const real = readFileSync(join(root, build.meta.file), 'utf8').split('\n')[build.meta.line - 1].trim();
  assert.equal(build.answer, real);
  assert.ok(build.prompt.includes('<<MISSING LINE>>') && !build.prompt.includes(real));
  assert.ok(/Answer format:.*\n?$/.test(build.prompt));
  assert.equal(grade(build, build.answer).pass, true);
  assert.equal(grade(build, `   ${build.answer.replace(/ /g, '   ')}  `).pass, true);
  assert.equal(grade(build, '```js\n' + build.answer + '\n```').pass, true);
  assert.equal(grade(build, '`' + build.answer + '`').pass, true);
  assert.equal(grade(build, '<think>maybe it is foo()\nor bar = 1</think>\n' + build.answer).pass, true);
  const wrong = grade(build, build.answer.replace(/\d/, '9') + ' x');
  assert.equal(wrong.pass, false);
  assert.ok(wrong.similarity > 0.5 && wrong.similarity < 1);
  assert.equal(grade(build, `Here is the line: ${build.answer}`).pass, false);
});

test('verify task: one planted mutation, grader reads first integer', () => {
  const n = Number(verify.answer);
  assert.ok(n >= 1 && n <= 30);
  assert.notEqual(verify.meta.original, verify.meta.mutated);
  assert.ok(verify.prompt.includes(verify.meta.mutated));
  assert.equal(grade(verify, verify.answer).pass, true);
  assert.equal(grade(verify, `Line ${verify.answer}.`).pass, true);
  assert.equal(grade(verify, `<think>line 1? line 2?</think>${verify.answer}`).pass, true);
  assert.equal(grade(verify, String(n === 30 ? 29 : n + 1)).pass, false);
  assert.equal(grade(verify, 'no idea').pass, false);
});

test('research task: 8 lettered options, answer letter points to defining file', () => {
  const opts = research.meta.options;
  assert.equal(opts.length, 8);
  assert.equal(new Set(opts).size, 8);
  assert.equal(opts['ABCDEFGH'.indexOf(research.answer)], research.meta.file);
  assert.ok(research.prompt.includes('Repository summary: A fixture.'));
  assert.equal(grade(research, research.answer).pass, true);
  assert.equal(grade(research, `**${research.answer})**`).pass, true);
  assert.equal(grade(research, `<think>A or B or C</think>\n${research.answer}`).pass, true);
  const other = research.answer === 'A' ? 'B' : 'A';
  assert.equal(grade(research, other).pass, false);
});
