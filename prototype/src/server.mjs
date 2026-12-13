// route: OpenAI-compatible endpoint that classifies each request, picks a backend from the table,
// forwards it, and logs why. Binds to 127.0.0.1 only. Non-streaming only.
import { createServer } from 'node:http';
import { appendFileSync } from 'node:fs';
import { join } from 'node:path';
import { randomUUID } from 'node:crypto';
import { ask } from './models.mjs';
import { classify, buildIndex, textOf } from './classify.mjs';
import { lookup } from './table.mjs';

const MAX_BODY = 8 * 1024 * 1024;

function send(res, status, obj, headers = {}) {
  const body = JSON.stringify(obj);
  res.writeHead(status, { 'content-type': 'application/json', 'content-length': Buffer.byteLength(body), ...headers });
  res.end(body);
}
const err = (res, status, message, type = 'invalid_request_error', headers) => send(res, status, { error: { message, type } }, headers);
const headerSafe = (s) => String(s ?? '').replace(/[^\x20-\x7e]/g, ' ').slice(0, 500);

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let n = 0;
    req.on('data', (c) => {
      n += c.length;
      if (n > MAX_BODY) { reject(Object.assign(new Error('request body too large'), { status: 413 })); req.destroy(); return; }
      chunks.push(c);
    });
    req.on('end', () => resolve(Buffer.concat(chunks).toString('utf8')));
    req.on('error', reject);
  });
}

/** Decide without calling anything (used by the server and by `explain`). */
export function decideRoute({ headers, body }, { map, table, index = buildIndex(map) }) {
  const c = classify({ headers, body }, index);
  const r = lookup(table, c.repo, c.kind);
  return { ...c, model: r.model, reason: r.reason, row: r.row };
}

export function createRouter({ config, map, table, stateDir, askImpl = ask, env = process.env }) {
  const index = buildIndex(map);
  const logPath = join(stateDir, 'routes.log');
  const log = (entry) => { try { appendFileSync(logPath, JSON.stringify({ ts: new Date().toISOString(), ...entry }) + '\n'); } catch { /* logging must not break serving */ } };

  return createServer(async (req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    try {
      if (req.method === 'GET' && url.pathname === '/healthz') return send(res, 200, { ok: true });
      if (req.method === 'GET' && url.pathname === '/v1/models') {
        return send(res, 200, { object: 'list', data: [{ id: 'songbird', object: 'model', created: 0, owned_by: 'songbird' }] });
      }
      if (url.pathname !== '/v1/chat/completions') return err(res, 404, `no route for ${req.method} ${url.pathname}`, 'not_found');
      if (req.method !== 'POST') return err(res, 405, 'use POST');

      let body;
      try { body = JSON.parse(await readBody(req)); } catch (e) { return err(res, e.status || 400, e.status ? e.message : 'body must be JSON'); }
      if (!Array.isArray(body?.messages) || body.messages.length === 0) return err(res, 400, 'messages must be a non-empty array');
      if (body.stream === true) {
        log({ status: 400, error: 'stream not supported' });
        return err(res, 400, 'Songbird does not support streaming yet. Send "stream": false (or leave it out).');
      }

      const d = decideRoute({ headers: req.headers, body }, { map, table, index });
      const meta = { repo: d.repo, kind: d.kind, model: d.model, reason: d.reason };
      const baseLog = { repo: d.repo, kind: d.kind, repoSource: d.repoSource, kindSource: d.kindSource, row: d.row, model: d.model, reason: d.reason };
      if (!d.model) {
        log({ ...baseLog, status: 503, error: 'no route' });
        return err(res, 503, `no model to route to: ${d.reason}`, 'no_route');
      }
      const model = config.models.find((m) => m.id === d.model);
      if (!model) {
        log({ ...baseLog, status: 500, error: 'routed model is not in the config' });
        return err(res, 500, `table routes to "${d.model}" but it is not in the config`, 'config_error');
      }
      const messages = body.messages.map((m) => ({ role: m.role === 'developer' ? 'system' : m.role, content: textOf(m.content) }))
        .filter((m) => ['system', 'user', 'assistant'].includes(m.role));
      const t0 = Date.now();
      let r;
      try {
        r = await askImpl(model, { messages, maxTokens: body.max_tokens ?? body.max_completion_tokens }, { timeoutMs: config.timeoutMs, env });
      } catch (e) {
        log({ ...baseLog, status: 502, ms: Date.now() - t0, error: `${e.type || 'error'}: ${e.message}` });
        return err(res, 502, `backend ${model.id} failed (${e.type || 'error'}): ${e.message}`, 'backend_error',
          { 'x-songbird-model': headerSafe(model.id), 'x-songbird-reason': headerSafe(d.reason) });
      }
      log({ ...baseLog, status: 200, ms: Date.now() - t0, tokensIn: r.tokensIn, tokensOut: r.tokensOut });
      return send(res, 200, {
        id: `chatcmpl-songbird-${randomUUID()}`,
        object: 'chat.completion',
        created: Math.floor(Date.now() / 1000),
        model: 'songbird',
        choices: [{ index: 0, message: { role: 'assistant', content: r.text }, finish_reason: r.finish || 'stop' }],
        usage: { prompt_tokens: r.tokensIn, completion_tokens: r.tokensOut, total_tokens: (r.tokensIn ?? 0) + (r.tokensOut ?? 0) },
        songbird: meta,
      }, { 'x-songbird-model': headerSafe(model.id), 'x-songbird-reason': headerSafe(d.reason) });
    } catch (e) {
      log({ status: 500, error: String(e?.message || e) });
      if (!res.headersSent) err(res, 500, `internal error: ${e?.message || e}`, 'internal_error');
    }
  });
}

export function listen(server, port) {
  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(port, '127.0.0.1', () => resolve(server.address()));
  });
}
