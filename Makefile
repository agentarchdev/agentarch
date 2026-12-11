SHELL := /bin/sh

.PHONY: build test vet lint openapi helm-deps helm-lint helm-template verify gateway-api-crds telemetry-prereqs dev-up dev-down dev-litellm dev-litellm-down dev-litellm-logs acceptance

# Gateway API is not published as a Helm chart; the controller and our Gateway
# and HTTPRoute objects need these CRDs. The version tracks agentgateway's
# sigs.k8s.io/gateway-api dependency (v1.7.0 in agentgateway v1.8.1).
GATEWAY_API_VERSION ?= v1.7.0
GATEWAY_API_CRDS_URL ?= https://github.com/kubernetes-sigs/gateway-api/releases/download/$(GATEWAY_API_VERSION)/standard-install.yaml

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

# Resolve the remote charts (agentgateway, litellm, temporal, langfuse, the
# Collector) into deploy/charts/. Chart.lock pins them, so build is
# reproducible; update is the fallback on a checkout without the lock. Skip the
# download when every dependency is already present, so `make verify` stays a
# local check after the first build.
#
# The HTTPS dependencies need their repositories registered; a fresh runner or
# machine has none, and Helm then fails with "no repository definition". Add
# them (idempotently, with --force-update) only when a build is actually needed.
helm-deps:
	@if [ ! -f deploy/Chart.lock ]; then \
		helm repo add temporal https://go.temporal.io/helm-charts --force-update >/dev/null; \
		helm repo add langfuse https://langfuse.github.io/langfuse-k8s --force-update >/dev/null; \
		helm repo add opentelemetry https://open-telemetry.github.io/opentelemetry-helm-charts --force-update >/dev/null; \
		helm dependency update deploy; \
	elif helm dependency list deploy | grep -qE 'missing|wrong version'; then \
		helm repo add temporal https://go.temporal.io/helm-charts --force-update >/dev/null; \
		helm repo add langfuse https://langfuse.github.io/langfuse-k8s --force-update >/dev/null; \
		helm repo add opentelemetry https://open-telemetry.github.io/opentelemetry-helm-charts --force-update >/dev/null; \
		helm dependency build deploy; \
	else \
		:; \
	fi

helm-lint: helm-deps
	helm lint deploy

helm-template: helm-deps
	helm template agento deploy > /dev/null

# Explicit, cluster-only step: Gateway API has no chart to depend on.
gateway-api-crds:
	kubectl apply -f $(GATEWAY_API_CRDS_URL)

# Langfuse renders ClickHouseCluster/KeeperCluster custom resources, so its
# bundled ClickHouse needs the ClickHouse operator, and the operator's webhooks
# need cert-manager. Neither is a dependency of the agento chart: both are
# cluster-scoped platform prerequisites, installed once per cluster and pinned
# here so a fresh machine reproduces the same install. `make verify` does not
# run this because it does not touch a cluster.
CERT_MANAGER_VERSION ?= v1.21.3
CLICKHOUSE_OPERATOR_VERSION ?= 0.0.9
AGENTGATEWAY_CRDS_VERSION ?= 1.8.1

telemetry-prereqs: helm-deps gateway-api-crds
	# Helm validates every object in a release against the API before applying
	# any of it, so CRDs shipped by a dependency cannot satisfy a
	# custom resource in the same release. Apply them first.
	# Server-side apply: the AgentgatewayPolicy CRD's last-applied annotation
	# exceeds the 256 KiB client-side limit.
	helm template agentgateway-crds deploy/charts/agentgateway-crds-$(AGENTGATEWAY_CRDS_VERSION).tgz | kubectl apply --server-side -f -
	kubectl label crd agentgatewaybackends.agentgateway.dev agentgatewaymodels.agentgateway.dev agentgatewayparameters.agentgateway.dev agentgatewaypolicies.agentgateway.dev app.kubernetes.io/managed-by=Helm --overwrite
	kubectl annotate crd agentgatewaybackends.agentgateway.dev agentgatewaymodels.agentgateway.dev agentgatewayparameters.agentgateway.dev agentgatewaypolicies.agentgateway.dev meta.helm.sh/release-name=agento meta.helm.sh/release-namespace=control-plane --overwrite
	helm upgrade --install cert-manager oci://quay.io/jetstack/charts/cert-manager \
		--version $(CERT_MANAGER_VERSION) \
		-n cert-manager --create-namespace \
		--set crds.enabled=true --wait --timeout 5m
	helm upgrade --install clickhouse-operator oci://ghcr.io/clickhouse/clickhouse-operator-helm \
		--version $(CLICKHOUSE_OPERATOR_VERSION) \
		-n clickhouse-operator-system --create-namespace --wait --timeout 5m

# Local install of the telemetry path. Two passes are required: Temporal's
# schema setup runs as a pre-upgrade hook, and it reads the
# litellm-dbcredentials Secret that the LiteLLM subchart creates as a normal
# resource, after hooks. A single pass fails with the hook's init container in
# CreateContainerConfigError. The first pass installs everything else and
# waits for the Postgres StatefulSet; the second adds Temporal.
telemetry-install: telemetry-prereqs
	# Every Secret the stack mounts comes from one idempotent script, so a
	# fresh checkout reproduces the acceptance instead of relying on Secrets
	# someone created by hand. See scripts/dev/bootstrap-secrets.sh.
	bash scripts/dev/bootstrap-secrets.sh
	helm upgrade --install agento deploy -f deploy/values-local.yaml --set control-plane.enabled=false --set temporal.enabled=false -n control-plane --timeout 15m
	kubectl -n control-plane wait --for=condition=ready pod/agento-postgresql-0 --timeout=5m
	helm upgrade --install agento deploy -f deploy/values-local.yaml --set control-plane.enabled=false -n control-plane --timeout 15m

# End-to-end proof of the run API slice. It is re-runnable on an installed
# cluster and writes ledger/evidence/acceptance-<timestamp>.md.
acceptance:
	bash scripts/acceptance/run-slice.sh

verify: lint test openapi helm-lint helm-template

dev-up:
	colima start --cpu 6 --memory 12 --disk 60 --kubernetes --kubernetes-version v1.34.3+k3s1 --kubernetes-disable=traefik

dev-down:
	colima stop

dev-litellm:
	docker compose -f dev/compose.yaml up -d

dev-litellm-down:
	docker compose -f dev/compose.yaml down

dev-litellm-logs:
	docker compose -f dev/compose.yaml logs -f litellm
