// classify: which repo and which kind of task an incoming request is about. Keyword-based.
import { basename } from 'node:path';

const VERIFY = /\b(review|verify|check|audit|find the bug)\b|\bis this (right|correct)\b/i;
const IDENT = /[a-z][A-Z]|_|\d|^[A-Z][a-z]+[A-Z]/;
const RESEARCH =/\b(where|why|which|who|how does|explain|investigate|look into|research)\b/i;

export function textOf(content) {
  if (typeof content === 'string') return content;
  if (Array.isArray(content)) return content.map((p) => (typeof p === 'string' ? p : p?.text ?? '')).join(' ');
  return '';
}

/** Precompute lookup sets for each mapped repo. */
export function buildIndex(map) {
  return (map?.repos || []).filter((r) => !r.error).map((r) => {
    const paths = new Set((r.files || []).map((f) => f.path.toLowerCase()));
    const bases = new Set((r.files || []).map((f) => basename(f.path).toLowerCase()));
    const symbols = new Set((r.symbols || []).map((s) => s.name).filter((n) => n.length >= 4));
    const dirs = new Set();
    for (const p of paths) { const parts = p.split('/'); for (const d of parts.slice(0, -1)) dirs.add(d); }
    return { name: r.name, paths, bases, symbols, dirs };
  });
}

export function scoreRepos(text, index) {
  const tokens = text.match(/[A-Za-z0-9_.\-/$]+/g) || [];
  const lower = text.toLowerCase();
  return index.map((r) => {
    const hits = new Set();
    if (lower.includes(r.name.toLowerCase())) hits.add(`name:${r.name}`);
    for (const raw of tokens) {
      const t = raw.replace(/^[./]+|[.,:;]+$/g, '');
      if (!t) continue;
      const tl = t.toLowerCase();
      if (tl.includes('/')) {
        if (r.paths.has(tl) || [...r.paths].some((p) => p.endsWith(`/${tl}`) || p.startsWith(`${tl}/`))) hits.add(`path:${t}`);
      } else if (tl.includes('.') && r.bases.has(tl)) hits.add(`file:${t}`);
      else if (/[-_]/.test(tl) && r.dirs.has(tl)) hits.add(`path:${t}`);
      // Only identifier-shaped words count as symbols (camelCase, snake_case, digits, PascalCase):
      // plain English words like "retry" or "list" are also symbol names in big repos.
      else if (IDENT.test(t) && r.symbols.has(t)) hits.add(`symbol:${t}`);
    }
    return { repo: r.name, score: hits.size, hits: [...hits].slice(0, 10) };
  }).sort((a, b) => b.score - a.score);
}

export function detectKind(lastUser) {
  const t = String(lastUser || '').trim();
  if (VERIFY.test(t)) return 'verify';
  if (RESEARCH.test(t) || t.endsWith('?')) return 'research';
  return 'build';
}

const header = (headers, name) => {
  if (!headers) return undefined;
  const v = typeof headers.get === 'function' ? headers.get(name) : headers[name] ?? headers[name.toLowerCase()];
  return Array.isArray(v) ? v[0] : v || undefined;
};

/**
 * classify({headers, body}, index) -> {repo, kind, repoSource, kindSource, scores}
 * index from buildIndex(map).
 */
export function classify({ headers, body }, index) {
  const messages = Array.isArray(body?.messages) ? body.messages : [];
  const userMsgs = messages.filter((m) => m.role === 'user').map((m) => textOf(m.content));
  const allText = messages.filter((m) => m.role !== 'assistant').map((m) => textOf(m.content)).join('\n');
  const last = userMsgs[userMsgs.length - 1] || '';
  let repo = null, repoSource = 'none', scores = [];
  const hRepo = header(headers, 'x-songbird-repo') || body?.metadata?.repo;
  if (hRepo) {
    const known = index.find((r) => r.name.toLowerCase() === String(hRepo).toLowerCase());
    repo = known ? known.name : String(hRepo);
    repoSource = header(headers, 'x-songbird-repo') ? 'header' : 'metadata';
  } else {
    scores = scoreRepos(allText, index);
    if (scores.length && scores[0].score > 0 && (scores.length === 1 || scores[0].score > scores[1].score)) {
      repo = scores[0].repo;
      repoSource = 'index';
    } else if (scores.length > 1 && scores[0].score > 0) {
      repoSource = 'tie';
    }
  }
  const hKind = header(headers, 'x-songbird-task');
  let kind, kindSource;
  if (hKind && ['build', 'verify', 'research'].includes(String(hKind).toLowerCase())) { kind = String(hKind).toLowerCase(); kindSource = 'header'; }
  else { kind = detectKind(last); kindSource = 'keywords'; }
  return { repo, kind, repoSource, kindSource, scores: scores.map(({ repo: r, score, hits }) => ({ repo: r, score, hits })) };
}
