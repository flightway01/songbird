// Client-library conformance tests: drives an endpoint through the official
// `openai` and `@anthropic-ai/sdk` npm packages, using their high-level calls.
// Configuration comes only from environment variables (see README.md).
// Run: npm test   (or: node --test conformance.test.mjs)

import { test, describe, after } from 'node:test';
import assert from 'node:assert/strict';
import zlib from 'node:zlib';
import OpenAI from 'openai';
import Anthropic from '@anthropic-ai/sdk';

// ---------------------------------------------------------------- config
const env = process.env;
const cfg = {
  openaiBaseURL: env.CONFORMANCE_OPENAI_BASE_URL,
  anthropicBaseURL: env.CONFORMANCE_ANTHROPIC_BASE_URL,
  apiKey: env.CONFORMANCE_API_KEY,
  openaiModel: env.CONFORMANCE_OPENAI_MODEL,
  anthropicModel: env.CONFORMANCE_ANTHROPIC_MODEL,
  badKey: env.CONFORMANCE_BAD_KEY_EXPECT_401 === '1',
  headers: env.CONFORMANCE_EXPECT_HEADERS === '1',
  timeoutMs: Number(env.CONFORMANCE_TIMEOUT_MS || 60000),
};
const missing = Object.entries({
  CONFORMANCE_OPENAI_BASE_URL: cfg.openaiBaseURL,
  CONFORMANCE_ANTHROPIC_BASE_URL: cfg.anthropicBaseURL,
  CONFORMANCE_API_KEY: cfg.apiKey,
  CONFORMANCE_OPENAI_MODEL: cfg.openaiModel,
  CONFORMANCE_ANTHROPIC_MODEL: cfg.anthropicModel,
}).filter(([, v]) => !v).map(([k]) => k);
if (missing.length) {
  console.error(`conformance: missing required environment variables: ${missing.join(', ')}`);
  process.exit(2);
}

// maxRetries: 0 so protocol problems surface instead of being retried away.
const openai = new OpenAI({ apiKey: cfg.apiKey, baseURL: cfg.openaiBaseURL, maxRetries: 0, timeout: cfg.timeoutMs });
const anthropic = new Anthropic({ apiKey: cfg.apiKey, baseURL: cfg.anthropicBaseURL, maxRetries: 0, timeout: cfg.timeoutMs });

const SONGBIRD_HEADERS = ['x-songbird-request-id', 'x-songbird-backend', 'x-songbird-model', 'x-songbird-rule', 'x-songbird-reason'];
const MAX_ATTEMPTS = 3; // for cases where the model may legitimately not do what was asked

// ---------------------------------------------------------------- summary
const CASES = [
  ['1', 'non-streamed text'],
  ['2', 'streamed text'],
  ['3', 'tool call'],
  ['4', 'tool round trip'],
  ['5', 'streamed tool call'],
  ['6', 'system + multi-turn'],
  ['7', 'image input'],
  ['8a', 'unknown model error'],
  ['8b', 'bad key -> 401'],
  ['9', 'abort stream'],
  ['10', '20 concurrent streams'],
  ['H', 'x-songbird-* headers'],
];
const SDKS = ['openai', 'anthropic'];
const results = new Map(); // `${id}|${sdk}` -> string

function record(id, sdk, value) { results.set(`${id}|${sdk}`, value); }

after(() => {
  const w0 = Math.max(...CASES.map(([id, n]) => `${id}. ${n}`.length));
  const cells = CASES.map(([id]) => SDKS.map((s) => results.get(`${id}|${s}`) ?? 'not run'));
  const w = SDKS.map((s, i) => Math.max(s.length, ...cells.map((r) => r[i].length)));
  const line = (a, b) => `| ${a.padEnd(w0)} | ${b.map((x, i) => x.padEnd(w[i])).join(' | ')} |`;
  const out = [
    '',
    'CONFORMANCE SUMMARY',
    line('case', SDKS),
    `|${'-'.repeat(w0 + 2)}|${w.map((x) => '-'.repeat(x + 2)).join('|')}|`,
    ...CASES.map(([id, n], i) => line(`${id}. ${n}`, cells[i])),
    '',
  ];
  process.stdout.write(out.join('\n') + '\n');
});

/**
 * Registers one case for one SDK. fn(note) may call note('...') to attach a
 * remark (shown in the summary) and may return nothing. skipReason skips.
 */
function caseTest(id, sdk, fn, { skipReason, retry = false } = {}) {
  const name = CASES.find(([c]) => c === id)[1];
  test(`[${sdk}] ${id}. ${name}`, async (t) => {
    if (skipReason) {
      record(id, sdk, `skipped: ${skipReason}`);
      t.skip(skipReason);
      return;
    }
    const notes = [];
    const note = (s) => notes.push(s);
    let attempts = 0;
    let lastErr;
    const max = retry ? MAX_ATTEMPTS : 1;
    while (attempts < max) {
      attempts++;
      try {
        await fn(note);
        lastErr = undefined;
        break;
      } catch (err) {
        lastErr = err;
        if (attempts < max) t.diagnostic(`attempt ${attempts} failed: ${err?.message ?? err}`);
      }
    }
    if (attempts > 1) notes.push(`${lastErr ? 'failed' : 'passed'} after ${attempts} attempts`);
    for (const n of notes) t.diagnostic(n);
    const suffix = notes.length ? ` (${notes.join('; ')})` : '';
    if (lastErr) {
      record(id, sdk, `FAIL: ${String(lastErr?.message ?? lastErr).split('\n')[0].slice(0, 80)}${suffix}`);
      throw lastErr;
    }
    record(id, sdk, `pass${suffix}`);
  });
}

// ---------------------------------------------------------------- helpers
function tinyPNG() {
  // 8x8 solid red RGB PNG, built from scratch.
  const width = 8, height = 8;
  const chunk = (type, data) => {
    const len = Buffer.alloc(4); len.writeUInt32BE(data.length);
    const td = Buffer.concat([Buffer.from(type, 'ascii'), data]);
    const crc = Buffer.alloc(4); crc.writeUInt32BE(zlib.crc32(td) >>> 0);
    return Buffer.concat([len, td, crc]);
  };
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0); ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8; ihdr[9] = 2; ihdr[10] = 0; ihdr[11] = 0; ihdr[12] = 0;
  const row = Buffer.concat([Buffer.from([0]), Buffer.from(Array(width).fill([255, 0, 0]).flat())]);
  const raw = Buffer.concat(Array(height).fill(row));
  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    chunk('IHDR', ihdr), chunk('IDAT', zlib.deflateSync(raw)), chunk('IEND', Buffer.alloc(0)),
  ]).toString('base64');
}

function assertUsage(usage, inKey, outKey) {
  assert.ok(usage && typeof usage === 'object', 'usage object missing');
  assert.equal(typeof usage[inKey], 'number', `usage.${inKey} not a number`);
  assert.equal(typeof usage[outKey], 'number', `usage.${outKey} not a number`);
  assert.ok(usage[inKey] > 0, `usage.${inKey} should be > 0`);
  assert.ok(usage[outKey] > 0, `usage.${outKey} should be > 0`);
}

function assertSongbirdHeaders(headers, label) {
  for (const h of SONGBIRD_HEADERS) {
    const v = headers.get(h);
    assert.ok(v !== null && v !== '', `${label}: response header ${h} missing`);
  }
}

/** Rejects if p does not settle within ms (turns hangs into failures). */
function within(p, ms, what) {
  let timer;
  return Promise.race([
    p.finally(() => clearTimeout(timer)),
    new Promise((_, rej) => { timer = setTimeout(() => rej(new Error(`${what} did not settle within ${ms} ms`)), ms); }),
  ]);
}

const WEATHER_PROMPT = 'What is the weather in Paris right now? Use the get_weather tool.';
const WEATHER_SCHEMA = {
  type: 'object',
  properties: { city: { type: 'string', description: 'City name, e.g. Paris' } },
  required: ['city'],
};
const WEATHER_RESULT = JSON.stringify({ city: 'Paris', temperature_c: 18, condition: 'sunny' });

const oaTools = [{
  type: 'function',
  function: { name: 'get_weather', description: 'Get the current weather for a city.', parameters: WEATHER_SCHEMA },
}];
const oaToolChoice = { type: 'function', function: { name: 'get_weather' } };
const anTools = [{ name: 'get_weather', description: 'Get the current weather for a city.', input_schema: WEATHER_SCHEMA }];
const anToolChoice = { type: 'tool', name: 'get_weather' };

function oaCheckToolCall(msg) {
  assert.ok(Array.isArray(msg.tool_calls) && msg.tool_calls.length >= 1, 'no tool_calls in assistant message');
  const tc = msg.tool_calls[0];
  assert.equal(tc.type, 'function');
  assert.equal(typeof tc.id, 'string'); assert.ok(tc.id.length > 0, 'tool call id empty');
  assert.equal(tc.function.name, 'get_weather');
  assert.equal(typeof tc.function.arguments, 'string', 'arguments must be a JSON string');
  const args = JSON.parse(tc.function.arguments);
  assert.ok(args && typeof args === 'object' && !Array.isArray(args), 'arguments not a JSON object');
  assert.equal(typeof args.city, 'string', 'arguments.city missing');
  return tc;
}

function anCheckToolUse(message) {
  const tu = message.content.find((b) => b.type === 'tool_use');
  assert.ok(tu, `no tool_use block (content types: ${message.content.map((b) => b.type).join(',')})`);
  assert.equal(message.stop_reason, 'tool_use');
  assert.equal(typeof tu.id, 'string'); assert.ok(tu.id.length > 0, 'tool_use id empty');
  assert.equal(tu.name, 'get_weather');
  assert.ok(tu.input && typeof tu.input === 'object' && !Array.isArray(tu.input), 'input not an object');
  assert.equal(typeof tu.input.city, 'string', 'input.city missing');
  return tu;
}

function anText(message) {
  return message.content.filter((b) => b.type === 'text').map((b) => b.text).join('');
}

// ================================================================ OpenAI SDK
describe('openai SDK (chat.completions)', () => {
  const model = cfg.openaiModel;
  const sdk = 'openai';

  caseTest('1', sdk, async () => {
    const r = await openai.chat.completions.create({
      model, max_tokens: 64, messages: [{ role: 'user', content: 'Say hello in five words.' }],
    });
    assert.equal(r.object, 'chat.completion');
    assert.equal(typeof r.id, 'string');
    assert.equal(typeof r.model, 'string');
    assert.ok(Array.isArray(r.choices) && r.choices.length === 1);
    const c = r.choices[0];
    assert.equal(c.message.role, 'assistant');
    assert.equal(typeof c.message.content, 'string');
    assert.ok(c.message.content.trim().length > 0, 'empty content');
    assert.ok(['stop', 'length'].includes(c.finish_reason), `finish_reason=${c.finish_reason}`);
    assertUsage(r.usage, 'prompt_tokens', 'completion_tokens');
    assert.equal(typeof r.usage.total_tokens, 'number');
  });

  caseTest('2', sdk, async (note) => {
    const stream = openai.chat.completions.stream({
      model, max_tokens: 64, stream_options: { include_usage: true },
      messages: [{ role: 'user', content: 'Count from one to ten in words.' }],
    });
    let deltas = 0; let text = '';
    stream.on('content', (d) => { deltas++; text += d; });
    const final = await stream.finalChatCompletion();
    assert.ok(deltas >= 3, `expected several content deltas, got ${deltas}`);
    const c = final.choices[0];
    assert.equal(c.message.role, 'assistant');
    assert.equal(c.message.content, text, 'assembled content differs from concatenated deltas');
    assert.ok(text.trim().length > 0);
    assert.ok(['stop', 'length'].includes(c.finish_reason), `finish_reason=${c.finish_reason}`);
    assertUsage(final.usage, 'prompt_tokens', 'completion_tokens');
    note(`${deltas} deltas`);
  });

  let lastToolCall; // shared with case 4
  caseTest('3', sdk, async () => {
    const r = await openai.chat.completions.create({
      model, max_tokens: 128, tools: oaTools, tool_choice: oaToolChoice,
      messages: [{ role: 'user', content: WEATHER_PROMPT }],
    });
    const c = r.choices[0];
    oaCheckToolCall(c.message);
    assert.equal(c.finish_reason, 'tool_calls');
    lastToolCall = c.message;
  }, { retry: true });

  caseTest('4', sdk, async () => {
    let assistantMsg = lastToolCall;
    if (!assistantMsg) {
      const r = await openai.chat.completions.create({
        model, max_tokens: 128, tools: oaTools, tool_choice: oaToolChoice,
        messages: [{ role: 'user', content: WEATHER_PROMPT }],
      });
      assistantMsg = r.choices[0].message;
    }
    const tc = oaCheckToolCall(assistantMsg);
    const r2 = await openai.chat.completions.create({
      model, max_tokens: 128, tools: oaTools, tool_choice: 'none',
      messages: [
        { role: 'user', content: WEATHER_PROMPT },
        { role: 'assistant', content: assistantMsg.content ?? null, tool_calls: assistantMsg.tool_calls },
        { role: 'tool', tool_call_id: tc.id, content: WEATHER_RESULT },
      ],
    });
    const c = r2.choices[0];
    assert.equal(typeof c.message.content, 'string', 'final answer has no text content');
    assert.ok(c.message.content.trim().length > 0, 'final answer empty');
    assert.ok(['stop', 'length'].includes(c.finish_reason), `finish_reason=${c.finish_reason}`);
  }, { retry: true });

  caseTest('5', sdk, async (note) => {
    const stream = openai.chat.completions.stream({
      model, max_tokens: 128, tools: oaTools, tool_choice: oaToolChoice,
      messages: [{ role: 'user', content: WEATHER_PROMPT }],
    });
    let argDeltas = 0;
    stream.on('tool_calls.function.arguments.delta', () => { argDeltas++; });
    const final = await stream.finalChatCompletion();
    oaCheckToolCall(final.choices[0].message);
    assert.equal(final.choices[0].finish_reason, 'tool_calls');
    note(`${argDeltas} argument delta(s)`);
  }, { retry: true });

  caseTest('6', sdk, async () => {
    const r = await openai.chat.completions.create({
      model, max_tokens: 64,
      messages: [
        { role: 'system', content: 'You are a terse assistant. Answer in one short sentence.' },
        { role: 'user', content: 'My favourite colour is green.' },
        { role: 'assistant', content: 'Noted: your favourite colour is green.' },
        { role: 'user', content: 'What is my favourite colour?' },
      ],
    });
    const c = r.choices[0];
    assert.equal(typeof c.message.content, 'string');
    assert.ok(c.message.content.trim().length > 0);
    assert.ok(['stop', 'length'].includes(c.finish_reason));
  });

  caseTest('7', sdk, async (note) => {
    const p = openai.chat.completions.create({
      model, max_tokens: 32,
      messages: [{ role: 'user', content: [
        { type: 'text', text: 'What colour is this image? One word.' },
        { type: 'image_url', image_url: { url: `data:image/png;base64,${tinyPNG()}` } },
      ] }],
    });
    try {
      const r = await within(p, cfg.timeoutMs + 5000, 'image request');
      assert.equal(typeof r.choices[0].message.content, 'string');
      note('accepted');
    } catch (err) {
      assert.ok(err instanceof OpenAI.APIError && typeof err.status === 'number',
        `expected accepted or typed APIError, got ${err?.constructor?.name}: ${err?.message}`);
      assert.ok(err.status >= 400 && err.status < 500, `expected 4xx, got ${err.status}`);
      note(`rejected: ${err.constructor.name} ${err.status}: ${String(err.message).slice(0, 60)}`);
    }
  });

  caseTest('8a', sdk, async (note) => {
    await assert.rejects(
      openai.chat.completions.create({
        model: 'conformance-no-such-model-xyz', max_tokens: 8, messages: [{ role: 'user', content: 'hi' }],
      }),
      (err) => {
        assert.ok(err instanceof OpenAI.NotFoundError || err instanceof OpenAI.BadRequestError,
          `expected NotFoundError/BadRequestError, got ${err?.constructor?.name} (${err?.status}): ${err?.message}`);
        assert.ok(typeof err.message === 'string' && err.message.length > 0);
        note(`${err.constructor.name} ${err.status}`);
        return true;
      },
    );
  });

  caseTest('8b', sdk, async () => {
    const bad = new OpenAI({ apiKey: 'conformance-wrong-key', baseURL: cfg.openaiBaseURL, maxRetries: 0, timeout: cfg.timeoutMs });
    await assert.rejects(
      bad.chat.completions.create({ model, max_tokens: 8, messages: [{ role: 'user', content: 'hi' }] }),
      (err) => {
        assert.ok(err instanceof OpenAI.AuthenticationError,
          `expected AuthenticationError, got ${err?.constructor?.name} (${err?.status})`);
        return true;
      },
    );
  }, { skipReason: cfg.badKey ? undefined : 'CONFORMANCE_BAD_KEY_EXPECT_401 not set' });

  caseTest('9', sdk, async (note) => {
    const ac = new AbortController();
    const stream = openai.chat.completions.stream({
      model, max_tokens: 400, messages: [{ role: 'user', content: 'Write a long story about a lighthouse keeper.' }],
    }, { signal: ac.signal });
    let chunks = 0; let abortedAt;
    const run = (async () => {
      for await (const _ of stream) {
        chunks++;
        if (chunks === 3) { abortedAt = Date.now(); ac.abort(); }
      }
    })();
    await within(assert.rejects(run, (err) => {
      assert.ok(err instanceof OpenAI.APIUserAbortError, `expected APIUserAbortError, got ${err?.constructor?.name}: ${err?.message}`);
      return true;
    }), 15000, 'aborted stream');
    const ms = Date.now() - abortedAt;
    assert.ok(ms < 2000, `abort took ${ms} ms to reject`);
    note(`rejected ${ms} ms after abort`);
  });

  caseTest('10', sdk, async (note) => {
    const t0 = Date.now();
    const runs = Array.from({ length: 20 }, (_, i) => (async () => {
      const s = openai.chat.completions.stream({
        model, max_tokens: 24, messages: [{ role: 'user', content: `Say the number ${i + 1} in words.` }],
      });
      const f = await s.finalChatCompletion();
      assert.ok(f.choices[0].finish_reason, `stream ${i} has no finish_reason`);
      return f;
    })());
    const settled = await Promise.allSettled(runs);
    const failed = settled.filter((s) => s.status === 'rejected');
    assert.equal(failed.length, 0, `${failed.length}/20 failed: ${failed[0]?.reason?.message}`);
    note(`20/20 in ${((Date.now() - t0) / 1000).toFixed(1)} s`);
  });

  caseTest('H', sdk, async () => {
    const { response: r1 } = await openai.chat.completions.create({
      model, max_tokens: 8, messages: [{ role: 'user', content: 'hi' }],
    }).withResponse();
    assertSongbirdHeaders(r1.headers, 'non-streamed');
    const { data: s, response: r2 } = await openai.chat.completions.create({
      model, max_tokens: 8, stream: true, messages: [{ role: 'user', content: 'hi' }],
    }).withResponse();
    for await (const _ of s) { /* drain */ }
    assertSongbirdHeaders(r2.headers, 'streamed');
  }, { skipReason: cfg.headers ? undefined : 'CONFORMANCE_EXPECT_HEADERS not set' });
});

// ================================================================ Anthropic SDK
describe('@anthropic-ai/sdk (messages)', () => {
  const model = cfg.anthropicModel;
  const sdk = 'anthropic';

  caseTest('1', sdk, async () => {
    const m = await anthropic.messages.create({
      model, max_tokens: 64, messages: [{ role: 'user', content: 'Say hello in five words.' }],
    });
    assert.equal(m.type, 'message');
    assert.equal(m.role, 'assistant');
    assert.equal(typeof m.id, 'string');
    assert.equal(typeof m.model, 'string');
    assert.ok(Array.isArray(m.content) && m.content.length >= 1);
    assert.equal(m.content[0].type, 'text');
    assert.ok(anText(m).trim().length > 0, 'empty text');
    assert.ok(['end_turn', 'max_tokens', 'stop_sequence'].includes(m.stop_reason), `stop_reason=${m.stop_reason}`);
    assertUsage(m.usage, 'input_tokens', 'output_tokens');
  });

  caseTest('2', sdk, async (note) => {
    const stream = anthropic.messages.stream({
      model, max_tokens: 64, messages: [{ role: 'user', content: 'Count from one to ten in words.' }],
    });
    let deltas = 0; let text = '';
    const events = new Set();
    stream.on('text', (d) => { deltas++; text += d; });
    stream.on('streamEvent', (e) => events.add(e.type));
    const m = await stream.finalMessage();
    assert.ok(deltas >= 3, `expected several text deltas, got ${deltas}`);
    for (const e of ['message_start', 'content_block_start', 'content_block_delta', 'content_block_stop', 'message_delta', 'message_stop']) {
      assert.ok(events.has(e), `stream lacked ${e} event`);
    }
    assert.equal(m.role, 'assistant');
    assert.equal(anText(m), text, 'assembled text differs from concatenated deltas');
    assert.ok(['end_turn', 'max_tokens', 'stop_sequence'].includes(m.stop_reason), `stop_reason=${m.stop_reason}`);
    assert.equal(typeof m.usage.output_tokens, 'number');
    assert.ok(m.usage.output_tokens > 0, 'final usage.output_tokens should be > 0');
    note(`${deltas} deltas`);
  });

  let lastToolMsg;
  caseTest('3', sdk, async () => {
    const m = await anthropic.messages.create({
      model, max_tokens: 128, tools: anTools, tool_choice: anToolChoice,
      messages: [{ role: 'user', content: WEATHER_PROMPT }],
    });
    anCheckToolUse(m);
    lastToolMsg = m;
  }, { retry: true });

  caseTest('4', sdk, async () => {
    let m = lastToolMsg;
    if (!m) {
      m = await anthropic.messages.create({
        model, max_tokens: 128, tools: anTools, tool_choice: anToolChoice,
        messages: [{ role: 'user', content: WEATHER_PROMPT }],
      });
    }
    const tu = anCheckToolUse(m);
    const m2 = await anthropic.messages.create({
      model, max_tokens: 128, tools: anTools, tool_choice: { type: 'none' },
      messages: [
        { role: 'user', content: WEATHER_PROMPT },
        { role: 'assistant', content: m.content },
        { role: 'user', content: [{ type: 'tool_result', tool_use_id: tu.id, content: WEATHER_RESULT }] },
      ],
    });
    assert.ok(anText(m2).trim().length > 0, `final answer has no text (content types: ${m2.content.map((b) => b.type)})`);
    assert.ok(['end_turn', 'max_tokens', 'stop_sequence'].includes(m2.stop_reason), `stop_reason=${m2.stop_reason}`);
  }, { retry: true });

  caseTest('5', sdk, async (note) => {
    const stream = anthropic.messages.stream({
      model, max_tokens: 128, tools: anTools, tool_choice: anToolChoice,
      messages: [{ role: 'user', content: WEATHER_PROMPT }],
    });
    let jsonDeltas = 0;
    stream.on('inputJson', () => { jsonDeltas++; });
    const m = await stream.finalMessage();
    anCheckToolUse(m);
    note(`${jsonDeltas} input_json delta(s)`);
  }, { retry: true });

  caseTest('6', sdk, async () => {
    const m = await anthropic.messages.create({
      model, max_tokens: 64,
      system: 'You are a terse assistant. Answer in one short sentence.',
      messages: [
        { role: 'user', content: 'My favourite colour is green.' },
        { role: 'assistant', content: 'Noted: your favourite colour is green.' },
        { role: 'user', content: [{ type: 'text', text: 'What is my favourite colour?' }] },
      ],
    });
    assert.ok(anText(m).trim().length > 0);
    assert.ok(['end_turn', 'max_tokens', 'stop_sequence'].includes(m.stop_reason));
  });

  caseTest('7', sdk, async (note) => {
    const p = anthropic.messages.create({
      model, max_tokens: 32,
      messages: [{ role: 'user', content: [
        { type: 'image', source: { type: 'base64', media_type: 'image/png', data: tinyPNG() } },
        { type: 'text', text: 'What colour is this image? One word.' },
      ] }],
    });
    try {
      const m = await within(p, cfg.timeoutMs + 5000, 'image request');
      assert.equal(m.type, 'message');
      note('accepted');
    } catch (err) {
      assert.ok(err instanceof Anthropic.APIError && typeof err.status === 'number',
        `expected accepted or typed APIError, got ${err?.constructor?.name}: ${err?.message}`);
      assert.ok(err.status >= 400 && err.status < 500, `expected 4xx, got ${err.status}`);
      note(`rejected: ${err.constructor.name} ${err.status}: ${String(err.message).slice(0, 60)}`);
    }
  });

  caseTest('8a', sdk, async (note) => {
    await assert.rejects(
      anthropic.messages.create({
        model: 'conformance-no-such-model-xyz', max_tokens: 8, messages: [{ role: 'user', content: 'hi' }],
      }),
      (err) => {
        assert.ok(err instanceof Anthropic.NotFoundError || err instanceof Anthropic.BadRequestError,
          `expected NotFoundError/BadRequestError, got ${err?.constructor?.name} (${err?.status}): ${err?.message}`);
        assert.ok(typeof err.message === 'string' && err.message.length > 0);
        note(`${err.constructor.name} ${err.status}`);
        return true;
      },
    );
  });

  caseTest('8b', sdk, async () => {
    const bad = new Anthropic({ apiKey: 'conformance-wrong-key', baseURL: cfg.anthropicBaseURL, maxRetries: 0, timeout: cfg.timeoutMs });
    await assert.rejects(
      bad.messages.create({ model, max_tokens: 8, messages: [{ role: 'user', content: 'hi' }] }),
      (err) => {
        assert.ok(err instanceof Anthropic.AuthenticationError,
          `expected AuthenticationError, got ${err?.constructor?.name} (${err?.status})`);
        return true;
      },
    );
  }, { skipReason: cfg.badKey ? undefined : 'CONFORMANCE_BAD_KEY_EXPECT_401 not set' });

  caseTest('9', sdk, async (note) => {
    const ac = new AbortController();
    const stream = anthropic.messages.stream({
      model, max_tokens: 400, messages: [{ role: 'user', content: 'Write a long story about a lighthouse keeper.' }],
    }, { signal: ac.signal });
    let deltas = 0; let abortedAt;
    stream.on('text', () => {
      deltas++;
      if (deltas === 3) { abortedAt = Date.now(); ac.abort(); }
    });
    await within(assert.rejects(stream.finalMessage(), (err) => {
      assert.ok(err instanceof Anthropic.APIUserAbortError, `expected APIUserAbortError, got ${err?.constructor?.name}: ${err?.message}`);
      return true;
    }), 15000, 'aborted stream');
    const ms = Date.now() - abortedAt;
    assert.ok(ms < 2000, `abort took ${ms} ms to reject`);
    note(`rejected ${ms} ms after abort`);
  });

  caseTest('10', sdk, async (note) => {
    const t0 = Date.now();
    const runs = Array.from({ length: 20 }, (_, i) => (async () => {
      const m = await anthropic.messages.stream({
        model, max_tokens: 24, messages: [{ role: 'user', content: `Say the number ${i + 1} in words.` }],
      }).finalMessage();
      assert.ok(m.stop_reason, `stream ${i} has no stop_reason`);
      return m;
    })());
    const settled = await Promise.allSettled(runs);
    const failed = settled.filter((s) => s.status === 'rejected');
    assert.equal(failed.length, 0, `${failed.length}/20 failed: ${failed[0]?.reason?.message}`);
    note(`20/20 in ${((Date.now() - t0) / 1000).toFixed(1)} s`);
  });

  caseTest('H', sdk, async () => {
    const { response: r1 } = await anthropic.messages.create({
      model, max_tokens: 8, messages: [{ role: 'user', content: 'hi' }],
    }).withResponse();
    assertSongbirdHeaders(r1.headers, 'non-streamed');
    const { data: s, response: r2 } = await anthropic.messages.create({
      model, max_tokens: 8, stream: true, messages: [{ role: 'user', content: 'hi' }],
    }).withResponse();
    for await (const _ of s) { /* drain */ }
    assertSongbirdHeaders(r2.headers, 'streamed');
  }, { skipReason: cfg.headers ? undefined : 'CONFORMANCE_EXPECT_HEADERS not set' });
});
