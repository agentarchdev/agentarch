// Workspace-declared gate check for the custom-runtime acceptance fixture. It
// proves the coding wrapper runs the injected gate list in the checkout.
const assert = require('node:assert/strict');
const calc = require('../src/calc');
const sub = require('../src/sub');

assert.equal(typeof calc.add, 'function');
assert.equal(sub.subtract(5, 2), 3);
console.log('gate-check-ok');
