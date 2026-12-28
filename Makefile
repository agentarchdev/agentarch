SHELL := /bin/sh

.PHONY: build test vet lint openapi specialist-acceptance runtime-builder-test factory-validate recipe-validate factory-sync factoryctl-image factoryctl-image-check helm-deps helm-deps-test helm-lint helm-template chart-render-matrix install-helper-test verify gateway-api-crds telemetry-prereqs dev-up dev-down dev-litellm dev-litellm-down dev-litellm-logs acceptance acceptance-production factory-sync-live second-repo-harness custom-runtime-harness observability-deps observability-verify observability-log-check observability observability-down langfuse-cleanup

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

# The same loader CI and the platform run. It names the file and the field of
# every finding; a team fixes one pull request rather than one run at a time.
factory-validate:
	go run ./cmd/factoryctl validate --source factory
	go run ./cmd/factoryctl validate --source examples --catalog factory/catalog.yaml

# Validate the shipped runtime recipe against the pinned platform harness base
# manifest. The check proves the recipe schema, base repository and digest
# equality against the published manifest.
recipe-validate:
	go run ./cmd/factoryctl validate-recipe --file runtimes/recipes/go-helm.yaml --harness-base-manifest runtimes/harness-base.yaml

# Publish the validated tree as immutable, digest-versioned snapshots plus one
# pointer per workspace. The local loop; the control plane runs the same code
# against FACTORY_SOURCE_DIR. The list is the platform-owned allow-list: a
# workspace is not published unless it is named here.
FACTORY_NAMESPACE ?= control-plane
FACTORY_WORKSPACES ?= ws-acceptance
factory-sync:
	go run ./cmd/factoryctl sync --source factory --namespace $(FACTORY_NAMESPACE) --workspaces $(FACTORY_WORKSPACES)

# The validator as a container image. `factoryctl-image-check` is the same
# smoke test the publish workflow runs: build, then validate this repository's
# own tree with the image a configuration repository would pull. Both stages
# are pinned; see docs/team-config.md (Validator image).
FACTORYCTL_IMAGE ?= ghcr.io/agentarchdev/agentarch/factoryctl:dev
factoryctl-image:
	docker build --build-arg VERSION=dev -t $(FACTORYCTL_IMAGE) .

factoryctl-image-check: factoryctl-image
	docker run --rm --network none \
		-v "$(CURDIR):/repo:ro" \
		$(FACTORYCTL_IMAGE) validate --source /repo/factory
	docker run --rm --network none \
		-v "$(CURDIR):/repo:ro" \
		$(FACTORYCTL_IMAGE) validate --source /repo/examples --catalog /repo/factory/catalog.yaml

# Resolve the remote charts (agentgateway, litellm, temporal, tempo, the
# Collector) into deploy/charts/. Chart.lock pins them, so build is
# reproducible; update is the fallback on a checkout without the lock. Skip the
# download when every dependency is ok or unpacked (a local chart directory),
# so `make verify` stays a local check after the first build. Any other status,
# including a stale `misnamed` archive left over from a chart rename, rebuilds.
#
# The HTTPS dependencies need their repositories registered; a fresh runner or
# machine has none, and Helm then fails with "no repository definition". Add
# them (idempotently, with --force-update) only when a build is actually needed.
helm-deps:
	@if [ ! -f deploy/Chart.lock ]; then \
		helm repo add temporal https://go.temporal.io/helm-charts --force-update >/dev/null; \
		helm repo add grafana https://grafana.github.io/helm-charts --force-update >/dev/null; \
		helm repo add opentelemetry https://open-telemetry.github.io/opentelemetry-helm-charts --force-update >/dev/null; \
		helm dependency update deploy; \
	elif helm dependency list deploy | awk -F '\t' 'NR > 1 && NF >= 4 { gsub(/[[:space:]]/, "", $$4); if ($$4 != "ok" && $$4 != "unpacked") need = 1 } END { exit !need }'; then \
		helm repo add temporal https://go.temporal.io/helm-charts --force-update >/dev/null; \
		helm repo add grafana https://grafana.github.io/helm-charts --force-update >/dev/null; \
		helm repo add opentelemetry https://open-telemetry.github.io/opentelemetry-helm-charts --force-update >/dev/null; \
		helm dependency build deploy; \
	else \
		:; \
	fi

# Production defaults intentionally refuse to render without an existing
# Secret, an external Temporal/LiteLLM/gateway/OTLP endpoint and digest-pinned
# images. Lint both supported profiles rather than the bare defaults, which
# are covered as a fail-fast case by chart-render-matrix.
helm-lint: helm-deps
	helm lint deploy -f deploy/values-production.example.yaml
	helm lint deploy -f deploy/values-local.yaml

helm-template: helm-deps
	@set -e; prod=$$(mktemp); local=$$(mktemp); trap 'rm -f "$$prod" "$$local"' EXIT; \
	factoryctl=$$(python3 scripts/release-manifest.py get --path components.factoryctl.reference); \
	helm template agentarch deploy -n agentarch -f deploy/values-production.example.yaml > "$$prod"; \
	helm template agentarch deploy -n control-plane -f deploy/values-local.yaml \
		--set control-plane.enabled=true \
		--set existingSecret=agentarch-control-plane \
		--set-json 'devSecrets=null' > "$$local"; \
	helm template agentarch deploy \
		-f deploy/values-production.example.yaml \
		--set control-plane.factory.git.repositories.acceptance=agentarchdev/agentarch \
		| grep -q 'acceptance=agentarchdev/agentarch'; \
	grep -q 'GITHUB_PULL_WEBHOOK_SECRET' "$$prod"; \
	grep -q 'githubPullWebhookSecret' "$$prod"; \
	grep -q 'name: DATABASE_URL' "$$prod"; \
	grep -q 'key: databaseUrl' "$$prod"; \
	grep -q 'name: MIGRATION_DATABASE_URL' "$$prod"; \
	grep -q 'key: migrationDatabaseUrl' "$$prod"; \
	grep -q 'AGENTARCH_ENV: "production"' "$$prod"; \
	grep -q 'AUTH_MODE: "oidc"' "$$prod"; \
	grep -q 'AGENTARCH_CLAIMS_PRIVATE_KEY_FILE' "$$prod"; \
	! grep -q 'CONTROL_PLANE_DEV_AUTH_TOKEN' "$$prod"; \
	grep -q 'helm.sh/hook": pre-install,pre-upgrade' "$$prod"; \
	grep -q 'serviceAccountName: default' "$$prod"; \
	grep -q 'automountServiceAccountToken: false' "$$prod"; \
	grep -Fq "$$factoryctl" "$$prod"; \
	grep -q 'readinessProbe' "$$prod"; \
	grep -q 'path: /readyz' "$$prod"; \
	grep -q 'path: /healthz' "$$prod"; \
	grep -q 'GITHUB_BOARD_LOGINS: "agentarch-board"' "$$local"; \
	grep -q 'CONTROL_PLANE_DEV_AUTH_TOKEN' "$$local"; \
	grep -Fq "image: \"$$factoryctl\"" "$$local"; \
	grep -q 'serviceAccountName: default' "$$local"; \
	grep -q 'automountServiceAccountToken: false' "$$local"; \
	grep -q 'name: agentarch-otel-collector' "$$local"; \
	grep -q 'kind: SandboxTemplate' "$$local"

# Network-free check that the chart-dependency recipes rebuild on any status
# other than ok/unpacked, including a stale misnamed archive, while an
# already-resolved tree stays on the no-op path.
helm-deps-test:
	bash -n scripts/helm-deps-test.sh
	bash scripts/helm-deps-test.sh

# The pre-install Secret helper is cluster-free tested with a fake kubectl; it
# covers dry-run, creation, idempotent reruns, existing-Secret preservation,
# explicit rotation, missing-input failure and no secret leakage. It is a
# prerequisite of chart-render-matrix as well as verify so the CI chart job
# runs it too.
install-helper-test:
	bash -n scripts/install/prepare-secrets.sh
	bash -n scripts/install/prepare-secrets-test.sh
	bash scripts/install/prepare-secrets-test.sh
	bash -n scripts/dev/preflight-local-upgrade.sh
	bash -n scripts/dev/preflight-local-upgrade-test.sh
	bash scripts/dev/preflight-local-upgrade-test.sh

# The host-free builder runner script is exercised with stub docker/timeout/
# cosign/context-generator binaries: stage failure mapping, result JSON, log
# redaction and digest-only push arguments.
runtime-builder-test:
	bash -n scripts/runtime-builder-test.sh
	sh -n runtimes/builder/build.sh
	sh -n runtimes/builder/registry-login.sh
	bash scripts/runtime-builder-test.sh

# The cross-field contract lives in deploy/templates/_validate.tpl and
# deploy/values.schema.json. The matrix lints both supported profiles, renders
# feature combinations (CA bundle, Temporal mTLS, external Collector exporter,
# registry mirroring, external proxy, migration hook modes) and asserts the
# production defaults fail fast for each missing requirement.
chart-render-matrix: helm-deps helm-deps-test install-helper-test
	./scripts/chart-render-matrix.sh

# Release pin manifest: single generated source for published chart/image/
# factoryctl/egress-proxy/harness-base and base-image digests. `check` and the
# fixture tests are cluster-free and network-free; publish workflows emit an
# updated manifest artifact using the update subcommand.
release-manifest-check:
	python3 scripts/release-manifest.py check

release-manifest-test:
	python3 scripts/release-manifest-test.py

# The run pod's egress boundary is a platform control, so it is checked against
# the rendered chart rather than trusted to review. The strict gateway and
# collector namespaces come from the local dev profile, which is the profile
# the egress proof installs; production uses configurable destinations covered
# by chart-render-matrix. `check-egress-live` is the cluster-only companion.
egress-policy: helm-deps
	helm template agentarch deploy -n control-plane -f deploy/values-local.yaml \
		--set control-plane.enabled=true \
		--set existingSecret=agentarch-control-plane \
		--set-json 'devSecrets=null' \
		| python3 scripts/check_egress_policy.py

check-egress-live:
	python3 scripts/check_egress_policy.py --live

# Explicit, cluster-only step: Gateway API has no chart to depend on.
gateway-api-crds:
	kubectl apply -f $(GATEWAY_API_CRDS_URL)

# Cluster-scoped CRDs the platform's dependencies do not ship. Tempo needs none:
# its single-binary chart stores traces on a local volume, so the ClickHouse
# operator and cert-manager are no longer prerequisites. `make verify` does not
# run this because it does not touch a cluster.
AGENTGATEWAY_CRDS_VERSION ?= 1.8.1

telemetry-prereqs: helm-deps gateway-api-crds
	# Helm validates every object in a release against the API before applying
	# any of it, so CRDs shipped by a dependency cannot satisfy a
	# custom resource in the same release. Apply them first.
	# Server-side apply: the AgentgatewayPolicy CRD's last-applied annotation
	# exceeds the 256 KiB client-side limit.
	helm template agentgateway-crds deploy/charts/agentgateway-crds-$(AGENTGATEWAY_CRDS_VERSION).tgz | kubectl apply --server-side -f -
	kubectl label crd agentgatewaybackends.agentgateway.dev agentgatewaymodels.agentgateway.dev agentgatewayparameters.agentgateway.dev agentgatewaypolicies.agentgateway.dev app.kubernetes.io/managed-by=Helm --overwrite
	kubectl annotate crd agentgatewaybackends.agentgateway.dev agentgatewaymodels.agentgateway.dev agentgatewayparameters.agentgateway.dev agentgatewaypolicies.agentgateway.dev meta.helm.sh/release-name=agentarch meta.helm.sh/release-namespace=control-plane --overwrite

# Local install of the telemetry path. Two passes are required: Temporal's
# schema setup runs as a pre-upgrade hook, and it reads the chart-rendered
# temporal-postgresql Secret and Service, which are normal resources created
# after hooks. A single pass fails with the hook's init container in
# CreateContainerConfigError. The first pass installs everything else,
# including both dev-only local Postgres StatefulSets (platform
# agentarch-postgresql and Temporal temporal-postgresql), and waits for both
# pods to be ready; the second enables Temporal. The platform Postgres remains
# for the control plane and local LiteLLM; Temporal has its own role/Secret.
telemetry-install: telemetry-prereqs
	# Fail before any Secret or Helm mutation when the local cluster still has
	# the retired Bitnami Postgres StatefulSet/layout or its legacy PVC/Secret.
	# The check is read-only and prints the explicit local reset commands;
	# it never deletes data.
	bash scripts/dev/preflight-local-upgrade.sh
	# Every Secret the stack mounts comes from one idempotent script, so a
	# fresh checkout reproduces the acceptance instead of relying on Secrets
	# someone created by hand. See scripts/dev/bootstrap-secrets.sh.
	bash scripts/dev/bootstrap-secrets.sh
	helm upgrade --install agentarch deploy -f deploy/values-local.yaml --set control-plane.enabled=false --set temporal.enabled=false -n control-plane --timeout 15m
	kubectl -n control-plane wait --for=condition=ready pod/agentarch-postgresql-0 pod/temporal-postgresql-0 --timeout=5m
	# Re-run bootstrap now that platform Postgres exists so the local runtime
	# role is created before the control plane or migrations connect.
	bash scripts/dev/bootstrap-secrets.sh
	helm upgrade --install agentarch deploy -f deploy/values-local.yaml --set control-plane.enabled=false -n control-plane --timeout 15m

# End-to-end proof of the run API slice. It is re-runnable on an installed
# cluster and writes ledger/evidence/acceptance-<timestamp>.md.
acceptance:
	bash scripts/acceptance/run-slice.sh

# Production-profile install acceptance in isolated namespaces. It creates its
# own external fixtures, disposable database/role, Temporal namespace and
# pre-created Secret, then removes them, and writes
# ledger/evidence/production-core-install-<timestamp>.md.
acceptance-production: helm-deps
	bash scripts/acceptance/prod-core-install.sh

# Chart-managed factory git-sync live acceptance in an isolated namespace on
# the current cluster. Creates a disposable in-cluster Postgres and git
# repository, installs the chart with control-plane.factory.gitSync.enabled=true,
# proves a new config commit publishes a new snapshot pointer/version without a
# host directory or manual patch, and deletes the namespace. CI runs this on a
# fresh kind cluster; locally point kubectl at colima/k3s, kind or k3d.
factory-sync-live: helm-deps
	bash scripts/acceptance/factory-sync-live.sh

# Run the published coding-harness image (the digest pinned in
# factory/catalog.yaml) with Docker against a fresh, small, non-AgentArch Go
# repository. A local bare origin and fake GitHub API replace GitHub, and a
# fake harness replaces opencode, so no model is called. The container has the
# production constraints: uid 65534, read-only root, writable /tmp and HOME,
# and no chart mask; the module cache and proxy path use the chart's unchanged
# egress allow-list. It asserts the gate passes, the commit/pull request
# contains only the requested file (no chart archives or wrapper commit), and
# follow-up runs reuse the branch and pull request. Needs Docker and network
# access to the module proxy, GitHub, and the image registry on first run.
second-repo-harness:
	go run ./scripts/acceptance/second-repo --root .

# Run the same second-repository harness with a custom non-Go runtime. It
# validates the Node.js recipe fixture against the published harness-base
# manifest, builds the runtime image from the generated Dockerfile/setup
# script, pushes it to an ephemeral local registry, activates the rendered pin
# through the config loader, and drives coding and verify through the
# dispatcher with workspace-declared Node gate/verify commands. A fake model
# gateway, fake GitHub API, fake opencode and in-memory board replace external
# services; Docker, a first-run base/registry pull and the Debian package
# mirror during the image build are real.
custom-runtime-harness:
	go run ./scripts/acceptance/second-repo --root . --custom-runtime

# Prove the external/prebuilt runtime path without live credentials. It renders
# the build context with `factoryctl runtime-context`, builds and pushes to an
# ephemeral local registry under localhost:<port>/team/runtimes, writes and
# checks an external pin with `factoryctl runtime-pin`, loads the config tree
# with the builder disabled/provider none, renders the chart's merged pull
# secrets, checks the disabled build API returns 503/401 with no worker
# activity, and runs the dispatcher, wrappers and handoff scenarios. Docker,
# Helm chart dependencies (make helm-deps), and first-run base/registry pulls
# are required; fake model, GitHub API, opencode and board replace external
# services.
prebuilt-runtime-harness:
	go run ./scripts/acceptance/second-repo --root . --prebuilt-runtime

specialist-acceptance:
	bash scripts/acceptance/specialist-workflows.sh

negative-acceptance:
	bash scripts/acceptance/negative.sh

# Live k3s transport probe for the F-13 mid-run steering design spike. Needs
# the cluster and node ssh; not part of `make verify`.
steering-probe:
	bash scripts/acceptance/steering-probe.sh

verify: lint test openapi runtime-builder-test factory-validate recipe-validate helm-deps-test install-helper-test release-manifest-check release-manifest-test helm-lint helm-template chart-render-matrix negative-acceptance egress-policy

# ==============================================================================
# Observability is optional and local. `make verify` never resolves or lints
# this chart, so a checkout without its downloaded dependencies still passes.
# ==============================================================================
OBSERVABILITY_NAMESPACE ?= observability
OBSERVABILITY_RELEASE ?= agentarch-observability
OBSERVABILITY_VALUES ?= deploy/observability/values-local.yaml

# Resolve the observability dependencies from deploy/observability/Chart.lock.
# Like helm-deps, this registers the HTTPS repositories only when a build is
# actually needed, so an already-populated tree makes no network call.
observability-deps:
	@if [ ! -f deploy/observability/Chart.lock ]; then \
		helm repo add prometheus-community https://prometheus-community.github.io/helm-charts --force-update >/dev/null; \
		helm repo add grafana https://grafana.github.io/helm-charts --force-update >/dev/null; \
		helm dependency update deploy/observability; \
	elif helm dependency list deploy/observability | awk -F '\t' 'NR > 1 && NF >= 4 { gsub(/[[:space:]]/, "", $$4); if ($$4 != "ok" && $$4 != "unpacked") need = 1 } END { exit !need }'; then \
		helm repo add prometheus-community https://prometheus-community.github.io/helm-charts --force-update >/dev/null; \
		helm repo add grafana https://grafana.github.io/helm-charts --force-update >/dev/null; \
		helm dependency build deploy/observability; \
	else \
		:; \
	fi

observability-verify: observability-deps
	helm lint deploy/observability
	helm lint deploy/observability -f deploy/observability/values-local.yaml
	helm template $(OBSERVABILITY_RELEASE) deploy/observability \
		-n $(OBSERVABILITY_NAMESPACE) \
		-f deploy/observability/values-local.yaml > /tmp/agentarch-observability-rendered.yaml
	@bash scripts/observability/check-rbac.sh /tmp/agentarch-observability-rendered.yaml
	@bash scripts/observability/check-redaction.sh /tmp/agentarch-observability-rendered.yaml
	@for f in deploy/observability/dashboards/*.json; do \
		python3 -m json.tool "$$f" > /dev/null || exit 1; \
	done
	@rendered=/tmp/agentarch-observability-rendered.yaml; \
		for f in deploy/observability/dashboards/*.json; do \
			name=agentarch-dashboard-$$(basename "$$f" .json); \
			grep -q "name: $$name$$" "$$rendered" || { echo "dashboard ConfigMap $$name is missing"; exit 1; }; \
			uid=$$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["uid"])' "$$f"); \
			grep -q "$$uid" "$$rendered" || { echo "dashboard $$uid is not rendered"; exit 1; }; \
		done; \
		count=$$(grep -c 'grafana_dashboard: "1"' "$$rendered"); \
		files=$$(ls deploy/observability/dashboards/*.json | wc -l | tr -d ' '); \
		test "$$count" -eq "$$files" || { echo "expected $$files labelled dashboard ConfigMaps, got $$count"; exit 1; }

# Live log pipeline check: writes a fixture key to a pod's stdout and asserts
# Loki stores it redacted and keeps the rest of the line. Needs the release
# installed; it does not touch the control plane.
observability-log-check:
	bash scripts/observability/check-loki-redaction.sh

observability: observability-deps
	bash scripts/observability/bootstrap-grafana-secret.sh $(OBSERVABILITY_NAMESPACE)
	helm upgrade --install $(OBSERVABILITY_RELEASE) deploy/observability \
		-f $(OBSERVABILITY_VALUES) \
		-n $(OBSERVABILITY_NAMESPACE) --create-namespace --timeout 15m

# In-cluster k3s profile: scrape the platform's own control-plane Service and
# read containerd CRI pod logs.
observability-k3s: OBSERVABILITY_VALUES=deploy/observability/values-k3s.yaml
observability-k3s: observability

# Tear the release down and remove what Helm leaves behind: the namespace, its
# Grafana admin Secret, and Prometheus's volume. The CRDs the kube-prometheus-stack
# subchart installed are cluster-scoped, so they stay.
observability-down:
	helm uninstall $(OBSERVABILITY_RELEASE) -n $(OBSERVABILITY_NAMESPACE) --ignore-not-found
	kubectl delete namespace $(OBSERVABILITY_NAMESPACE) --ignore-not-found --wait=true --timeout=180s

# Print, but never run, the commands that remove what the retired Langfuse
# subchart left in the cluster. Helm deletes its own objects on upgrade; the
# subchart's Secrets and PVCs are not managed any more, so they need a one-time
# manual delete. See docs/upgrade.md for what each command destroys.
langfuse-cleanup:
	@echo "# Read-only: this target prints commands, it deletes nothing."
	@echo "# List the objects Helm left behind:"
	@echo "kubectl -n $(FACTORY_NAMESPACE) get secret -o name | grep -i langfuse"
	@echo "kubectl -n $(FACTORY_NAMESPACE) get pvc -o name | grep -i langfuse"
	@echo
	@echo "# Delete the leftover Secrets (old Langfuse credentials and encryption keys):"
	@echo "kubectl -n $(FACTORY_NAMESPACE) delete secret \$$(kubectl -n $(FACTORY_NAMESPACE) get secret -o name | grep -i langfuse | cut -d/ -f2)"
	@echo
	@echo "# Delete the leftover PVCs (all old Langfuse traces and metadata, 5 GiB):"
	@echo "kubectl -n $(FACTORY_NAMESPACE) delete pvc \$$(kubectl -n $(FACTORY_NAMESPACE) get pvc -o name | grep -i langfuse | cut -d/ -f2)"
	@echo
	@echo "# Tempo's own volume (storage-tempo-0) is untouched by the commands above."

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
