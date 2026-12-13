// Model clients. Two kinds: "openai" (any OpenAI-compatible /chat/completions, e.g. Ollama, Mesh LLM)
// and "anthropic" (Claude Messages API). No SDKs: plain fetch, zero dependencies.
//
// Anthropic request shape follows the claude-api skill (cached 2026-11): POST /v1/messages with
// headers x-api-key, anthropic-version: 2026-10-21, content-type. On that API version (and on
// Claude Opus 5.5 regardless) temperature/top_p/top_k are rejected with a 400, so none are sent.
// Opus 5.5 always thinks (adaptive); thinking blocks are skipped, only text blocks are read.

export const ANTHROPIC_VERSION = '2026-10-21';
export const DEFAULT_ANTHROPIC_BASE = 'https://api.anthropic.com';
// Thinking models (qwen3.5 on Ollama) spend output tokens on reasoning before the answer;
// 8192 leaves room so the answer is not cut off. Override per model with "maxTokens".
export const DEFAULT_OPENAI_MAX_TOKENS = 8192;
// Non-streaming default suggested by the claude-api skill.
export const DEFAULT_ANTHROPIC_MAX_TOKENS = 16000;

export class ModelError extends Error {
  constructor(type, message, extra = {}) {
    super(message);
    this.type = type; // 'unreachable' | 'timeout' | 'http'
    Object.assign(this, extra);
  }
}

export function stripThink(text) {
  let s = String(text ?? '');
  s = s.replace(/<think>[\s\S]*?<\/think>/gi, '');
  s = s.replace(/^[\s\S]*?<\/think>/i, ''); // opening tag eaten by the template
  s = s.replace(/<think>[\s\S]*$/i, ''); // unterminated thinking (cut off)
  return s.trim();
}

function redact(text, secrets) {
  let s = String(text);
  for (const v of secrets) if (v && v.length >= 6) s = s.split(v).join('[hidden]');
  return s;
}

function toText(content) {
  if (typeof content === 'string') return content;
  if (Array.isArray(content)) return content.map((p) => (typeof p === 'string' ? p : p?.type === 'text' ? p.text ?? '' : '')).join('');
  return '';
}

/** Build the conversation as [{role, content:string}] from either `messages` or `user`. */
function conversation({ system, user, messages }) {
  const msgs = [];
  if (system) msgs.push({ role: 'system', content: system });
  if (Array.isArray(messages)) for (const m of messages) msgs.push({ role: m.role, content: toText(m.content) });
  else msgs.push({ role: 'user', content: String(user ?? '') });
  return msgs;
}

export function buildOpenAIRequest(model, input, env = process.env) {
  const headers = { 'content-type': 'application/json' };
  const key = model.apiKeyEnv ? env[model.apiKeyEnv] : null;
  if (key) headers.authorization = `Bearer ${key}`;
  const body = {
    model: model.model ?? model.id,
    messages: conversation(input),
    temperature: 0,
    stream: false,
    max_tokens: input.maxTokens ?? model.maxTokens ?? DEFAULT_OPENAI_MAX_TOKENS,
  };
  if (model.reasoningEffort) body.reasoning_effort = model.reasoningEffort;
  return { url: `${String(model.baseUrl).replace(/\/+$/, '')}/chat/completions`, headers, body, secrets: [key] };
}

export function readOpenAIResponse(json) {
  const choice = json?.choices?.[0] ?? {};
  const raw = toText(choice.message?.content);
  const reasoning = choice.message?.reasoning ?? choice.message?.reasoning_content ?? null;
  const thinkMatch = raw.match(/<think>([\s\S]*?)(<\/think>|$)/i);
  return {
    text: stripThink(raw),
    reasoning: reasoning || (thinkMatch ? thinkMatch[1].trim() : null),
    finish: choice.finish_reason ?? null,
    tokensIn: json?.usage?.prompt_tokens ?? null,
    tokensOut: json?.usage?.completion_tokens ?? null,
  };
}

/** OpenAI-shaped messages -> Anthropic Messages shape (text only). */
export function toAnthropicMessages(msgs) {
  const system = msgs.filter((m) => m.role === 'system').map((m) => m.content).join('\n\n');
  const out = [];
  for (const m of msgs) {
    if (m.role === 'system') continue;
    const role = m.role === 'assistant' ? 'assistant' : 'user';
    const last = out[out.length - 1];
    if (last && last.role === role) last.content += `\n\n${m.content}`;
    else out.push({ role, content: m.content });
  }
  if (out.length && out[0].role !== 'user') out.unshift({ role: 'user', content: '(conversation continues)' });
  return { system, messages: out };
}

export function buildAnthropicRequest(model, input, env = process.env) {
  const key = model.apiKeyEnv ? env[model.apiKeyEnv] : null;
  if (!key) throw new ModelError('unreachable', `no key: env ${model.apiKeyEnv || '(apiKeyEnv not set in config)'} is not set`);
  const { system, messages } = toAnthropicMessages(conversation(input));
  const body = {
    model: model.model ?? model.id,
    max_tokens: input.maxTokens ?? model.maxTokens ?? DEFAULT_ANTHROPIC_MAX_TOKENS,
    messages,
  };
  if (system) body.system = system;
  if (model.effort) body.output_config = { effort: model.effort };
  const base = String(model.baseUrl || DEFAULT_ANTHROPIC_BASE).replace(/\/+$/, '');
  return {
    url: `${base}/v1/messages`,
    headers: { 'x-api-key': key, 'anthropic-version': ANTHROPIC_VERSION, 'content-type': 'application/json' },
    body,
    secrets: [key],
  };
}

export function readAnthropicResponse(json) {
  const blocks = Array.isArray(json?.content) ? json.content : [];
  const text = blocks.filter((b) => b?.type === 'text' && typeof b.text === 'string').map((b) => b.text).join('');
  const stop = json?.stop_reason ?? null;
  return {
    text: text.trim(),
    reasoning: null,
    finish: stop === 'end_turn' ? 'stop' : stop === 'max_tokens' ? 'length' : stop === 'refusal' ? 'content_filter' : stop,
    tokensIn: json?.usage?.input_tokens ?? null,
    tokensOut: json?.usage?.output_tokens ?? null,
  };
}

/**
 * ask(model, {system, user | messages, maxTokens, timeoutMs}) -> {text, reasoning, finish, ms, tokensIn, tokensOut}
 * Throws ModelError of type unreachable | timeout | http.
 */
export async function ask(model, input, { env = process.env, fetchImpl = fetch, timeoutMs } = {}) {
  const t = input.timeoutMs ?? timeoutMs ?? model.timeoutMs ?? 120000;
  const req = model.kind === 'anthropic' ? buildAnthropicRequest(model, input, env) : buildOpenAIRequest(model, input, env);
  const t0 = Date.now();
  let res;
  try {
    res = await fetchImpl(req.url, { method: 'POST', headers: req.headers, body: JSON.stringify(req.body), signal: AbortSignal.timeout(t) });
  } catch (e) {
    if (e?.name === 'TimeoutError' || e?.name === 'AbortError') throw new ModelError('timeout', `${model.id}: no answer within ${t} ms`, { ms: Date.now() - t0 });
    throw new ModelError('unreachable', `${model.id}: ${redact(e?.cause?.code || e?.message || e, req.secrets)} (${req.url})`, { ms: Date.now() - t0 });
  }
  let bodyText;
  try { bodyText = await res.text(); } catch (e) {
    if (e?.name === 'TimeoutError' || e?.name === 'AbortError') throw new ModelError('timeout', `${model.id}: no answer within ${t} ms`, { ms: Date.now() - t0 });
    throw new ModelError('unreachable', `${model.id}: connection dropped while reading the reply`, { ms: Date.now() - t0 });
  }
  const ms = Date.now() - t0;
  if (!res.ok) throw new ModelError('http', `${model.id}: HTTP ${res.status}: ${redact(bodyText.slice(0, 300), req.secrets)}`, { status: res.status, ms });
  let json;
  try { json = JSON.parse(bodyText); } catch { throw new ModelError('http', `${model.id}: reply was not JSON`, { status: res.status, ms }); }
  const out = model.kind === 'anthropic' ? readAnthropicResponse(json) : readOpenAIResponse(json);
  return { ...out, ms };
}
