const test = require('node:test');
const assert = require('node:assert/strict');
const { add } = require('../src/calc');

test('add', () => {
  assert.equal(add(1, 2), 3);
  assert.equal(add(-1, 4), 3);
});
