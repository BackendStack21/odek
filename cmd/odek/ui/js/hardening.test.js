import test from 'node:test';
import assert from 'node:assert/strict';
import { isSafeHref } from './markdown.js';
import { sourceURLs } from './results.js';
import { extractReferenceTokens } from './session-references.js';

test('isSafeHref rejects scheme-relative http:/api and https:/api bypasses', () => {
  assert.equal(isSafeHref('http:/api/sessions'), false);
  assert.equal(isSafeHref('https:/api/shutdown'), false);
  assert.equal(isSafeHref('http:api/sessions'), false);
  assert.equal(isSafeHref('http:/../api/shutdown'), false);
  assert.equal(isSafeHref('https://example.com/docs'), true);
  assert.equal(isSafeHref('mailto:ops@example.com'), true);
});

test('sourceURLs rejects URLs carrying token query parameters', () => {
  const text = 'See https://example.com/a?token=secret123 and https://example.com/ok?page=1 and https://example.com/b?x=1&token=abc';
  assert.deepEqual(sourceURLs(text), ['https://example.com/ok?page=1']);
});

test('extractReferenceTokens ignores prototype keys and non-string tokens', () => {
  const tokens = { 'sess-1': 'tok-1' };
  const out = extractReferenceTokens('@sess:__proto__ @sess:toString @sess:constructor @sess:sess-1', (id) => tokens[id]);
  assert.deepEqual(out, { 'sess-1': 'tok-1' });
  assert.equal(Object.prototype.hasOwnProperty.call(out, '__proto__'), false);
  assert.equal(Object.prototype.hasOwnProperty.call(out, 'toString'), false);
  assert.equal(Object.prototype.hasOwnProperty.call(out, 'constructor'), false);
});
