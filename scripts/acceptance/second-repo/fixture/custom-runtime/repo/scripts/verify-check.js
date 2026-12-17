// Workspace-declared verify check for the custom-runtime acceptance fixture.
// Besides checking the change, it records the verify container's constraints
// in its captured output: uid, read-only root filesystem, writable HOME, and
// that the repository token was scrubbed before running repository checks.
const fs = require('node:fs');
const calc = require('../src/calc');
const sub = require('../src/sub');

if (typeof calc.add !== 'function' || sub.subtract(5, 2) !== 3) {
  console.error('verify-check: requested change missing');
  process.exit(1);
}
const uid = typeof process.getuid === 'function' ? process.getuid() : -1;
let rootfs = 'writable';
try {
  fs.writeFileSync('/agentarch-root-probe', 'probe');
  fs.unlinkSync('/agentarch-root-probe');
} catch {
  rootfs = 'readonly';
}
let homeWritable = 'no';
try {
  fs.writeFileSync(process.env.HOME + '/.verify-home-probe', 'probe');
  homeWritable = 'yes';
} catch {}
const tokenSet = process.env.GIT_TOKEN ? 'yes' : 'no';
const nodeVersion = process.version;
console.log(
  `verify-check-ok uid=${uid} rootfs=${rootfs} home_writable=${homeWritable} git_token_set=${tokenSet} node=${nodeVersion}`
);
