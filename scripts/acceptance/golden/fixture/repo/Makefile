SHELL := /bin/sh

.PHONY: verify

# The fixture's gate is deliberately small: every evaluation run pays it, so it
# must compile and test the whole module in seconds.
verify:
	go build ./...
	go test ./...
