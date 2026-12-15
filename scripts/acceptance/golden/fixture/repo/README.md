# Golden fixture repository

A small Go module used only by the golden-set evaluation. Cards in
`scripts/acceptance/golden/cards/` target its functions at a pinned base
commit. `make verify` is the gate the coding wrapper runs after the harness.

Nothing here is production code. The module is separate from the platform
module so `go test ./...` at the repository root does not run fixture tests.
