SHELL := /bin/sh

.PHONY: build test vet lint openapi helm-lint helm-template verify dev-up dev-down

build:
	go build ./...

test:
	go test ./...

vet:
	go vet ./...

lint:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt needed for:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	go vet ./...

openapi:
	python3 -c "import yaml; yaml.safe_load(open('api/openapi/control-plane.yaml'))"
	python3 scripts/check_openapi.py

helm-lint:
	helm lint deploy

helm-template:
	helm template agento deploy > /dev/null

verify: lint test openapi helm-lint helm-template

dev-up:
	colima start --cpu 6 --memory 12 --disk 60 --kubernetes --kubernetes-version v1.34.3+k3s1 --kubernetes-disable=traefik

dev-down:
	colima stop
