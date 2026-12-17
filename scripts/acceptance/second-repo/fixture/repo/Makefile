SHELL := /bin/sh

.PHONY: verify

# The repository's own gate. The coding harness runs `go build ./...` and then
# this target inside a read-only-root container; the test imports go-cmp,
# which is not in the image's baked module cache, to exercise the per-run
# module cache and GOPROXY path.
verify:
	go build ./...
	go test ./...
