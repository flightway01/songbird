import { test } from 'node:test';
import assert from 'node:assert/strict';
import { clamp, sum, mean, largest, smallest, magnitude } from '../src/stats.mjs';
test('clamp', () => { assert.equal(clamp(5, 0, 3), 3); assert.equal(clamp(-1, 0, 3), 0); assert.equal(clamp(2, 0, 3), 2); assert.equal(clamp(0, 0, 3), 0); assert.equal(clamp(3, 0, 3), 3); });
test('sum', () => { assert.equal(sum([1, 2, 3]), 6); assert.equal(sum([]), 0); });
test('mean', () => { assert.equal(mean([1, 2, 3]), 2); assert.equal(mean([]), 0); });
test('largest', () => { assert.equal(largest([1, 5, 3]), 5); });
test('smallest', () => { assert.equal(smallest([4, 2, 3]), 2); });
test('magnitude', () => { assert.equal(magnitude(-3), 3); assert.equal(magnitude(3), 3); assert.equal(magnitude(0), 0); });
