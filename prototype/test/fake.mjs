// Test helpers: a fake model server and a small fixture repo. (No tests in this file.)
import { createServer } from 'node:http';
import { mkdtempSync, mkdirSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, dirname } from 'node:path';

/** handler(req, body) -> {status, json, delayMs}. Records every request. */
export async function startFake(handler) {
  const requests = [];
  const server = createServer((req, res) => {
    const chunks = [];
    req.on('data', (c) => chunks.push(c));
    req.on('end', async () => {
      const text = Buffer.concat(chunks).toString('utf8');
      let body = null;
      try { body = text ? JSON.parse(text) : null; } catch { /* keep null */ }
      const rec = { method: req.method, url: req.url, headers: req.headers, body };
      requests.push(rec);
      const out = (await handler(rec)) || { status: 200, json: {} };
      if (out.delayMs) await new Promise((r) => setTimeout(r, out.delayMs));
      if (res.destroyed) return;
      res.writeHead(out.status ?? 200, { 'content-type': 'application/json' });
      res.end(JSON.stringify(out.json ?? {}));
    });
  });
  await new Promise((r) => server.listen(0, '127.0.0.1', r));
  const { port } = server.address();
  return { url: `http://127.0.0.1:${port}`, requests, close: () => new Promise((r) => { server.closeAllConnections(); server.close(r); }) };
}

export const openaiReply = (content, extra = {}) => ({
  status: 200,
  json: { choices: [{ index: 0, message: { role: 'assistant', content, ...extra }, finish_reason: 'stop' }], usage: { prompt_tokens: 10, completion_tokens: 3 } },
});

export const anthropicReply = (text) => ({
  status: 200,
  json: {
    id: 'msg_1', type: 'message', role: 'assistant', model: 'claude-opus-5-5',
    content: [{ type: 'thinking', thinking: '' }, { type: 'text', text }],
    stop_reason: 'end_turn', usage: { input_tokens: 12, output_tokens: 4 },
  },
});

const NAMES = ['alpha', 'beta', 'gamma', 'delta', 'epsilon', 'zeta', 'eta', 'theta', 'iota'];
const Cap = (s) => s[0].toUpperCase() + s.slice(1);

function jsFile(name, word = name) {
  const out = [`// ${name} helpers`, `import { computeOffset, applyLimit } from './shared.js';`, ''];
  for (let i = 0; i < 8; i++) {
    out.push(
      `export function handle${Cap(word)}Step${i}(input, limit) {`,
      `  const scaled${i} = computeOffset(input, ${i}) + 1;`,
      `  if (scaled${i} > limit && input >= ${i}) {`,
      `    return applyLimit(scaled${i} - 1, limit);`,
      `  }`,
      `  return scaled${i} == limit || input < ${i};`,
      `}`,
      '',
    );
  }
  return out.join('\n');
}

function rsFile(name, word = name) {
  const out = [`// ${name} module`, 'use crate::shared::offset;', ''];
  for (let i = 0; i < 8; i++) {
    out.push(
      `pub fn run_${word}_stage${i}(input: i64, limit: i64) -> bool {`,
      `    let scaled${i} = offset(input, ${i}) + 1;`,
      `    if scaled${i} > limit && input >= ${i} {`,
      `        return check_limit(scaled${i} - 1, limit);`,
      `    }`,
      `    scaled${i} == limit || input < ${i}`,
      `}`,
      '',
    );
  }
  out.push(`pub struct ${Cap(word)}Registry {`, '    count: usize,', '}');
  return out.join('\n');
}

/** Creates a fixture repo in a temp dir. Returns its path. */
export function makeFixtureRepo(label = 'fixture') {
  const root = join(mkdtempSync(join(tmpdir(), 'songbird-test-')), label);
  const put = (rel, text) => { mkdirSync(dirname(join(root, rel)), { recursive: true }); writeFileSync(join(root, rel), text); };
  NAMES.forEach((n, i) => { const w = NAMES[(i + 4) % NAMES.length]; return i % 3 === 2 ? put(`lib/${n}.rs`, rsFile(n, w)) : put(`src/${n}.js`, jsFile(n, w)); });
  put('README.md', '# Fixture\n\nA small repo used by the tests.\n');
  put('package.json', JSON.stringify({ name: 'fixture', scripts: { test: 'node --test', 'test:unit': 'node --test unit' } }, null, 2));
  put('package-lock.json', '{}');
  put('node_modules/dep/index.js', jsFile('skipme'));
  put('dist/bundle.js', jsFile('skipdist'));
  put('src/min.js', `var a=${'1+'.repeat(200)}1;\n`);
  writeFileSync(join(root, 'src', 'blob.js'), Buffer.from([0x66, 0x00, 0x6f, 0x0a]));
  return root;
}
