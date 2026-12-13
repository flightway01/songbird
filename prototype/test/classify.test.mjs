import { test } from 'node:test';
import assert from 'node:assert/strict';
import { classify, buildIndex, detectKind } from '../src/classify.mjs';

const map = {
  repos: [
    { name: 'mesh', files: [{ path: 'crates/net/src/peer.rs' }, { path: 'crates/net/src/lib.rs' }, { path: 'crates/mesh-host/src/run.rs' }], symbols: [{ name: 'PeerTable', file: 'crates/net/src/peer.rs' }, { name: 'new', file: 'x' }, { name: 'retry', file: 'x' }, { name: 'with_backoff', file: 'x' }] },
    { name: 'web-app', files: [{ path: 'src/pages/index.astro' }, { path: 'src/lib/cart.ts' }], symbols: [{ name: 'addToCart', file: 'src/lib/cart.ts' }] },
  ],
};
const index = buildIndex(map);
const req = (content, headers = {}, extra = {}) => ({ headers, body: { messages: [{ role: 'user', content }], ...extra } });

test('header repo and task win over everything', () => {
  const c = classify(req('where is addToCart defined?', { 'x-songbird-repo': 'mesh', 'x-songbird-task': 'build' }), index);
  assert.equal(c.repo, 'mesh');
  assert.equal(c.repoSource, 'header');
  assert.equal(c.kind, 'build');
  assert.equal(c.kindSource, 'header');
});

test('metadata.repo is used when no header', () => {
  const c = classify(req('hello', {}, { metadata: { repo: 'web-app' } }), index);
  assert.equal(c.repo, 'web-app');
  assert.equal(c.repoSource, 'metadata');
});

test('index matching: paths, basenames, symbols, repo name', () => {
  assert.equal(classify(req('fix crates/net/src/peer.rs please'), index).repo, 'mesh');
  assert.equal(classify(req('change cart.ts to round prices'), index).repo, 'web-app');
  assert.equal(classify(req('rename PeerTable'), index).repo, 'mesh');
  assert.equal(classify(req('in web-app, add a button'), index).repo, 'web-app');
  const c = classify(req('write a haiku'), index);
  assert.equal(c.repo, null);
  assert.equal(c.repoSource, 'none');
  // short symbols (< 4 chars) are ignored
  assert.equal(classify(req('call new'), index).repo, null);
  // plain English words are not treated as symbols; identifier-shaped ones are
  assert.equal(classify(req('add a retry to the loop'), index).repo, null);
  assert.equal(classify(req('use with_backoff here'), index).repo, 'mesh');
  // hyphenated directory names count as path-like
  assert.equal(classify(req('what does mesh-host do'), index).repo, 'mesh');
});

test('kind heuristics in order: verify, research, build', () => {
  assert.equal(detectKind('review where this is used'), 'verify');
  assert.equal(detectKind('Is this right? x = y'), 'verify');
  assert.equal(detectKind('find the bug in parse()'), 'verify');
  assert.equal(detectKind('where is the router configured'), 'research');
  assert.equal(detectKind('how does the cache expire'), 'research');
  assert.equal(detectKind('add a retry to fetchUser?'), 'research');
  assert.equal(detectKind('add a retry to fetchUser'), 'build');
});

test('kind uses the last user message', () => {
  const c = classify({ headers: {}, body: { messages: [
    { role: 'system', content: 'you review code' },
    { role: 'user', content: 'explain this' },
    { role: 'assistant', content: 'sure' },
    { role: 'user', content: [{ type: 'text', text: 'now implement it' }] },
  ] } }, index);
  assert.equal(c.kind, 'build');
});
