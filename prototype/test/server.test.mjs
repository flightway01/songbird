import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createRouter, listen } from '../src/server.mjs';
import { buildTable } from '../src/table.mjs';
import { normalizeConfig } from '../src/config.mjs';
import { ask, ModelError, stripThink } from '../src/models.mjs';
import { startFake, openaiReply, anthropicReply } from './fake.mjs';

const KEY = 'sk-test-not-a-real-key-123456';
let oa, an, router, base, dir, config;

before(async () => {
  oa = await startFake(({ body }) => {
    const last = body?.messages?.at(-1)?.content || '';
    if (last.includes('FAIL')) return { status: 500, json: { error: 'boom' } };
    return openaiReply(`<think>hmm</think>local says: ${last}`);
  });
  an = await startFake(({ headers, body }) => {
    if (headers['x-api-key'] !== KEY) return { status: 401, json: { error: 'bad key' } };
    return anthropicReply(`frontier says: ${body.messages.at(-1).content}`);
  });
  config = normalizeConfig({
    repos: ['/x/web-app'],
    timeoutMs: 5000,
    models: [
      { id: 'local-a', kind: 'openai', baseUrl: `${oa.url}/v1`, model: 'tiny', where: 'local' },
      { id: 'frontier', kind: 'anthropic', baseUrl: an.url, model: 'claude-opus-5-5', where: 'frontier', apiKeyEnv: 'SONGBIRD_FAKE_KEY' },
    ],
  });
  const map = { repos: [{ name: 'web-app', files: [{ path: 'src/lib/cart.ts' }], symbols: [{ name: 'addToCart', file: 'src/lib/cart.ts' }] }] };
  const results = [];
  for (let i = 0; i < 5; i++) {
    results.push({ repo: 'web-app', kind: 'build', model: 'local-a', pass: true });
    results.push({ repo: 'web-app', kind: 'verify', model: 'local-a', pass: i === 0 });
  }
  const table = buildTable(config, results, { 'local-a': { status: 'ran' } }, { tasks: [{ repo: 'web-app' }] });
  dir = mkdtempSync(join(tmpdir(), 'songbird-state-'));
  router = createRouter({ config, map, table, stateDir: dir, env: { SONGBIRD_FAKE_KEY: KEY } });
  const addr = await listen(router, 0);
  base = `http://127.0.0.1:${addr.port}`;
});

after(async () => {
  router.closeAllConnections();
  await new Promise((r) => router.close(r));
  await oa.close();
  await an.close();
});

const post = (body, headers = {}) => fetch(`${base}/v1/chat/completions`, { method: 'POST', headers: { 'content-type': 'application/json', ...headers }, body: JSON.stringify(body) });

test('binds to 127.0.0.1 and serves /healthz and /v1/models', async () => {
  assert.equal(router.address().address, '127.0.0.1');
  assert.deepEqual(await (await fetch(`${base}/healthz`)).json(), { ok: true });
  const m = await (await fetch(`${base}/v1/models`)).json();
  assert.deepEqual(m.data.map((x) => x.id), ['songbird']);
});

test('build request in a known repo goes to the passing local model (openai kind)', async () => {
  const res = await post({ model: 'songbird', messages: [{ role: 'user', content: 'add a discount param to addToCart' }] });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get('x-songbird-model'), 'local-a');
  assert.match(res.headers.get('x-songbird-reason'), /local-a passed 5 of 5 build tasks in web-app/);
  const j = await res.json();
  assert.equal(j.object, 'chat.completion');
  assert.equal(j.choices[0].message.content, 'local says: add a discount param to addToCart');
  assert.deepEqual({ repo: j.songbird.repo, kind: j.songbird.kind, model: j.songbird.model }, { repo: 'web-app', kind: 'build', model: 'local-a' });
  const sent = oa.requests.at(-1);
  assert.equal(sent.url, '/v1/chat/completions');
  assert.equal(sent.body.model, 'tiny');
  assert.equal(sent.body.stream, false);
});

test('verify request escalates to the frontier model (anthropic kind), translated both ways', async () => {
  const res = await post({ messages: [
    { role: 'system', content: 'be terse' },
    { role: 'user', content: 'review addToCart for bugs' },
  ] });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get('x-songbird-model'), 'frontier');
  const j = await res.json();
  assert.equal(j.choices[0].message.content, 'frontier says: review addToCart for bugs');
  assert.equal(j.usage.prompt_tokens, 12);
  assert.match(j.songbird.reason, /no local model reached 80% on verify tasks in web-app \(best: local-a, 1 of 5\); frontier not scored/);
  const sent = an.requests.at(-1);
  assert.equal(sent.url, '/v1/messages');
  assert.equal(sent.headers['anthropic-version'], '2026-10-21');
  assert.equal(sent.body.model, 'claude-opus-5-5');
  assert.equal(sent.body.system, 'be terse');
  assert.deepEqual(sent.body.messages, [{ role: 'user', content: 'review addToCart for bugs' }]);
  assert.ok(!('temperature' in sent.body));
  assert.ok(sent.body.max_tokens > 0);
});

test('stream: true is rejected with a clear 400', async () => {
  const res = await post({ stream: true, messages: [{ role: 'user', content: 'hi' }] });
  assert.equal(res.status, 400);
  assert.match((await res.json()).error.message, /does not support streaming/);
});

test('backend failure returns 502 naming the model, no silent switch', async () => {
  const before = an.requests.length;
  const res = await post({ messages: [{ role: 'user', content: 'add FAIL to addToCart' }] });
  assert.equal(res.status, 502);
  assert.equal(res.headers.get('x-songbird-model'), 'local-a');
  assert.match((await res.json()).error.message, /backend local-a failed \(http\)/);
  assert.equal(an.requests.length, before);
});

test('routes.log has one JSON line per request with the reason', () => {
  const lines = readFileSync(join(dir, 'routes.log'), 'utf8').trim().split('\n').map((l) => JSON.parse(l));
  assert.ok(lines.length >= 4);
  assert.ok(lines.some((l) => l.status === 502 && l.model === 'local-a'));
  assert.ok(lines.every((l) => l.ts));
  assert.ok(!readFileSync(join(dir, 'routes.log'), 'utf8').includes(KEY));
});

// ---------------------------------------------------------------- model clients

test('anthropic client: missing key is an unreachable error, never a call', async () => {
  const n = an.requests.length;
  await assert.rejects(ask(config.models[1], { user: 'x' }, { env: {} }), (e) => e instanceof ModelError && e.type === 'unreachable' && /no key/.test(e.message));
  assert.equal(an.requests.length, n);
});

test('anthropic client: http error is typed and the key is redacted', async () => {
  const fake = await startFake(({ headers }) => ({ status: 400, json: { error: { message: `bad request for ${headers['x-api-key']}` } } }));
  const m = { ...config.models[1], baseUrl: fake.url };
  await assert.rejects(ask(m, { user: 'x' }, { env: { SONGBIRD_FAKE_KEY: KEY } }), (e) => e.type === 'http' && e.status === 400 && !e.message.includes(KEY));
  await fake.close();
});

test('openai client: reasoning field, <think> tags, timeout, unreachable', async () => {
  const fake = await startFake(({ body }) => {
    const u = body.messages.at(-1).content;
    if (u === 'slow') return { ...openaiReply('late'), delayMs: 400 };
    if (u === 'field') return openaiReply('42', { reasoning: 'thinking hard' });
    return openaiReply('<think>a\nb</think>\n\n7');
  });
  const m = { id: 'f', kind: 'openai', baseUrl: fake.url };
  const a = await ask(m, { user: 'field' });
  assert.equal(a.text, '42');
  assert.equal(a.reasoning, 'thinking hard');
  const b = await ask(m, { user: 'tags' });
  assert.equal(b.text, '7');
  assert.equal(b.reasoning, 'a\nb');
  assert.ok(fake.requests[0].body.max_tokens >= 4096);
  assert.equal(fake.requests[0].body.temperature, 0);
  await assert.rejects(ask(m, { user: 'slow', timeoutMs: 100 }), (e) => e.type === 'timeout');
  await fake.close();
  await assert.rejects(ask({ id: 'gone', kind: 'openai', baseUrl: 'http://127.0.0.1:9' }, { user: 'x' }), (e) => e.type === 'unreachable');
});

test('stripThink handles unterminated and tag-less closing', () => {
  assert.equal(stripThink('<think>never ends'), '');
  assert.equal(stripThink('reasoning here</think>answer'), 'answer');
});
