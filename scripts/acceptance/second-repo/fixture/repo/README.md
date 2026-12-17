# secondrepo fixture

A small non-AgentArch Go module used by the second-repository coding-harness
check. Its `make verify` gate builds and tests the module; the test imports
`github.com/google/go-cmp`, a module that is not in the coding-harness image's
baked module cache, so the gate must fetch it through the image's module proxy
path into the writable per-run module cache.

The check builds this directory into a fresh local bare origin with fixed
commit metadata, so the base commit is the same on every machine. Do not add
`deploy/charts/` artifacts or other non-Go content here.
