#!/usr/bin/env bash
# Cluster-free chart contract matrix.
#
# Runs helm lint/template only (never helm install/upgrade) and checks the
# production external profile, the local development profile, custom
# release/namespace naming, feature overrides, digest pins, NetworkPolicy and
# Ingress contracts, worker/API separation, helm test templates and fail-fast
# validation. PyYAML is already required by scripts/check_egress_policy.py.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

prod="deploy/values-production.example.yaml"
local="deploy/values-local.yaml"

# Expected release pins come from the generated manifest, not literals here.
manifest_get() {
  python3 scripts/release-manifest.py get --path "$1"
}
CHART_VERSION="$(manifest_get chart.version)"
CHART_DIGEST="$(manifest_get chart.digest)"
CONTROL_PLANE_DIGEST="$(manifest_get components.control-plane.digest)"
CONTROL_PLANE_REFERENCE="$(manifest_get components.control-plane.reference)"
FACTORYCTL_VERSION="$(manifest_get components.factoryctl.version)"
FACTORYCTL_DIGEST="$(manifest_get components.factoryctl.digest)"
FACTORYCTL_REFERENCE="$(manifest_get components.factoryctl.reference)"
EGRESS_PROXY_REFERENCE="$(manifest_get components.egress-proxy.reference)"
HARNESS_BASE_DIGEST="$(manifest_get components.harness-base.digest)"
HARNESS_BASE_REFERENCE="$(manifest_get components.harness-base.reference)"
HARNESS_BASE_REPOSITORY="$(manifest_get components.harness-base.repository)"
BUSYBOX_DIGEST="$(manifest_get baseImages.busybox.digest)"
BUSYBOX_REFERENCE="$(manifest_get baseImages.busybox.reference)"
CLOUDFLARED_DIGEST="$(manifest_get baseImages.cloudflared.digest)"
CLOUDFLARED_REFERENCE="$(manifest_get baseImages.cloudflared.reference)"
AGENT_SANDBOX_DIGEST="$(manifest_get baseImages.agent-sandbox.digest)"
POSTGRES_DIGEST="$(manifest_get baseImages.postgres.digest)"
export CHART_VERSION CHART_DIGEST
export CONTROL_PLANE_DIGEST CONTROL_PLANE_REFERENCE
export FACTORYCTL_VERSION FACTORYCTL_DIGEST FACTORYCTL_REFERENCE
export EGRESS_PROXY_REFERENCE
export HARNESS_BASE_DIGEST HARNESS_BASE_REFERENCE HARNESS_BASE_REPOSITORY
export BUSYBOX_DIGEST BUSYBOX_REFERENCE
export CLOUDFLARED_DIGEST CLOUDFLARED_REFERENCE
export AGENT_SANDBOX_DIGEST
export POSTGRES_DIGEST

fail() {
  echo "chart-render-matrix: FAIL: $*" >&2
  exit 1
}

pass() {
  echo "chart-render-matrix: ok: $*"
}

render() {
  local out="$1"
  shift
  helm template "$@" > "$out"
}

expect_fail() {
  local description="$1"
  shift
  if helm template agentarch deploy -n agentarch -f "$prod" "$@" >"$tmp/unexpected.yaml" 2>"$tmp/unexpected.err"; then
    fail "expected render to fail: $description"
  fi
  if [ ! -s "$tmp/unexpected.err" ]; then
    fail "render failed without a diagnostic: $description"
  fi
  pass "fail-fast: $description"
}

expect_fail_local() {
  local description="$1"
  shift
  if helm template agentarch deploy -n control-plane -f "$local" "$@" >"$tmp/unexpected.yaml" 2>"$tmp/unexpected.err"; then
    fail "expected local render to fail: $description"
  fi
  if [ ! -s "$tmp/unexpected.err" ]; then
    fail "local render failed without a diagnostic: $description"
  fi
  pass "fail-fast (local): $description"
}

# ---------------------------------------------------------------------------
# Lint both supported profiles. The bare production defaults deliberately fail
# (there is no usable default Secret or external endpoint), so the profiles are
# the lintable inputs.
# ---------------------------------------------------------------------------
helm lint deploy -f "$prod" >/dev/null
helm lint deploy -f "$local" >/dev/null
pass "helm lint production example and local profile"

# The published chart version/digest and the documented install pins must stay
# in sync with the generated release manifest.
python3 - <<'PY'
import os, pathlib, yaml
chart = yaml.safe_load(pathlib.Path("deploy/Chart.yaml").read_text())
version = os.environ["CHART_VERSION"]
assert chart["version"] == version, f"deploy/Chart.yaml version is {chart['version']!r}, want {version!r}"
digest = os.environ["CHART_DIGEST"]
for path in ("README.md", "deploy/README.md", "deploy/values-production.example.yaml"):
    text = pathlib.Path(path).read_text()
    assert digest in text, f"{path} does not pin the published chart {version} digest {digest}"
PY
pass "chart $CHART_VERSION version and published chart digest pins from release manifest"

if helm template agentarch deploy >"$tmp/default.yaml" 2>"$tmp/default.err"; then
  fail "bare production defaults rendered without required production values"
fi
grep -q "existingSecret is required" "$tmp/default.err" || fail "bare default failure is not the production Secret guard"
pass "bare production defaults fail fast"

# ---------------------------------------------------------------------------
# Production example, rendered with a non-default release and namespace to
# catch stale hardcoded names.
# ---------------------------------------------------------------------------
render "$tmp/prod.yaml" prod deploy -n platform -f "$prod" \
  --set control-plane.replicaCount=2 \
  --set control-plane.worker.enabled=true \
  --set control-plane.worker.replicaCount=2 \
  --set egressProxy.replicas=2

python3 - "$tmp/prod.yaml" <<'PY'
import os, sys, yaml
path = sys.argv[1]
docs = [d for d in yaml.safe_load_all(open(path)) if isinstance(d, dict)]

def named(kind, name):
    matches = [d for d in docs if d.get("kind") == kind and d.get("metadata", {}).get("name") == name]
    assert matches, f"missing {kind}/{name}"
    return matches[0]

def containers(doc):
    spec = doc.get("spec", {})
    if "template" in spec:
        spec = spec["template"].get("spec", {})
    return spec.get("containers", []) + spec.get("initContainers", [])

def env_names(doc):
    result = []
    for c in containers(doc):
        for e in c.get("env", []) or []:
            result.append(e.get("name"))
    return result

# Namespace/release derivation: no resource may land in the old hardcoded
# control-plane/agentarch namespaces for a release named prod in platform.
for d in docs:
    ns = d.get("metadata", {}).get("namespace")
    if ns:
        assert ns in ("platform", "agent-sandbox-system"), f"{d.get('kind')}/{d['metadata'].get('name')} has namespace {ns}"
assert docs
# Production external LiteLLM mode renders no bundled LiteLLM workload,
# migration init containers, migration Job or extra LiteLLM RBAC/ServiceAccount.
assert not any(d.get("kind") == "ServiceAccount" and d.get("metadata", {}).get("name") == "litellm-gateway" for d in docs), "production renders the dev-only LiteLLM gate ServiceAccount"
assert not any(d.get("kind") == "Job" and d.get("metadata", {}).get("name") == "litellm-migrations" for d in docs), "production renders a bundled LiteLLM migrations Job"
assert not any(d.get("kind") in ("Role", "RoleBinding") and "litellm-migration" in d.get("metadata", {}).get("name", "") for d in docs), "production renders dev-only LiteLLM migration RBAC"
production_dump = yaml.safe_dump(docs)
for dev_only in ("wait-for-postgres", "run-migrations"):
    assert dev_only not in production_dump, f"production renders the dev-only LiteLLM init container {dev_only}"
for d in docs:
    if d.get("kind") == "Role":
        for rule in d.get("rules", []) or []:
            assert not ("batch" in (rule.get("apiGroups") or []) and "jobs" in (rule.get("resources") or [])), f"production Role {d['metadata']['name']} grants batch/jobs access"
# Every production workload pod is digest-pinned and carries no chart-version
# label in its pod template (chart bumps must not roll pods).
for d in docs:
    if d.get("kind") in ("Deployment", "StatefulSet", "Job"):
        template = d.get("spec", {}).get("template", {})
        labels = template.get("metadata", {}).get("labels", {}) or {}
        assert "helm.sh/chart" not in labels, f"{d['kind']}/{d['metadata']['name']} pod template has helm.sh/chart"
        if d.get("kind") == "Job" and d.get("metadata", {}).get("name", "").endswith("-factory-sync"):
            continue
        for c in template.get("spec", {}).get("containers", []) + template.get("spec", {}).get("initContainers", []) or []:
            assert "@sha256:" in c["image"], f"{d['kind']}/{d['metadata']['name']}/{c['name']} image is not digest-pinned: {c['image']}"
for d in docs:
    kind = d.get("kind")
    name = d.get("metadata", {}).get("name", "")
    if kind in ("Deployment", "Service", "ConfigMap", "ServiceAccount", "PodDisruptionBudget", "Ingress", "Role", "RoleBinding"):
        if kind == "ServiceAccount" and name == "agent-sandbox-controller":
            continue
        if kind in ("Deployment", "Service", "PodDisruptionBudget") and name == "agent-sandbox-controller":
            continue
        assert name.startswith("prod-"), f"{kind} name {name} does not derive from release prod"

# Storage class: ConfigMap env contract.
cm = named("ConfigMap", "prod-control-plane")
data = cm.get("data", {})
expected_env = {
    "AGENTARCH_ENV": "production",
    "AUTH_MODE": "oidc",
    "OIDC_ISSUER": "https://idp.example.com/realms/acme",
    "OIDC_AUDIENCE": "agentarch",
    "LITELLM_URL": "https://litellm.example.com",
    "GATEWAY_URL": "https://gateway.example.com/v1",
    "RUN_GATEWAY_URL": "https://gateway.example.com/v1",
    "LESSON_MODEL": "deepseek-flash",
    "OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com:4318",
    "AGENT_OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com:4318",
    "EGRESS_PROXY_URL": "http://prod-egress-proxy.platform.svc:8080",
    "TEMPORAL_HOSTPORT": "temporal.example.com:7233",
    "TEMPORAL_NAMESPACE": "agentarch",
    "TEMPORAL_TASK_QUEUE": "agentarch-runs",
    "TEMPORAL_TLS": "true",
    "TEMPORAL_TLS_SERVER_NAME": "temporal.example.com",
    "TEMPORAL_TLS_CA_FILE": "/etc/agentarch/temporal/ca.crt",
    "SANDBOX_NAMESPACE": "platform",
    "SANDBOX_TEMPLATE": "agent-run",
    "FACTORY_SOURCE_DIR": "",
    "GIT_REPOSITORIES": "platform=acme/platform",
    "GITHUB_BOARD_LOGINS": "",
    "ALLOWED_IMAGE_REGISTRIES": "ghcr.io",
    "RUNTIME_HARNESS_BASE": "",
    "RUNTIME_BUILDER_ENABLED": "false",
    "RUNTIME_BUILD_PROVIDER": "none",
    "RUNTIME_BUILD_PLATFORM_REPOSITORY": "agentarchdev/agentarch",
    "RUNTIME_BUILD_WORKFLOW_REF": "main",
    "RUNTIME_BUILD_WORKFLOW_FILE": "runtime-build.yml",
    "RUNTIME_IMAGE_REGISTRY": "ghcr.io",
    "RUNTIME_BUILD_REGISTRY": "ghcr.io",
    "RUNTIME_IMAGE_PREFIX": "agentarchdev/agentarch/runtimes",
    "RUNTIME_BUILD_IMAGE_PREFIX": "agentarchdev/agentarch/runtimes",
    "RUNTIME_BUILD_CONFIG_REPOSITORY": "agentarchdev/agentarch-config",
    "RUNTIME_BUILD_CONFIG_REPOSITORIES": "",
    "RUNTIME_BUILD_CONCURRENCY": "1",
    "RUNTIME_BUILD_TIMEOUT": "45m",
    "RUNTIME_BUILD_POLL_INTERVAL": "10s",
    "RUNTIME_BUILD_ALLOWED_PRINCIPALS": "",
    "RUNTIME_BUILD_APP_SECRET": "agentarch-builder",
}
for key, value in expected_env.items():
    assert data.get(key) == value, f"ConfigMap {key}={data.get(key)!r}, want {value!r}"
assert data.get("EGRESS_NO_PROXY"), "EGRESS_NO_PROXY is empty"
assert ".svc" in data["EGRESS_NO_PROXY"]
assert ("local" + "-dev") not in yaml.safe_dump(docs), "production render contains a dev credential marker"
assert "CONTROL_PLANE_DEV_AUTH_TOKEN" not in " ".join(env_names(named("Deployment", "prod-control-plane"))), "production API renders dev auth token"
assert "AGENTARCH_CLAIMS_PRIVATE_KEY" not in env_names(named("Deployment", "prod-control-plane")), "production renders inline claims key"

api = named("Deployment", "prod-control-plane")
worker = named("Deployment", "prod-control-plane-worker")
sync = named("Deployment", "prod-control-plane-factory-sync")
assert api["spec"]["replicas"] == 2
assert worker["spec"]["replicas"] == 2
# Factory sync is a dedicated single-writer Deployment with Recreate strategy.
assert sync["spec"]["replicas"] == 1, "factory-sync must be a single-replica writer"
assert sync["spec"].get("strategy", {}).get("type") == "Recreate", "factory-sync must use Recreate to avoid overlapping writers"
for d in (api, worker):
    pod = d["spec"]["template"]["spec"]
    assert pod["containers"][0]["image"] == os.environ["CONTROL_PLANE_REFERENCE"], (
        f"{d['metadata']['name']} is not pinned to the published control-plane reference "
        f"{os.environ['CONTROL_PLANE_REFERENCE']}: {pod['containers'][0]['image']}"
    )
    assert "helm.sh/chart" not in d["spec"]["template"]["metadata"].get("labels", {}), "chart label in pod template"
    env = {e["name"]: e for e in pod["containers"][0]["env"]}
    assert env["DATABASE_URL"]["valueFrom"]["secretKeyRef"]["key"] == "databaseUrl"
    assert env["LITELLM_MASTER_KEY"]["valueFrom"]["secretKeyRef"]["key"] == "litellmMasterKey"
    assert env["TEMPORAL_API_KEY"]["valueFrom"]["secretKeyRef"]["key"] == "temporalApiKey"
    assert env["AGENTARCH_CLAIMS_PRIVATE_KEY_FILE"]["value"] == "/etc/agentarch/claims/claims-private-key.pem"
    assert "FACTORY_SOURCE_DIR" not in env, f"{d['metadata']['name']} API/worker must not start the factory watcher"
    mounts = {m["name"]: m["mountPath"] for m in pod["containers"][0]["volumeMounts"]}
    assert mounts["claims-private-key"] == "/etc/agentarch/claims"
    assert mounts["temporal-tls"] == "/etc/agentarch/temporal"
    assert "factory" not in mounts, f"{d['metadata']['name']} API/worker must not mount the factory source"
    assert not any(c["name"] == "factory-git-sync" for c in pod["containers"]), f"{d['metadata']['name']} must not run a git-sync sidecar"
    assert not any(v["name"] in ("factory", "factory-git-secret") for v in pod.get("volumes", [])), f"{d['metadata']['name']} must not mount factory credentials/source"
    probes = pod["containers"][0]
    assert probes["readinessProbe"]["httpGet"]["path"] == "/readyz"
    assert probes["livenessProbe"]["httpGet"]["path"] == "/healthz"
assert {e["name"]: e.get("value") for e in api["spec"]["template"]["spec"]["containers"][0]["env"]}["WORKFLOW_WORKER"] == "false"
assert {e["name"]: e.get("value") for e in worker["spec"]["template"]["spec"]["containers"][0]["env"]}["WORKFLOW_WORKER"] == "true"
sync_pod = sync["spec"]["template"]["spec"]
assert sync_pod["securityContext"].get("fsGroup") == 65532, (
    "factory-sync pods need fsGroup 65532 so the 0440 credential Secret files "
    "are readable by the UID 65532 git-sync container"
)
assert sync_pod["securityContext"].get("runAsUser") == 65532
assert sync_pod["securityContext"].get("runAsGroup") == 65532
assert "initContainers" not in sync_pod, "HTTPS git-sync should not need the SSH passwd init container"
sync_container = sync_pod["containers"][0]
sync_env = {e["name"]: e for e in sync_container["env"]}
assert sync_env["FACTORY_SOURCE_DIR"]["value"] == "/factory/source"
assert sync_env["WORKFLOW_WORKER"]["value"] == "false"
assert sync_container["securityContext"]["readOnlyRootFilesystem"] is True
sync_mounts = {m["name"]: m for m in sync_container["volumeMounts"]}
assert sync_mounts["factory"]["mountPath"] == "/factory", (
    "factory-sync reader must mount the factory volume at /factory so the "
    "synced /factory/source link is visible"
)
assert sync_mounts["factory"].get("readOnly") is True, "factory-sync reader mount must stay read-only"
sync_sidecar = [c for c in sync_pod["containers"] if c["name"] == "factory-git-sync"]
assert len(sync_sidecar) == 1 and "@sha256:" in sync_sidecar[0]["image"], "factory-sync Deployment lacks the git-sync sidecar"
sidecar = sync_sidecar[0]
sidecar_mounts = {m["name"]: m for m in sidecar["volumeMounts"]}
assert sidecar_mounts["factory"]["mountPath"] == "/factory"
assert not sidecar_mounts["factory"].get("readOnly", False), "git-sync must write into the factory volume"
assert sidecar_mounts["git-sync-tmp"]["mountPath"] == "/tmp", "git-sync needs a writable /tmp under readOnlyRootFilesystem"
assert not sidecar_mounts["git-sync-tmp"].get("readOnly", False)
assert sidecar["securityContext"]["readOnlyRootFilesystem"] is True, "git-sync root filesystem must stay read-only"
sidecar_args = sidecar["args"]
assert "--root=/factory" in sidecar_args, sidecar_args
assert "--link=source" in sidecar_args, sidecar_args
assert not any(a.startswith("--dest") for a in sidecar_args), "git-sync v4 uses --link, not deprecated --dest"
linked_name = next(a.split("=", 1)[1] for a in sidecar_args if a.startswith("--link="))
assert sync_env["FACTORY_SOURCE_DIR"]["value"] == sync_mounts["factory"]["mountPath"].rstrip("/") + "/" + linked_name
sync_volumes = {v["name"]: v for v in sync_pod.get("volumes", [])}
assert sync_volumes.get("factory", {}).get("emptyDir") == {}, "factory-sync Deployment lacks the shared factory emptyDir"
assert sync_volumes.get("git-sync-tmp", {}).get("emptyDir") == {}, "factory-sync Deployment lacks the git-sync tmp emptyDir"
assert "factory-git-secret" in sync_volumes, "factory-sync Deployment lacks git credentials"
secret_items = sync_volumes["factory-git-secret"]["secret"]["items"]
assert secret_items and all(i["mode"] == 0o440 for i in secret_items), (
    f"factory-sync credential items must be group-readable 0440 for fsGroup 65532: {secret_items}"
)
# Across the whole render only the single sync pod carries the git-sync sidecar.
sync_writers = []
for d in docs:
    if d.get("kind") in ("Deployment", "StatefulSet", "Job"):
        pod_spec = d.get("spec", {}).get("template", {}).get("spec", {})
        if any(c.get("name") == "factory-git-sync" for c in pod_spec.get("containers", []) + pod_spec.get("initContainers", []) or []):
            sync_writers.append(d["metadata"]["name"])
assert sync_writers == ["prod-control-plane-factory-sync"], f"expected one factory sync writer, got {sync_writers}"
# Worker pods are not selected by the API Service.
svc = named("Service", "prod-control-plane")
assert svc["spec"]["selector"].get("app.kubernetes.io/component") == "api"
assert svc["spec"]["selector"].get("app.kubernetes.io/name") == "control-plane"

for pdb_name in ("prod-control-plane", "prod-control-plane-worker", "prod-egress-proxy"):
    named("PodDisruptionBudget", pdb_name)
for d in (api, worker):
    assert d["spec"]["template"]["spec"].get("topologySpreadConstraints"), f"{d['metadata']['name']} has no topology spread"
assert api["spec"]["template"]["spec"]["topologySpreadConstraints"]

proxy = named("Deployment", "prod-egress-proxy")
proxy_container = proxy["spec"]["template"]["spec"]["containers"][0]
assert proxy_container["image"] == os.environ["EGRESS_PROXY_REFERENCE"], proxy_container["image"]
assert {e["name"]: e["value"] for e in proxy_container["env"]}["EGRESS_PROXY_HOSTS_FILE"] == "/etc/egress-proxy/hosts.txt"
named("ConfigMap", "prod-egress-proxy")
named("Service", "prod-egress-proxy")
hosts = named("ConfigMap", "prod-egress-proxy")["data"]["hosts.txt"].split()
for required in ("github.com", "api.github.com", "codeload.github.com", "objects.githubusercontent.com"):
    assert required in hosts, f"proxy allow-list lacks {required}"

# NetworkPolicy: run pods reach DNS, external gateway/collector and proxy only.
run_np = named("NetworkPolicy", "prod-agent-run")
assert run_np["spec"]["ingress"] == []
egress = run_np["spec"]["egress"]
assert egress[0]["to"][0]["namespaceSelector"]["matchLabels"]["kubernetes.io/metadata.name"] == "kube-system"
assert {("UDP", 53), ("TCP", 53)} == {(p["protocol"], p["port"]) for p in egress[0]["ports"]}
assert any(peer.get("ipBlock", {}).get("cidr") == "203.0.113.10/32" for rule in egress for peer in rule.get("to", [])), "no external gateway rule"
assert any(peer.get("ipBlock", {}).get("cidr") == "203.0.113.20/32" for rule in egress for peer in rule.get("to", [])), "no external collector rule"
assert any(peer.get("podSelector", {}).get("matchLabels") == {"app.kubernetes.io/name": "agentarch-egress-proxy"} for rule in egress for peer in rule.get("to", [])), "no bundled proxy rule"
proxy_np = named("NetworkPolicy", "prod-egress-proxy")
assert proxy_np["spec"]["ingress"][0]["from"][0]["podSelector"]["matchLabels"] == {"app.kubernetes.io/name": "agentarch-run"}
assert proxy_np["spec"]["ingress"][0]["ports"] == [{"protocol": "TCP", "port": 8080}]
internet = [r for r in proxy_np["spec"]["egress"] if any("ipBlock" in peer for peer in r.get("to", []))]
assert len(internet) == 1
block = internet[0]["to"][0]["ipBlock"]
assert block["cidr"] == "0.0.0.0/0"
assert {"10.0.0.0/8", "169.254.0.0/16", "127.0.0.0/8"} <= set(block["except"])
assert {("TCP", 80), ("TCP", 443)} == {(p["protocol"], p["port"]) for p in internet[0]["ports"]}

# SandboxTemplate and RBAC.
sandbox = named("SandboxTemplate", "agent-run")
assert sandbox["metadata"]["namespace"] == "platform"
assert sandbox["spec"]["networkPolicyManagement"] == "Unmanaged"
assert "helm.sh/chart" not in sandbox["spec"]["podTemplate"].get("metadata", {}).get("labels", {})
image = sandbox["spec"]["podTemplate"]["spec"]["containers"][0]["image"]
assert "@sha256:" in image
assert "busybox" in image
as_controller = named("Deployment", "agent-sandbox-controller")
assert as_controller["spec"]["template"]["spec"]["containers"][0]["image"].endswith(
    "@" + os.environ["AGENT_SANDBOX_DIGEST"]
)
rolebinding = named("RoleBinding", "prod-run-runtime")
assert rolebinding["subjects"][0]["name"] == "prod-control-plane"
assert rolebinding["subjects"][0]["namespace"] == "platform"
named("Role", "prod-run-runtime")

# Migration Job and private factory git sync.
migrate = named("Job", "prod-control-plane-migrate")
assert migrate["metadata"]["annotations"]["helm.sh/hook"] == "pre-install,pre-upgrade"
migrate_pod = migrate["spec"]["template"]["spec"]
assert migrate_pod.get("serviceAccountName") == "default", migrate_pod.get("serviceAccountName")
assert migrate_pod.get("automountServiceAccountToken") is False, migrate_pod.get("automountServiceAccountToken")
migrate_container = migrate["spec"]["template"]["spec"]["containers"][0]
assert migrate_container["image"].endswith("@" + os.environ["FACTORYCTL_DIGEST"]), f"migrate image is not the manifest factoryctl digest: {migrate_container['image']}"
assert migrate_container["env"][0]["name"] == "MIGRATION_DATABASE_URL"
assert migrate_container["env"][0]["valueFrom"]["secretKeyRef"]["key"] == "migrationDatabaseUrl"

# Pre-install hooks run before regular chart resources. Any ServiceAccount,
# Secret or ConfigMap they reference must be pre-created or a namespace
# default, never an object the same release creates as a normal resource.
def has_helm_hook(doc):
    annotations = doc.get("metadata", {}).get("annotations") or {}
    return "helm.sh/hook" in annotations

def is_pre_install(doc):
    annotations = doc.get("metadata", {}).get("annotations") or {}
    hooks = [h.strip() for h in str(annotations.get("helm.sh/hook", "")).split(",") if h.strip()]
    return "pre-install" in hooks

normal = [d for d in docs if not has_helm_hook(d)]
normal_sas = {d["metadata"]["name"] for d in normal if d.get("kind") == "ServiceAccount"}
normal_secrets = {d["metadata"]["name"] for d in normal if d.get("kind") == "Secret"}
normal_configmaps = {d["metadata"]["name"] for d in normal if d.get("kind") == "ConfigMap"}
pre_install_hooks = [d for d in docs if is_pre_install(d)]
assert any(d.get("kind") == "Job" and d["metadata"]["name"] == "prod-control-plane-migrate" for d in pre_install_hooks), "migrate Job is not a pre-install hook"
for hook in pre_install_hooks:
    spec = hook.get("spec", {})
    pod = spec.get("template", {}).get("spec", spec)
    sa_name = pod.get("serviceAccountName") or "default"
    assert sa_name not in normal_sas, f"{hook['metadata']['name']} references chart-created ServiceAccount {sa_name}"
    secret_refs, configmap_refs = set(), set()
    for container in (pod.get("containers") or []) + (pod.get("initContainers") or []):
        for env in container.get("env") or []:
            value_from = env.get("valueFrom") or {}
            if value_from.get("secretKeyRef"):
                secret_refs.add(value_from["secretKeyRef"].get("name"))
            if value_from.get("configMapKeyRef"):
                configmap_refs.add(value_from["configMapKeyRef"].get("name"))
        for env_from in container.get("envFrom") or []:
            if env_from.get("secretRef"):
                secret_refs.add(env_from["secretRef"].get("name"))
            if env_from.get("configMapRef"):
                configmap_refs.add(env_from["configMapRef"].get("name"))
    for volume in pod.get("volumes") or []:
        if volume.get("secret"):
            secret_refs.add(volume["secret"].get("secretName"))
        if volume.get("configMap"):
            configmap_refs.add(volume["configMap"].get("name"))
        for source in (volume.get("projected") or {}).get("sources") or []:
            if source.get("secret"):
                secret_refs.add(source["secret"].get("name"))
            if source.get("configMap"):
                configmap_refs.add(source["configMap"].get("name"))
    for pull_secret in pod.get("imagePullSecrets") or []:
        secret_refs.add(pull_secret.get("name") if isinstance(pull_secret, dict) else pull_secret)
    secret_refs.discard(None)
    configmap_refs.discard(None)
    assert not (secret_refs & normal_secrets), f"{hook['metadata']['name']} references chart-created Secret(s) {sorted(secret_refs & normal_secrets)}"
    assert not (configmap_refs & normal_configmaps), f"{hook['metadata']['name']} references chart-created ConfigMap(s) {sorted(configmap_refs & normal_configmaps)}"

# Ingress/TLS: webhook paths and API on the http port only; metrics not routed.
ingress = [d for d in docs if d.get("kind") == "Ingress"][0]
assert ingress["spec"]["tls"][0]["secretName"] == "agentarch-tls"
paths = [p["path"] for p in ingress["spec"]["rules"][0]["http"]["paths"]]
assert "/v1/hooks/github" in paths and "/v1/hooks/github/pull" in paths and "/v1" in paths
for path in ingress["spec"]["rules"][0]["http"]["paths"]:
    assert path["backend"]["service"]["port"].get("name") == "http"
    assert "metrics" not in path["backend"]["service"]["port"].values()

# helm test hooks exist and are secret-free.
tests = [d for d in docs if d.get("kind") == "Pod" and d.get("metadata", {}).get("annotations", {}).get("helm.sh/hook") == "test"]
assert len(tests) == 2, f"expected 2 helm test pods, got {len(tests)}"
for test in tests:
    serialized = yaml.safe_dump(test)
    assert "secretKeyRef" not in serialized and "secret:" not in serialized, "helm test reads a Secret"
PY
pass "production external profile (custom release/namespace, secrets, probes, PDB, worker split, NetworkPolicy, Ingress, tests)"

# ConfigMap checksum rollout: API, worker and factory-sync pod templates carry
# the same checksum of the rendered control-plane ConfigMap. Changing a
# ConfigMap-affecting value changes it for all consumers; changing an
# unrelated value leaves it stable; user podAnnotations coexist.
render "$tmp/checksum-changed.yaml" prod deploy -n platform -f "$prod" \
  --set control-plane.replicaCount=2 \
  --set control-plane.worker.enabled=true \
  --set control-plane.worker.replicaCount=2 \
  --set gateway.lessonModel=deepseek-chat
render "$tmp/checksum-unrelated.yaml" prod deploy -n platform -f "$prod" \
  --set control-plane.replicaCount=2 \
  --set control-plane.worker.enabled=true \
  --set control-plane.worker.replicaCount=2 \
  --set control-plane.replicaCount=3
render "$tmp/checksum-annotations.yaml" prod deploy -n platform -f "$prod" \
  --set control-plane.replicaCount=2 \
  --set control-plane.worker.enabled=true \
  --set control-plane.worker.replicaCount=2 \
  --set control-plane.podAnnotations.example\\.com/owner=team
cp -R deploy "$tmp/chart-bump"
python3 - "$tmp/chart-bump/Chart.yaml" <<'PY'
import pathlib, sys, yaml
path = pathlib.Path(sys.argv[1])
chart = yaml.safe_load(path.read_text())
chart["version"] = "99.99.99"
path.write_text(yaml.safe_dump(chart, sort_keys=False))
PY
helm template prod "$tmp/chart-bump" -n platform -f "$prod" \
  --set control-plane.replicaCount=2 \
  --set control-plane.worker.enabled=true \
  --set control-plane.worker.replicaCount=2 \
  --set egressProxy.replicas=2 > "$tmp/checksum-chart-bumped.yaml"
python3 - "$tmp/prod.yaml" "$tmp/checksum-changed.yaml" "$tmp/checksum-unrelated.yaml" "$tmp/checksum-annotations.yaml" "$tmp/checksum-chart-bumped.yaml" <<'PY'
import re, sys, yaml
consumers = ("prod-control-plane", "prod-control-plane-worker", "prod-control-plane-factory-sync")

def checksums(path):
    docs = [d for d in yaml.safe_load_all(open(path)) if isinstance(d, dict)]
    result = {}
    for name in consumers:
        dep = next(d for d in docs if d.get("kind") == "Deployment" and d.get("metadata", {}).get("name") == name)
        annotations = dep["spec"]["template"]["metadata"].get("annotations") or {}
        result[name] = annotations.get("checksum/config")
    return result

base = checksums(sys.argv[1])
changed = checksums(sys.argv[2])
unrelated = checksums(sys.argv[3])
bumped = checksums(sys.argv[5])
for name, checksum in base.items():
    assert isinstance(checksum, str) and re.fullmatch(r"[0-9a-f]{64}", checksum), f"{name} lacks checksum/config: {checksum!r}"
    assert len(set(base.values())) == 1, f"consumers disagree on checksum/config: {base}"
    assert changed[name] != checksum, f"{name} checksum did not change with a ConfigMap value"
    assert unrelated[name] == checksum, f"{name} checksum changed for an unrelated value"
    assert bumped[name] == checksum, f"{name} checksum changed from a chart version bump alone"

docs = [d for d in yaml.safe_load_all(open(sys.argv[4])) if isinstance(d, dict)]
for name in consumers:
    dep = next(d for d in docs if d.get("kind") == "Deployment" and d.get("metadata", {}).get("name") == name)
    annotations = dep["spec"]["template"]["metadata"].get("annotations") or {}
    assert annotations.get("example.com/owner") == "team", f"{name} lost custom podAnnotations: {annotations}"
    assert annotations.get("checksum/config") == base[name], f"{name} checksum changed with custom annotations"
PY
pass "ConfigMap checksum rolls API/worker/factory-sync, ignores chart version and merges podAnnotations"

# ---------------------------------------------------------------------------
# Optional Cloudflare tunnel: off by default, digest-pinned non-root
# Deployment reading an existing Secret key when enabled, no chart-created
# Secret in production, no secret values in NOTES, and strict fail-fast.
# ---------------------------------------------------------------------------
python3 - "$tmp/prod.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
assert not any(d.get("kind") == "Deployment" and d.get("metadata", {}).get("name") == "prod-tunnel" for d in docs), "tunnel Deployment rendered while disabled by default"
assert not any(c.get("name") == "cloudflared" for d in docs if d.get("kind") in ("Deployment", "StatefulSet", "Job") for c in d.get("spec", {}).get("template", {}).get("spec", {}).get("containers", []) or []), "cloudflared container rendered while tunnel disabled"
assert not any(d.get("kind") == "Secret" for d in docs), "production render chart-creates a Secret"
PY
pass "tunnel disabled by default renders no tunnel Deployment or Secret"

render "$tmp/tunnel.yaml" prod deploy -n platform -f "$prod" \
  --set tunnel.enabled=true \
  --set tunnel.existingSecret=tunnel-secret \
  --set tunnel.tokenKey=cfTunnelToken \
  --set tunnel.replicas=3 \
  --set tunnel.metricsPort=2100 \
  --set tunnel.topologySpread.enabled=true \
  --set-json 'tunnel.nodeSelector={"kubernetes.io/os":"linux"}' \
  --set-json 'tunnel.tolerations=[{"key":"dedicated","operator":"Exists","effect":"NoSchedule"}]' \
  --set-json 'tunnel.affinity={"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"kubernetes.io/arch","operator":"In","values":["amd64"]}]}]}}}'
python3 - "$tmp/tunnel.yaml" <<'PY'
import os, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
assert not any(d.get("kind") == "Secret" for d in docs), "chart must never create the tunnel Secret in production"
tunnel = next(d for d in docs if d.get("kind") == "Deployment" and d.get("metadata", {}).get("name") == "prod-tunnel")
assert tunnel["metadata"]["namespace"] == "platform"
assert tunnel["spec"]["replicas"] == 3
pod = tunnel["spec"]["template"]["spec"]
assert "helm.sh/chart" not in tunnel["spec"]["template"]["metadata"].get("labels", {})
assert pod.get("automountServiceAccountToken") is False
pod_sc = pod["securityContext"]
assert pod_sc.get("runAsNonRoot") is True and pod_sc.get("runAsUser") == 65532 and pod_sc.get("runAsGroup") == 65532
assert pod_sc.get("seccompProfile", {}).get("type") == "RuntimeDefault"
container = pod["containers"][0]
assert container["name"] == "cloudflared"
assert container["image"] == os.environ["CLOUDFLARED_REFERENCE"], container["image"]
args = container["args"]
assert args[0] == "tunnel" and "--no-autoupdate" in args and "run" in args, args
assert args[args.index("--metrics") + 1] == "0.0.0.0:2100", args
assert not any("tunnel-secret" in a or "cfTunnelToken" in a for a in args), "tunnel Secret name/key must not be in argv"
env = {e["name"]: e for e in container["env"]}
token = env["TUNNEL_TOKEN"]
assert "value" not in token, "tunnel token must never be an inline env value"
assert token["valueFrom"]["secretKeyRef"] == {"name": "tunnel-secret", "key": "cfTunnelToken"}, token
ports = {p["name"]: p["containerPort"] for p in container["ports"]}
assert ports["metrics"] == 2100
assert container["readinessProbe"]["httpGet"]["path"] == "/ready"
assert container["readinessProbe"]["httpGet"]["port"] == "metrics"
assert container["livenessProbe"]["tcpSocket"]["port"] == "metrics", "liveness must not restart-loop on a tunnel connection outage"
csc = container["securityContext"]
assert csc.get("readOnlyRootFilesystem") is True and csc.get("allowPrivilegeEscalation") is False
assert csc.get("runAsNonRoot") is True and csc.get("runAsUser") == 65532 and csc.get("runAsGroup") == 65532
assert "ALL" in csc.get("capabilities", {}).get("drop", [])
volumes = {v["name"]: v for v in pod.get("volumes", [])}
assert volumes.get("tmp", {}).get("emptyDir") == {}, "cloudflared needs a writable /tmp emptyDir with a read-only root filesystem"
assert {m["name"]: m["mountPath"] for m in container["volumeMounts"]}["tmp"] == "/tmp"
assert pod.get("nodeSelector") == {"kubernetes.io/os": "linux"}
assert pod.get("tolerations") == [{"key": "dedicated", "operator": "Exists", "effect": "NoSchedule"}]
assert pod.get("affinity", {}).get("nodeAffinity", {}).get("requiredDuringSchedulingIgnoredDuringExecution")
assert pod.get("topologySpreadConstraints"), "tunnel topology spread not rendered"
assert pod["topologySpreadConstraints"][0]["topologyKey"] == "kubernetes.io/hostname"
PY
pass "tunnel enabled renders digest-pinned non-root Deployment with secretRef, probes, read-only root and scheduling"

# Render NOTES.md through a temporary chart copy so no cluster is required and
# assert the secret name/key names are shown without any secret values.
notes_chart="$tmp/notes-chart"
cp -R deploy "$notes_chart"
cat > "$notes_chart/templates/zz-notes.yaml" <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: notes-render
data:
  notes: |
{{ include "agentarch.notes" . | indent 4 }}
EOF
helm template prod "$notes_chart" -n platform -f "$prod" \
  --set tunnel.enabled=true \
  --set tunnel.existingSecret=tunnel-secret \
  --set tunnel.tokenKey=cfTunnelToken \
  --show-only templates/zz-notes.yaml >"$tmp/tunnel-notes.yaml"
python3 - "$tmp/tunnel-notes.yaml" <<'PY'
import sys, yaml
doc = yaml.safe_load(open(sys.argv[1]))
notes = doc["data"]["notes"]
assert "Cloudflare tunnel:" in notes and "Enabled: Deployment prod-tunnel" in notes, notes
assert 'Secret "tunnel-secret" key "cfTunnelToken"' in notes, notes
assert notes.count("cfTunnelToken") == 1, "dedicated tunnel Secret key must not also be listed under the main Secret heading"
assert "value never printed" in notes
assert "local" + "-dev" not in notes, "production NOTES contain a dev credential marker"
for forbidden in ("TUNNEL_TOKEN=", "secretKeyRef", "valueFrom"):
    assert forbidden not in notes, f"NOTES contain secret material marker {forbidden}"
PY
pass "tunnel NOTES name the existing Secret and key without secret values"

# Disabling the optional agent-sandbox controller disables its CRDs too, for a
# cluster that already provides the controller and CRDs.
render "$tmp/no-sandbox.yaml" prod deploy -n platform -f "$prod" --include-crds --set agent-sandbox.enabled=false
python3 - "$tmp/no-sandbox.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
assert not any(d.get("kind") == "CustomResourceDefinition" for d in docs), "disabled agent-sandbox still renders CRDs"
assert not any("agent-sandbox" in str(d.get("metadata", {}).get("name", "")) for d in docs), "disabled agent-sandbox still renders controller resources"
assert any(d.get("kind") == "SandboxTemplate" for d in docs), "SandboxTemplate should remain independent of the controller toggle"
PY
pass "agent-sandbox controller and CRDs can be disabled"

# The one-shot syncJob is the mutually exclusive alternative to gitSync and
# also runs outside the API/worker pods with no watcher env on them.
render "$tmp/syncjob.yaml" prod deploy -n platform -f "$prod" \
  --set control-plane.factory.gitSync.enabled=false \
  --set control-plane.factory.syncJob.enabled=true
python3 - "$tmp/syncjob.yaml" <<'PY'
import os, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
assert not any(d.get("kind") == "Deployment" and d["metadata"]["name"] == "prod-control-plane-factory-sync" for d in docs), "gitSync sync Deployment rendered while disabled"
job = next(d for d in docs if d.get("kind") == "Job" and d["metadata"]["name"] == "prod-control-plane-factory-sync")
pod = job["spec"]["template"]["spec"]
assert pod["securityContext"].get("fsGroup") == 65532, "syncJob needs fsGroup 65532 for readable credential Secrets"
assert pod["securityContext"].get("runAsUser") == 65532
assert pod["securityContext"].get("runAsGroup") == 65532
assert [c.get("name") for c in pod.get("initContainers", [])] == ["factory-git-sync"], (
    "HTTPS syncJob should not need the SSH passwd init container"
)
factoryctl = [c for c in pod.get("containers", []) if c.get("name") == "factory-sync"]
assert len(factoryctl) == 1
assert factoryctl[0]["image"].endswith("@" + os.environ["FACTORYCTL_DIGEST"]), f"syncJob factoryctl image is stale: {factoryctl[0]['image']}"
assert factoryctl[0]["securityContext"]["readOnlyRootFilesystem"] is True
factoryctl_mounts = {m["name"]: m for m in factoryctl[0]["volumeMounts"]}
assert factoryctl_mounts["factory"]["mountPath"] == "/factory", (
    "syncJob reader must mount the factory volume at /factory so the "
    "synced /factory/source link is visible"
)
assert factoryctl_mounts["factory"].get("readOnly") is True, "syncJob reader mount must stay read-only"
factoryctl_args = factoryctl[0]["args"]
assert factoryctl_args[factoryctl_args.index("--source") + 1] == "/factory/source"
git_sync_init = [c for c in pod.get("initContainers", []) if c.get("name") == "factory-git-sync"]
assert len(git_sync_init) == 1, "syncJob lacks git-sync init container"
git_sync = git_sync_init[0]
assert git_sync["securityContext"]["readOnlyRootFilesystem"] is True, "git-sync root filesystem must stay read-only"
git_sync_mounts = {m["name"]: m for m in git_sync["volumeMounts"]}
assert git_sync_mounts["factory"]["mountPath"] == "/factory"
assert not git_sync_mounts["factory"].get("readOnly", False), "git-sync must write into the factory volume"
assert git_sync_mounts["git-sync-tmp"]["mountPath"] == "/tmp", "git-sync needs a writable /tmp under readOnlyRootFilesystem"
assert not git_sync_mounts["git-sync-tmp"].get("readOnly", False)
git_sync_args = git_sync["args"]
assert "--one-time" in git_sync_args, git_sync_args
assert "--root=/factory" in git_sync_args, git_sync_args
assert "--link=source" in git_sync_args, git_sync_args
assert not any(a.startswith("--dest") for a in git_sync_args), "git-sync v4 uses --link, not deprecated --dest"
linked_name = next(a.split("=", 1)[1] for a in git_sync_args if a.startswith("--link="))
assert factoryctl_args[factoryctl_args.index("--source") + 1] == factoryctl_mounts["factory"]["mountPath"].rstrip("/") + "/" + linked_name
job_volumes = {v["name"]: v for v in pod.get("volumes", [])}
assert job_volumes.get("factory", {}).get("emptyDir") == {}, "syncJob lacks the shared factory emptyDir"
assert job_volumes.get("git-sync-tmp", {}).get("emptyDir") == {}, "syncJob lacks the git-sync tmp emptyDir"
assert "factory-git-secret" in job_volumes, "syncJob lacks git credentials"
job_secret_items = job_volumes["factory-git-secret"]["secret"]["items"]
assert job_secret_items and all(i["mode"] == 0o440 for i in job_secret_items), (
    f"syncJob credential items must be group-readable 0440 for fsGroup 65532: {job_secret_items}"
)
cm = next(d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "prod-control-plane")
assert cm["data"]["FACTORY_SOURCE_DIR"] == "", "syncJob must not set FACTORY_SOURCE_DIR on API/worker pods"
for name in ("prod-control-plane", "prod-control-plane-worker"):
    dep = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == name)
    dep_pod = dep["spec"]["template"]["spec"]
    env_names = {e["name"] for e in dep_pod["containers"][0].get("env", [])}
    assert "FACTORY_SOURCE_DIR" not in env_names
    assert not any(c.get("name") == "factory-git-sync" for c in dep_pod.get("containers", []))
    assert not any(v["name"] in ("factory", "factory-git-secret") for v in dep_pod.get("volumes", []))
writers = []
for d in docs:
    if d.get("kind") in ("Deployment", "StatefulSet", "Job"):
        ps = d.get("spec", {}).get("template", {}).get("spec", {})
        if any(c.get("name") == "factory-git-sync" for c in ps.get("containers", []) + ps.get("initContainers", []) or []):
            writers.append(d["metadata"]["name"])
assert writers == ["prod-control-plane-factory-sync"], f"syncJob should be the only sync writer, got {writers}"
PY
pass "factory syncJob is the single one-shot writer"

# SSH git-sync credentials: Mutable passwd copy for UID 65532, --add-user,
# readable 0440 Secret items, and fsGroup 65532 for both Deployment and Job.
render "$tmp/gitssh-deploy.yaml" prod deploy -n platform -f "$prod" \
  --set control-plane.factory.gitSync.repository=git@github.com:acme/agentarch-config.git \
  --set control-plane.factory.gitSync.sshKey=ssh \
  --set control-plane.factory.gitSync.knownHostsKey=known_hosts
python3 - "$tmp/gitssh-deploy.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
sync = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "prod-control-plane-factory-sync")
pod = sync["spec"]["template"]["spec"]
assert pod["securityContext"].get("fsGroup") == 65532
assert pod["securityContext"].get("runAsUser") == 65532
assert pod["securityContext"].get("runAsGroup") == 65532
init = pod.get("initContainers", [])
assert [c.get("name") for c in init] == ["factory-git-sync-passwd"], init
passwd_init = init[0]
assert "@sha256:" in passwd_init["image"], passwd_init["image"]
assert passwd_init["securityContext"]["readOnlyRootFilesystem"] is True
passwd_mounts = {m["name"]: m for m in passwd_init["volumeMounts"]}
assert passwd_mounts["git-sync-passwd"]["mountPath"] == "/etc-git-sync-passwd"
sidecar = next(c for c in pod["containers"] if c["name"] == "factory-git-sync")
assert "--add-user" in sidecar["args"], sidecar["args"]
sidecar_mounts = {m["name"]: m for m in sidecar["volumeMounts"]}
passwd_mount = sidecar_mounts["git-sync-passwd"]
assert passwd_mount["mountPath"] == "/etc/passwd"
assert passwd_mount.get("subPath") == "passwd", passwd_mount
assert not passwd_mount.get("readOnly", False), "git-sync should be able to append with --add-user"
assert sidecar_mounts["factory"]["mountPath"] == "/factory"
assert sidecar_mounts["git-sync-tmp"]["mountPath"] == "/tmp"
assert sidecar_mounts["factory-git-secret"]["readOnly"] is True
volumes = {v["name"]: v for v in pod.get("volumes", [])}
assert volumes["git-sync-passwd"].get("emptyDir") == {}, "SSH Deployment lacks the passwd emptyDir"
secret_items = volumes["factory-git-secret"]["secret"]["items"]
modes = {i["path"]: i["mode"] for i in secret_items}
assert modes == {"ssh": 0o440, "known_hosts": 0o440}, modes
reader = next(c for c in pod["containers"] if c["name"] == "factory-sync")
reader_mounts = {m["name"]: m for m in reader["volumeMounts"]}
assert reader_mounts["factory"]["mountPath"] == "/factory"
assert reader_mounts["factory"].get("readOnly") is True
assert {e["name"]: e for e in reader["env"]}["FACTORY_SOURCE_DIR"]["value"] == "/factory/source"
PY
pass "factory gitSync SSH credentials use passwd init, --add-user, fsGroup 65532 and 0440 items"

render "$tmp/gitssh-job.yaml" prod deploy -n platform -f "$prod" \
  --set control-plane.factory.gitSync.enabled=false \
  --set control-plane.factory.syncJob.enabled=true \
  --set control-plane.factory.gitSync.repository=git@github.com:acme/agentarch-config.git \
  --set control-plane.factory.gitSync.sshKey=ssh \
  --set control-plane.factory.gitSync.knownHostsKey=known_hosts
python3 - "$tmp/gitssh-job.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
job = next(d for d in docs if d.get("kind") == "Job" and d["metadata"]["name"] == "prod-control-plane-factory-sync")
pod = job["spec"]["template"]["spec"]
assert pod["securityContext"].get("fsGroup") == 65532
assert [c.get("name") for c in pod.get("initContainers", [])] == [
    "factory-git-sync-passwd", "factory-git-sync"
], [c.get("name") for c in pod.get("initContainers", [])]
passwd_init, git_sync = pod["initContainers"]
assert passwd_init["securityContext"]["readOnlyRootFilesystem"] is True
assert "@sha256:" in passwd_init["image"]
assert {m["name"]: m for m in passwd_init["volumeMounts"]}["git-sync-passwd"]["mountPath"] == "/etc-git-sync-passwd"
assert "--add-user" in git_sync["args"], git_sync["args"]
assert "--one-time" in git_sync["args"], git_sync["args"]
git_sync_mounts = {m["name"]: m for m in git_sync["volumeMounts"]}
passwd_mount = git_sync_mounts["git-sync-passwd"]
assert passwd_mount["mountPath"] == "/etc/passwd"
assert passwd_mount.get("subPath") == "passwd"
assert not passwd_mount.get("readOnly", False)
assert git_sync_mounts["factory-git-secret"]["readOnly"] is True
volumes = {v["name"]: v for v in pod.get("volumes", [])}
assert volumes["git-sync-passwd"].get("emptyDir") == {}, "SSH syncJob lacks the passwd emptyDir"
modes = {i["path"]: i["mode"] for i in volumes["factory-git-secret"]["secret"]["items"]}
assert modes == {"ssh": 0o440, "known_hosts": 0o440}, modes
factoryctl = next(c for c in pod["containers"] if c["name"] == "factory-sync")
factoryctl_mounts = {m["name"]: m for m in factoryctl["volumeMounts"]}
assert factoryctl_mounts["factory"]["mountPath"] == "/factory"
assert factoryctl_mounts["factory"].get("readOnly") is True
args = factoryctl["args"]
assert args[args.index("--source") + 1] == "/factory/source"
PY
pass "factory syncJob SSH credentials use passwd init, --add-user, fsGroup 65532 and 0440 items"

# Extra env/volumes/mounts are accepted both at the top level and under
# control-plane, and apply to both API and worker Deployments.
render "$tmp/extra.yaml" prod deploy -n platform -f "$prod" \
  --set 'extraEnv[0].name=TOP_LEVEL_ENV' --set 'extraEnv[0].value=top' \
  --set 'control-plane.extraEnv[0].name=NESTED_ENV' --set 'control-plane.extraEnv[0].value=nested' \
  --set 'extraVolumes[0].name=topvol' --set 'extraVolumes[0].emptyDir={}' \
  --set 'extraVolumeMounts[0].name=topvol' --set 'extraVolumeMounts[0].mountPath=/tmp/topvol' \
  --set 'control-plane.extraVolumes[0].name=nestedvol' --set 'control-plane.extraVolumes[0].emptyDir={}' \
  --set 'control-plane.extraVolumeMounts[0].name=nestedvol' --set 'control-plane.extraVolumeMounts[0].mountPath=/tmp/nestedvol'
python3 - "$tmp/extra.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
for name in ("prod-control-plane", "prod-control-plane-worker"):
    dep = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == name)
    pod = dep["spec"]["template"]["spec"]
    container = pod["containers"][0]
    env = {e["name"]: e.get("value") for e in container["env"]}
    assert env.get("TOP_LEVEL_ENV") == "top" and env.get("NESTED_ENV") == "nested", f"{name}: extra env missing"
    volumes = {v["name"] for v in pod.get("volumes", [])}
    mounts = {m["name"] for m in container.get("volumeMounts", [])}
    for expected in ("topvol", "nestedvol"):
        assert expected in volumes and expected in mounts, f"{name}: {expected} volume/mount missing"
PY
pass "extra env/volumes/mounts merge for API and worker"

# ---------------------------------------------------------------------------
# Feature overrides: CA bundle, Temporal mTLS, bundled scrubbing Collector
# exporting externally, external proxy, registry/pull secrets, hook modes.
# ---------------------------------------------------------------------------
render "$tmp/features.yaml" agentarch deploy -n agentarch -f "$prod" \
  --set caBundle.enabled=true \
  --set temporal.tls.mtls=true \
  --set control-plane.replicaCount=2 \
  --set control-plane.worker.enabled=true \
  --set control-plane.worker.replicaCount=2 \
  --set opentelemetry-collector.enabled=true \
  --set telemetry.otlpEndpoint= \
  --set telemetry.agentOtlpEndpoint= \
  --set-json 'networkPolicy.external.collector.cidrs=[]' \
  --set-json 'networkPolicy.external.collector.ports=[]' \
  --set telemetry.collector.externalExporter.endpoint=https://otlp.example.com:4318 \
  --set telemetry.collector.externalExporter.protocol=grpc \
  --set telemetry.collector.externalExporter.headers.authorization=example

python3 - "$tmp/features.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
def named(kind, name):
    return [d for d in docs if d.get("kind") == kind and d.get("metadata", {}).get("name") == name][0]
api = named("Deployment", "agentarch-control-plane")
cm = named("ConfigMap", "agentarch-control-plane")
data = cm["data"]
for key in ("TEMPORAL_TLS_CA_FILE", "TEMPORAL_TLS_CERT_FILE", "TEMPORAL_TLS_KEY_FILE"):
    assert data[key].startswith("/etc/agentarch/temporal/")
assert data["AGENT_OTEL_EXPORTER_OTLP_ENDPOINT"] == "http://agentarch-opentelemetry-collector.agentarch.svc:4318"
assert data["OTEL_EXPORTER_OTLP_ENDPOINT"] == "http://agentarch-opentelemetry-collector.agentarch.svc:4317"
pod = api["spec"]["template"]["spec"]
mounts = {m["name"]: m["mountPath"] for m in pod["containers"][0]["volumeMounts"]}
assert mounts["ca-bundle"] == "/etc/agentarch/ca"
assert mounts["temporal-tls"] == "/etc/agentarch/temporal"
envs = {e["name"]: e for e in pod["containers"][0]["env"]}
assert envs["SSL_CERT_FILE"]["value"] == "/etc/agentarch/ca/ca-bundle.crt"
assert envs["SSL_CERT_DIR"]["value"] == "/etc/agentarch/ca"
sync = named("Deployment", "agentarch-control-plane-factory-sync")
sync_sidecar = next(c for c in sync["spec"]["template"]["spec"]["containers"] if c["name"] == "factory-git-sync")
sync_sidecar_mounts = {m["name"]: m for m in sync_sidecar["volumeMounts"]}
assert sync_sidecar_mounts["ca-bundle"]["mountPath"] == "/etc/agentarch/ca"
assert sync_sidecar_mounts["ca-bundle"]["readOnly"] is True
assert sync_sidecar_mounts["git-sync-tmp"]["mountPath"] == "/tmp"
assert not sync_sidecar_mounts["git-sync-tmp"].get("readOnly", False)
tls_items = [v for v in pod["volumes"] if v["name"] == "temporal-tls"][0]["secret"]["items"]
assert {i["path"] for i in tls_items} == {"ca.crt", "tls.crt", "tls.key"}
ca_items = [v for v in pod["volumes"] if v["name"] == "ca-bundle"][0]["secret"]["items"]
assert ca_items[0]["path"] == "ca-bundle.crt"
# Collector ConfigMap name matches the subchart workload/Service and keeps scrubbing.
collector_cm = named("ConfigMap", "agentarch-opentelemetry-collector")
named("Service", "agentarch-opentelemetry-collector")
named("Deployment", "agentarch-opentelemetry-collector")
config = collector_cm["data"]["relay"]
for needle in ("transform/scrub", "redaction/keys", "otlp/external", "headers:", "authorization: example"):
    assert needle in config, f"collector config lacks {needle}"
assert "otlphttp/tempo" not in config, "production collector should not export to Tempo"
# Custom release/namespace with registry, pull secrets and external proxy.
PY
pass "CA bundle, Temporal mTLS, scrubbing Collector external exporter"

render "$tmp/registry.yaml" demo deploy -n team -f "$prod" \
  --set images.registry=registry.example.com \
  --set images.prefix=mirror/agentarch \
  --set images.pullSecrets[0]=registry-creds \
  --set egressProxy.enabled=false \
  --set egressProxy.external.enabled=true \
  --set egressProxy.external.url=http://proxy.example.com:3128 \
  --set egressProxy.external.cidrs[0]=198.51.100.0/24 \
  --set egressProxy.external.ports[0]=3128

python3 - "$tmp/registry.yaml" <<'PY'
import os, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
def named(kind, name):
    return [d for d in docs if d.get("kind") == kind and d.get("metadata", {}).get("name") == name][0]
prefix = "registry.example.com/mirror/agentarch/"
api = named("Deployment", "demo-control-plane")
worker = named("Deployment", "demo-control-plane-worker")
sync = named("Deployment", "demo-control-plane-factory-sync")
migrate = named("Job", "demo-control-plane-migrate")
proxy = named("Deployment", "demo-egress-proxy") if any(d.get("kind") == "Deployment" and d.get("metadata", {}).get("name") == "demo-egress-proxy" for d in docs) else None
sandbox = named("SandboxTemplate", "agent-run")
for doc in (api, worker, sync, migrate):
    pod = doc["spec"]["template"]["spec"]
    for c in pod["containers"] + pod.get("initContainers", []):
        assert c["image"].startswith(prefix), f"{doc['metadata']['name']}/{c['name']} image {c['image']} is not mirrored"
    assert pod.get("imagePullSecrets") == [{"name": "registry-creds"}], f"{doc['metadata']['name']} lacks pullSecrets"
# The vendored agent-sandbox controller follows the same global mirror and
# pull-secret settings.
as_controller = named("Deployment", "agent-sandbox-controller")
as_pod = as_controller["spec"]["template"]["spec"]
assert as_pod["containers"][0]["image"].startswith(prefix), "agent-sandbox controller image is not mirrored"
assert "@sha256:" in as_pod["containers"][0]["image"]
assert as_pod.get("imagePullSecrets") == [{"name": "registry-creds"}], "agent-sandbox controller lacks pullSecrets"
assert proxy is None, "bundled proxy rendered while external proxy is enabled"
sandbox_pod = sandbox["spec"]["podTemplate"]["spec"]
assert sandbox_pod["containers"][0]["image"].startswith(prefix)
assert sandbox_pod.get("imagePullSecrets") == [{"name": "registry-creds"}]
cm = named("ConfigMap", "demo-control-plane")
assert cm["data"]["SANDBOX_INIT_IMAGE"] == prefix + os.environ["BUSYBOX_REFERENCE"]
assert cm["data"]["EGRESS_PROXY_URL"] == "http://proxy.example.com:3128"
run_np = named("NetworkPolicy", "demo-agent-run")
assert not any(d.get("kind") == "NetworkPolicy" and d.get("metadata", {}).get("name") == "demo-egress-proxy" for d in docs)
rules = run_np["spec"]["egress"]
proxy_rules = [rule for rule in rules if any(peer.get("ipBlock", {}).get("cidr") == "198.51.100.0/24" for peer in rule.get("to", []))]
assert proxy_rules, "egressProxy.external.cidrs did not render a NetworkPolicy rule"
assert proxy_rules[0]["ports"] == [{"protocol": "TCP", "port": 3128}], f"unexpected external proxy ports: {proxy_rules[0]['ports']}"
PY
pass "registry mirror/pull secrets and external egress proxy"

# The external proxy NetworkPolicy peer comes from egressProxy.external and
# falls back to port 3128 when ports is omitted.
render "$tmp/extproxy-default.yaml" prod deploy -n platform -f "$prod" \
  --set egressProxy.enabled=false \
  --set egressProxy.external.enabled=true \
  --set egressProxy.external.url=http://proxy.example.com:3128 \
  --set egressProxy.external.cidrs[0]=198.51.100.0/24
python3 - "$tmp/extproxy-default.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
np = next(d for d in docs if d.get("kind") == "NetworkPolicy" and d["metadata"]["name"] == "prod-agent-run")
proxy_rules = [rule for rule in np["spec"]["egress"] if any(peer.get("ipBlock", {}).get("cidr") == "198.51.100.0/24" for peer in rule.get("to", []))]
assert proxy_rules, "external proxy rule missing"
assert proxy_rules[0]["ports"] == [{"protocol": "TCP", "port": 3128}], f"default external proxy port is not 3128: {proxy_rules[0]['ports']}"
PY
pass "external proxy default port 3128"

# sandbox.initImage rewriting: repository + tag + digest survives registry and
# prefix mirroring in every form, and malformed references fail fast.
init_digest="$BUSYBOX_DIGEST"
for form in tag_digest digest_only; do
  if [ "$form" = tag_digest ]; then init_value="busybox:1.36@$init_digest"; else init_value="busybox@$init_digest"; fi
  render "$tmp/init-$form.yaml" prod deploy -n platform -f "$prod" \
    --set images.registry=registry.example.com \
    --set images.prefix=mirror/agentarch \
    --set "sandbox.initImage=$init_value"
  python3 - "$tmp/init-$form.yaml" "$form" <<'PY'
import os, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
cm = next(d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "prod-control-plane")
want = "registry.example.com/mirror/agentarch/" + os.environ["BUSYBOX_REFERENCE"]
assert cm["data"]["SANDBOX_INIT_IMAGE"] == want, f"{sys.argv[2]}: got {cm['data']['SANDBOX_INIT_IMAGE']!r}, want {want!r}"
PY
done
pass "sandbox.initImage registry+prefix with tag+digest and digest-only"

render "$tmp/init-registry-only.yaml" prod deploy -n platform -f "$prod" \
  --set images.registry=registry.example.com \
  --set "sandbox.initImage=busybox@$init_digest"
render "$tmp/init-prefix-only.yaml" prod deploy -n platform -f "$prod" \
  --set images.prefix=mirror/agentarch \
  --set "sandbox.initImage=busybox@$init_digest"
render "$tmp/init-full-ref.yaml" prod deploy -n platform -f "$prod" \
  --set images.registry=registry.example.com \
  --set images.prefix=mirror/agentarch \
  --set "sandbox.initImage=ghcr.io/library/busybox:1.36@$init_digest"
python3 - "$tmp/init-registry-only.yaml" "$tmp/init-prefix-only.yaml" "$tmp/init-full-ref.yaml" <<'PY'
import os, sys, yaml
def init_image(path):
    docs = [d for d in yaml.safe_load_all(open(path)) if isinstance(d, dict)]
    return next(d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "prod-control-plane")["data"]["SANDBOX_INIT_IMAGE"]
digest = os.environ["BUSYBOX_DIGEST"]
assert init_image(sys.argv[1]) == f"registry.example.com/busybox@{digest}", init_image(sys.argv[1])
assert init_image(sys.argv[2]) == f"mirror/agentarch/busybox@{digest}", init_image(sys.argv[2])
assert init_image(sys.argv[3]) == f"registry.example.com/mirror/agentarch/library/busybox@{digest}", init_image(sys.argv[3])
PY
pass "sandbox.initImage registry-only, prefix-only and full-reference forms"

render "$tmp/init-tag-local.yaml" agentarch deploy -n control-plane -f "$local" \
  --set control-plane.enabled=true \
  --set existingSecret=agentarch-control-plane \
  --set-json 'devSecrets=null' \
  --set images.registry=registry.example.com \
  --set images.prefix=mirror/agentarch \
  --set sandbox.initImage=busybox:1.36
python3 - "$tmp/init-tag-local.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
cm = next(d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "agentarch-control-plane")
assert cm["data"]["SANDBOX_INIT_IMAGE"] == "registry.example.com/mirror/agentarch/busybox:1.36", cm["data"]["SANDBOX_INIT_IMAGE"]
PY
pass "sandbox.initImage tag-only with registry+prefix in local profile"

for mode in helm argocd flux; do
  render "$tmp/hook-$mode.yaml" agentarch deploy -n agentarch -f "$prod" --set database.migrate.hookMode="$mode"
  python3 - "$tmp/hook-$mode.yaml" "$mode" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
job = [d for d in docs if d.get("kind") == "Job" and d["metadata"]["name"].endswith("-migrate")][0]
annotations = job["metadata"].get("annotations") or {}
mode = sys.argv[2]
if mode == "helm":
    assert annotations.get("helm.sh/hook") == "pre-install,pre-upgrade"
elif mode == "argocd":
    assert annotations.get("argocd.argoproj.io/hook") == "Sync"
    assert not any(k.startswith("helm.sh/hook") for k in annotations)
else:
    assert not any(k.startswith("helm.sh/hook") or k.startswith("argocd.argoproj.io/") for k in annotations)
pod = job["spec"]["template"]["spec"]
assert pod.get("serviceAccountName") == "default", pod.get("serviceAccountName")
assert pod.get("automountServiceAccountToken") is False, pod.get("automountServiceAccountToken")
normal_secrets = {
    d["metadata"]["name"]
    for d in docs
    if d.get("kind") == "Secret"
    and "helm.sh/hook" not in ((d.get("metadata", {}).get("annotations") or {}))
}
secret_refs = set()
for container in (pod.get("containers") or []) + (pod.get("initContainers") or []):
    for env in container.get("env") or []:
        ref = (env.get("valueFrom") or {}).get("secretKeyRef")
        if ref and ref.get("name"):
            secret_refs.add(ref["name"])
assert not (secret_refs & normal_secrets), f"migrate hook references chart-created Secret(s) {sorted(secret_refs & normal_secrets)}"
assert "agentarch-control-plane" in secret_refs, secret_refs
PY
done
pass "migration hook modes helm/argocd/flux keep default ServiceAccount, no token and pre-created Secret"

# Local development profile keeps the dev path and the strict egress shape.
render "$tmp/local.yaml" agentarch deploy -n control-plane -f "$local"
if ! helm template agentarch deploy -n control-plane -f "$local" \
  --set control-plane.enabled=true \
  --set existingSecret=agentarch-control-plane \
  --set-json 'devSecrets=null' | python3 scripts/check_egress_policy.py >/dev/null; then
  fail "local egress policy check failed"
fi
python3 - "$tmp/local.yaml" <<'PY'
import os, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]

def named(kind, name):
    for d in docs:
        if d.get("kind") == kind and d.get("metadata", {}).get("name") == name:
            return d
    raise AssertionError(f"missing {kind}/{name}")

names = {(d.get("kind"), d.get("metadata", {}).get("name")) for d in docs}
for required in [
    ("Deployment", "litellm"), ("Service", "litellm"), ("ConfigMap", "litellm-config"),
    ("Deployment", "temporal-frontend"), ("StatefulSet", "tempo"),
    ("StatefulSet", "agentarch-postgresql"), ("Service", "agentarch-postgresql"),
    ("Secret", "agentarch-postgresql"), ("ConfigMap", "agentarch-postgresql-initdb"),
    ("StatefulSet", "temporal-postgresql"), ("Service", "temporal-postgresql"),
    ("Secret", "temporal-postgresql"), ("Deployment", "agentarch-otel-collector"),
    ("SandboxTemplate", "agent-run"), ("Deployment", "agentarch-egress-proxy"),
    ("Deployment", "agent-sandbox-controller"),
]:
    assert required in names, f"local profile lacks {required}"
assert ("Deployment", "agentarch-control-plane") not in names, "local profile should keep the in-cluster control plane disabled"
assert not any("litellm-helm" in yaml.safe_dump(d) for d in docs), "local profile still renders litellm-helm resources"
assert not any(d.get("kind") == "Secret" and d.get("metadata", {}).get("name") == "litellm-dbcredentials" for d in docs), "litellm-dbcredentials Secret must be removed"

# Upstream LiteLLM monolith: one Deployment and Service named litellm on 4000.
dep = named("Deployment", "litellm")
svc = named("Service", "litellm")
assert dep["spec"]["replicas"] == 1
assert svc["spec"]["ports"] == [{"name": "http", "port": 4000, "protocol": "TCP", "targetPort": "http"}], svc["spec"]["ports"]
assert not any(d.get("kind") == "HorizontalPodAutoscaler" for d in docs), "local LiteLLM HPA must be disabled"
assert not any(d.get("kind") == "Deployment" and d["metadata"]["name"] in ("litellm-backend", "litellm-ui", "litellm-gateway") for d in docs), "monolith mode must not render componentized LiteLLM Deployments"
litellm_pod = dep["spec"]["template"]["spec"]
assert [c["name"] for c in litellm_pod["containers"]] == ["proxy"]
assert litellm_pod.get("serviceAccountName") == "default", litellm_pod.get("serviceAccountName")
assert litellm_pod.get("automountServiceAccountToken") is False, "local LiteLLM proxy must not mount a ServiceAccount token"
init_containers = litellm_pod.get("initContainers") or []
assert [c.get("name") for c in init_containers] == ["wait-for-postgres", "run-migrations"], init_containers
wait_pg, migrate_init = init_containers
assert os.environ["POSTGRES_DIGEST"] in str(wait_pg.get("image")), "wait-for-postgres must use the pinned postgres image"
assert wait_pg.get("command", [])[:2] == ["sh", "-c"], wait_pg.get("command")
assert "pg_isready -h agentarch-postgresql -p 5432" in wait_pg["command"][2], wait_pg["command"]
assert migrate_init["image"].startswith("ghcr.io/berriai/litellm:1.114.1"), migrate_init["image"]
assert migrate_init.get("args") == ["migrations"], migrate_init.get("args")
assert "command" not in migrate_init, "migration init must use the LiteLLM image entrypoint dispatch"
assert "ALL" in migrate_init["securityContext"]["capabilities"]["drop"]
migrate_env = {e["name"]: e for e in migrate_init.get("env", [])}
assert not any(d.get("kind") == "Job" and d.get("metadata", {}).get("name") == "litellm-migrations" for d in docs), "local monolith must not render a separate migrations Job"
assert not any(d.get("kind") == "ServiceAccount" and d.get("metadata", {}).get("name") == "litellm-gateway" for d in docs), "local monolith must not render a migration gate ServiceAccount"
assert not any(d.get("kind") in ("Role", "RoleBinding") and "litellm-migration" in d.get("metadata", {}).get("name", "") for d in docs), "local monolith must not render migration Job RBAC"
assert "wait-for-migrations" not in yaml.safe_dump(docs), "local monolith must not render the retired Job wait gate"
for d in docs:
    if d.get("kind") == "Role":
        for rule in d.get("rules", []) or []:
            assert not ("batch" in (rule.get("apiGroups") or []) and "jobs" in (rule.get("resources") or [])), f"local Role {d['metadata']['name']} grants batch/jobs access"
container = litellm_pod["containers"][0]
assert container["args"][:3] == ["proxy", "--port", "4000"], container["args"]
assert container["image"].startswith("ghcr.io/berriai/litellm:1.114.1"), container["image"]
env = {e["name"]: e for e in container["env"]}
assert env["LITELLM_MASTER_KEY"]["valueFrom"]["secretKeyRef"] == {"name": "agentarch-control-plane", "key": "litellmMasterKey"}
assert env["DATABASE_HOST"]["value"] == "agentarch-postgresql"
assert env["DATABASE_NAME"]["value"] == "litellm"
assert env["DATABASE_USER"]["valueFrom"]["secretKeyRef"] == {"name": "agentarch-postgresql", "key": "username"}
assert env["DATABASE_PASSWORD"]["valueFrom"]["secretKeyRef"] == {"name": "agentarch-postgresql", "key": "password"}
assert migrate_init["image"] == container["image"], "migration init must reuse the proxy LiteLLM image"
for key in (
    "DATABASE_HOST",
    "DATABASE_PORT",
    "DATABASE_USER",
    "DATABASE_USERNAME",
    "DATABASE_NAME",
    "DATABASE_SSLMODE",
    "DATABASE_PASSWORD",
    "DISABLE_SCHEMA_UPDATE",
):
    assert migrate_env.get(key) == env.get(key), f"run-migrations {key} differs from proxy env: {migrate_env.get(key)!r} != {env.get(key)!r}"
assert env["LITELLM_OTEL_V2"]["value"] == "true"
assert env["OTEL_ENDPOINT"]["value"] == "http://agentarch-otel-collector.control-plane.svc:4318"
assert container["envFrom"] == [{"secretRef": {"name": "agentarch-litellm-upstream"}}], container.get("envFrom")
assert container["readinessProbe"]["httpGet"]["path"] == "/health/readiness"
assert container["livenessProbe"]["httpGet"]["path"] == "/health/liveliness"
assert "ALL" in container["securityContext"]["capabilities"]["drop"]
assert litellm_pod["securityContext"]["seccompProfile"]["type"] == "RuntimeDefault"
assert container["resources"]["requests"]["cpu"] == "250m"
assert container["resources"]["limits"]["memory"] == "2Gi"
config_text = yaml.safe_dump(named("ConfigMap", "litellm-config"))
for needle in ("deepseek-flash", "deepseek-chat", "PROXY_MASTER_KEY", "budget_exceeded_status_code"):
    assert needle in config_text, f"litellm-config lacks {needle}"

# Local Postgres decoupling: platform and Temporal have their own workloads,
# roles and Secrets; Temporal never references LiteLLM or the platform DB.
platform_sts = named("StatefulSet", "agentarch-postgresql")
platform_spec = platform_sts["spec"]["template"]["spec"]
platform_container = platform_spec["containers"][0]
assert platform_container["image"].endswith("@" + os.environ["POSTGRES_DIGEST"])
assert platform_container["readinessProbe"]["exec"]["command"]
platform_env = {e["name"]: e for e in platform_container["env"]}
assert platform_env["POSTGRES_USER"]["value"] == "postgres"
assert platform_env["POSTGRES_DB"]["value"] == "postgres"
assert platform_env["POSTGRES_PASSWORD"]["valueFrom"]["secretKeyRef"] == {"name": "agentarch-postgresql", "key": "postgres-password"}
assert platform_env["POSTGRES_APP_USER"]["valueFrom"]["secretKeyRef"] == {"name": "agentarch-postgresql", "key": "username"}
assert platform_env["POSTGRES_APP_DATABASE"]["value"] == "litellm"
platform_secret = named("Secret", "agentarch-postgresql")
assert platform_secret["stringData"]["username"] == "litellm"
assert "postgres-password" in platform_secret["stringData"]
init_script = named("ConfigMap", "agentarch-postgresql-initdb")["data"]["01-platform-role.sh"]
assert "CREATE ROLE" in init_script and "CREATE DATABASE" in init_script
assert "$POSTGRES_APP_USER" in init_script and "$POSTGRES_APP_PASSWORD" in init_script
assert ("local" + "-dev") not in init_script, "platform Postgres init ConfigMap must not duplicate the dev secret literal"
platform_docs = [d for d in docs if str(d.get("metadata", {}).get("name", "")).startswith("agentarch-postgresql")]
platform_text = yaml.safe_dump(platform_docs)
assert "CREATEDB" not in platform_text, "platform Postgres still grants CREATEDB"
assert "temporal" not in platform_text.lower(), "platform Postgres still references Temporal"
assert "litellm-dbcredentials" not in platform_text

temporal_sts = named("StatefulSet", "temporal-postgresql")
temporal_spec = temporal_sts["spec"]["template"]["spec"]
temporal_container = temporal_spec["containers"][0]
assert temporal_container["image"].endswith("@" + os.environ["POSTGRES_DIGEST"])
assert temporal_container["readinessProbe"]["exec"]["command"]
temporal_env = {e["name"]: e for e in temporal_container["env"]}
assert temporal_env["POSTGRES_USER"]["value"] == "temporal"
assert temporal_env["POSTGRES_DB"]["value"] == "postgres"
assert temporal_env["POSTGRES_PASSWORD"]["valueFrom"]["secretKeyRef"] == {"name": "temporal-postgresql", "key": "password"}
assert "POSTGRES_APP_USER" not in temporal_env
temporal_secret = named("Secret", "temporal-postgresql")
assert temporal_secret["stringData"]["username"] == "temporal"
assert "postgres-password" not in temporal_secret["stringData"]
temporal_docs = [d for d in docs if str(d.get("metadata", {}).get("name", "")).startswith("temporal")]
temporal_text = yaml.safe_dump(temporal_docs)
assert "temporal-postgresql" in temporal_text
assert "agentarch-postgresql" not in temporal_text, "Temporal still references platform Postgres"
assert "litellm-dbcredentials" not in temporal_text
temporal_config = yaml.safe_dump(named("ConfigMap", "temporal-config"))
assert "temporal-postgresql:5432" in temporal_config
assert "user: temporal" in temporal_config
assert "litellm" not in temporal_config
PY
pass "local development profile decouples Temporal/Postgres and runs LiteLLM monolith"

render "$tmp/local-litellm-disabled.yaml" agentarch deploy -n control-plane -f "$local" \
  --set litellm.enabled=false
python3 - "$tmp/local-litellm-disabled.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
dump = yaml.safe_dump(docs)
assert not any(d.get("kind") == "ServiceAccount" and d.get("metadata", {}).get("name") == "litellm-gateway" for d in docs), "disabled bundled LiteLLM still renders its gate ServiceAccount"
assert not any(d.get("kind") in ("Role", "RoleBinding") and "litellm-migration" in d.get("metadata", {}).get("name", "") for d in docs), "disabled bundled LiteLLM still renders migration RBAC"
assert not any(d.get("kind") == "Job" and d.get("metadata", {}).get("name") == "litellm-migrations" for d in docs), "disabled bundled LiteLLM still renders its migrations Job"
for init_name in ("wait-for-postgres", "run-migrations", "wait-for-migrations"):
    assert init_name not in dump, f"disabled bundled LiteLLM still renders {init_name}"
PY
pass "LiteLLM migrations run as ordered proxy init containers only with bundled LiteLLM"

# A LiteLLM image upgrade must roll the proxy pod template and rerun the
# migration init container before serving; there is no normal Job whose stale
# completion/TTL could block an upgrade or a later pod restart.
render "$tmp/local-litellm-upgrade.yaml" agentarch deploy -n control-plane -f "$local" \
  --set litellm.image.tag=1.114.2
python3 - "$tmp/local.yaml" "$tmp/local-litellm-upgrade.yaml" <<'PY'
import sys, yaml

def load(path):
    return [d for d in yaml.safe_load_all(open(path)) if isinstance(d, dict)]

def named(docs, kind, name):
    for d in docs:
        if d.get("kind") == kind and d.get("metadata", {}).get("name") == name:
            return d
    raise AssertionError(f"missing {kind}/{name}")

base_docs = load(sys.argv[1])
upgraded_docs = load(sys.argv[2])
base_dep = named(base_docs, "Deployment", "litellm")
upgraded_dep = named(upgraded_docs, "Deployment", "litellm")
assert base_dep["spec"]["template"] != upgraded_dep["spec"]["template"], "LiteLLM image change did not roll the proxy pod template"
upgraded_pod = upgraded_dep["spec"]["template"]["spec"]
assert [c.get("name") for c in upgraded_pod["initContainers"]] == ["wait-for-postgres", "run-migrations"]
proxy_image = upgraded_pod["containers"][0]["image"]
migration_image = upgraded_pod["initContainers"][1]["image"]
assert "1.114.2" in proxy_image and migration_image == proxy_image, (proxy_image, migration_image)
assert not any(d.get("kind") == "Job" and d.get("metadata", {}).get("name") == "litellm-migrations" for d in upgraded_docs), "upgraded local monolith must not retain a separate migration Job"
PY
pass "LiteLLM image upgrade rolls proxy and migration init container without a Job lifecycle"

# Local in-cluster control plane uses a pre-created Secret (the one
# scripts/dev/bootstrap-secrets.sh creates) so its migration hook has all
# required keys before the release renders.
render "$tmp/local-incluster.yaml" agentarch deploy -n control-plane -f "$local" \
  --set control-plane.enabled=true \
  --set existingSecret=agentarch-control-plane \
  --set-json 'devSecrets=null'
python3 - "$tmp/local-incluster.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
def named(kind, name):
    for d in docs:
        if d.get("kind") == kind and d.get("metadata", {}).get("name") == name:
            return d
    raise AssertionError(f"missing {kind}/{name}")
assert named("Deployment", "agentarch-control-plane")
job = named("Job", "agentarch-control-plane-migrate")
assert job["metadata"]["annotations"]["helm.sh/hook"] == "pre-install,pre-upgrade"
pod = job["spec"]["template"]["spec"]
assert pod.get("serviceAccountName") == "default"
assert pod.get("automountServiceAccountToken") is False
assert not any(d.get("kind") == "Secret" and d.get("metadata", {}).get("name") == "agentarch-control-plane" for d in docs), "existingSecret must not also be rendered as a chart-managed Secret"
ref = pod["containers"][0]["env"][0]["valueFrom"]["secretKeyRef"]
assert ref["name"] == "agentarch-control-plane" and ref["key"] == "migrationDatabaseUrl", ref
PY
pass "local in-cluster render uses a pre-created Secret and safe migration hook"

render "$tmp/local-migrate-disabled.yaml" agentarch deploy -n control-plane -f "$local" \
  --set control-plane.enabled=true \
  --set database.migrate.enabled=false
python3 - "$tmp/local-migrate-disabled.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
assert not any(d.get("kind") == "Job" and d.get("metadata", {}).get("name") == "agentarch-control-plane-migrate" for d in docs), "database.migrate.enabled=false must not render the migrate Job"
assert any(d.get("kind") == "Deployment" and d.get("metadata", {}).get("name") == "agentarch-control-plane" for d in docs)
PY
pass "local in-cluster render with database.migrate.enabled=false omits the migrate Job"

# Runtime builder: disabled by default, and enabled renders only non-secret
# ConfigMap values (the App credential stays in the Kubernetes Secret).
HARNESS_BASE="$HARNESS_BASE_REFERENCE"
render "$tmp/runtime-builder.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=true \
  --set control-plane.factory.runtimeHarnessBase="$HARNESS_BASE" \
  --set control-plane.runtimeBuilder.allowedPrincipals[0]=alice \
  --set control-plane.runtimeBuilder.allowedPrincipals[1]=login:bob \
  --set control-plane.runtimeBuilder.configRepositories[0]=acme/other-config \
  --set control-plane.runtimeBuilder.concurrency=2 \
  --set control-plane.runtimeBuilder.buildTimeout=30m \
  --set control-plane.runtimeBuilder.pollInterval=5s
python3 - "$tmp/runtime-builder.yaml" "$HARNESS_BASE" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
harness = sys.argv[2]
cm = next(d for d in docs if d.get("kind") == "ConfigMap" and d.get("metadata", {}).get("name") == "agentarch-control-plane")
data = cm["data"]
for key, value in {
    "RUNTIME_HARNESS_BASE": harness,
    "RUNTIME_BUILDER_ENABLED": "true",
    "RUNTIME_BUILD_PROVIDER": "github",
    "RUNTIME_IMAGE_REGISTRY": "ghcr.io",
    "RUNTIME_BUILD_REGISTRY": "ghcr.io",
    "RUNTIME_IMAGE_PREFIX": "agentarchdev/agentarch/runtimes",
    "RUNTIME_BUILD_IMAGE_PREFIX": "agentarchdev/agentarch/runtimes",
    "RUNTIME_BUILD_ALLOWED_PRINCIPALS": "alice,login:bob",
    "RUNTIME_BUILD_CONFIG_REPOSITORIES": "acme/other-config",
    "RUNTIME_BUILD_CONCURRENCY": "2",
    "RUNTIME_BUILD_TIMEOUT": "30m",
    "RUNTIME_BUILD_POLL_INTERVAL": "5s",
    "RUNTIME_BUILD_APP_SECRET": "agentarch-builder",
}.items():
    assert data.get(key) == value, f"runtime builder ConfigMap {key}={data.get(key)!r}, want {value!r}"
assert "private_key" not in data and "app_id" not in data, "builder App credential leaked into ConfigMap"
workers = [d for d in docs if d.get("kind") == "Deployment" and d.get("metadata", {}).get("name", "").endswith(("-worker", "-control-plane"))]
assert len(workers) >= 2
PY
# runtimeBuilder.harnessBase is an alias that feeds the shared RUNTIME_HARNESS_BASE.
render "$tmp/runtime-builder-alias.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=true \
  --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE"
grep -q "RUNTIME_HARNESS_BASE: \"$HARNESS_BASE\"" "$tmp/runtime-builder-alias.yaml" || fail "runtimeBuilder.harnessBase alias did not feed RUNTIME_HARNESS_BASE"
pass "runtime builder render keeps App credentials in the Secret and emits non-secret ConfigMap values"

# Runtime registry aliases and provider normalization (F1/F6).
render "$tmp/legacy-registry.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.registry=registry.legacy.example.com:5000 \
  --set control-plane.runtimeBuilder.imagePrefix=legacy/runtimes
render "$tmp/canonical-registry.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.registry= \
  --set control-plane.runtimeBuilder.imagePrefix= \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.canonical.example.com:5000 \
  --set control-plane.runtimeRegistries.defaultImagePrefix=canonical/runtimes \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["registry.canonical.example.com:5000"]'
render "$tmp/equal-registry.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.equal.example.com \
  --set control-plane.runtimeBuilder.registry=registry.equal.example.com \
  --set control-plane.runtimeRegistries.defaultImagePrefix=equal/runtimes \
  --set control-plane.runtimeBuilder.imagePrefix=equal/runtimes
python3 - "$tmp/legacy-registry.yaml" "$tmp/canonical-registry.yaml" "$tmp/equal-registry.yaml" <<'PY'
import sys, yaml

def cm(path):
    docs = [d for d in yaml.safe_load_all(open(path)) if isinstance(d, dict)]
    return next(d for d in docs if d.get("kind") == "ConfigMap" and d.get("metadata", {}).get("name") == "agentarch-control-plane")["data"]

cases = [
    (cm(sys.argv[1]), "registry.legacy.example.com:5000", "legacy/runtimes"),
    (cm(sys.argv[2]), "registry.canonical.example.com:5000", "canonical/runtimes"),
    (cm(sys.argv[3]), "registry.equal.example.com", "equal/runtimes"),
]
for data, registry, prefix in cases:
    assert data["RUNTIME_IMAGE_REGISTRY"] == registry, data["RUNTIME_IMAGE_REGISTRY"]
    assert data["RUNTIME_BUILD_REGISTRY"] == registry, data["RUNTIME_BUILD_REGISTRY"]
    assert data["RUNTIME_IMAGE_PREFIX"] == prefix, data["RUNTIME_IMAGE_PREFIX"]
    assert data["RUNTIME_BUILD_IMAGE_PREFIX"] == prefix, data["RUNTIME_BUILD_IMAGE_PREFIX"]
    assert data["RUNTIME_BUILD_PROVIDER"] == "none", data["RUNTIME_BUILD_PROVIDER"]
assert cm(sys.argv[2])["ALLOWED_IMAGE_REGISTRIES"] == "registry.canonical.example.com:5000"
PY
pass "runtime registry legacy, canonical and equal aliases render both env names"

render "$tmp/provider-github.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=true \
  --set control-plane.runtimeBuilder.provider=github \
  --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE"
render "$tmp/provider-none.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=false \
  --set control-plane.runtimeBuilder.provider=none
grep -q 'RUNTIME_BUILD_PROVIDER: "github"' "$tmp/provider-github.yaml" || fail "provider=github did not render"
grep -q 'RUNTIME_BUILD_PROVIDER: "none"' "$tmp/provider-none.yaml" || fail "provider=none did not render"
pass "runtime builder provider github/none render values"

# Pull secrets merge onto the runtime SandboxTemplate only and deduplicate.
render "$tmp/runtime-pull-secrets.yaml" agentarch deploy -n prod -f "$prod" \
  --set images.pullSecrets[0]=shared-pull \
  --set images.pullSecrets[1].name=image-only \
  --set control-plane.runtimeRegistries.pullSecrets[0]=runtime-only \
  --set control-plane.runtimeRegistries.pullSecrets[1].name=shared-pull \
  --set control-plane.runtimeRegistries.pullSecrets[2].name=runtime-two
python3 - "$tmp/runtime-pull-secrets.yaml" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
def named(kind, name):
    return next(d for d in docs if d.get("kind") == kind and d.get("metadata", {}).get("name") == name)
sandbox = named("SandboxTemplate", "agent-run")["spec"]["podTemplate"]["spec"]
assert sandbox.get("imagePullSecrets") == [
    {"name": "shared-pull"},
    {"name": "image-only"},
    {"name": "runtime-only"},
    {"name": "runtime-two"},
], sandbox.get("imagePullSecrets")
for name in ("agentarch-control-plane", "agentarch-control-plane-worker", "agentarch-control-plane-factory-sync"):
    pod = named("Deployment", name)["spec"]["template"]["spec"]
    assert pod.get("imagePullSecrets") == [{"name": "shared-pull"}, {"name": "image-only"}], f"{name} pull secrets: {pod.get('imagePullSecrets')}"
    assert "runtime-only" not in yaml.safe_dump(pod), f"runtime pull secret leaked onto {name}"
text = open(sys.argv[1]).read()
assert "runtime-only" in text and "shared-pull" in text
assert "private_key" not in text
PY
pass "runtimeRegistries.pullSecrets merge and deduplicate on SandboxTemplate only"

# Harness base validation accepts arbitrary digest-pinned registries (not only GHCR).
INTERNAL_HARNESS="registry.internal.example.com:5000/team/harness-base@$HARNESS_BASE_DIGEST"
render "$tmp/internal-harness.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=true \
  --set control-plane.factory.runtimeHarnessBase="$INTERNAL_HARNESS"
grep -q "RUNTIME_HARNESS_BASE: \"$INTERNAL_HARNESS\"" "$tmp/internal-harness.yaml" || fail "internal registry harness base did not render"
pass "internal registry harness base renders"

# Chart allow-list matcher matrix (shared §1.3 contract).
render "$tmp/allow-host-path.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=true \
  --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set control-plane.runtimeRegistries.defaultRegistry=ghcr.io \
  --set control-plane.runtimeBuilder.registry=ghcr.io \
  --set control-plane.runtimeRegistries.defaultImagePrefix=acme \
  --set control-plane.runtimeBuilder.imagePrefix=acme \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["ghcr.io/acme"]'
render "$tmp/allow-port-path.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=true \
  --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set control-plane.runtimeBuilder.registry= \
  --set control-plane.runtimeBuilder.imagePrefix= \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.example.com:5000 \
  --set control-plane.runtimeRegistries.defaultImagePrefix=team \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["registry.example.com:5000/team"]'
render "$tmp/allow-bare-port.yaml" agentarch deploy -n prod -f "$prod" \
  --set control-plane.runtimeBuilder.enabled=true \
  --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set control-plane.runtimeBuilder.registry= \
  --set control-plane.runtimeBuilder.imagePrefix= \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.example.com:5000 \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["registry.example.com:5000"]'
pass "chart registry allow-list accepts host/path prefix and :port forms"

# Fail-fast cases.
for mode in helm argocd flux; do
  expect_fail_local "local chart-managed devSecrets with $mode migration hook" \
    --set control-plane.enabled=true --set database.migrate.hookMode="$mode"
  grep -q 'database.migrate.enabled requires existingSecret' "$tmp/unexpected.err" || fail "local migration failure message is not actionable ($mode)"
done
expect_fail "production without existingSecret" --set existingSecret=
expect_fail "production devSecrets" --set devSecrets.someKey=value
expect_fail "production dev auth" --set auth.mode=dev
expect_fail "production bundled Temporal" --set temporal.enabled=true
expect_fail "production bundled LiteLLM" --set litellm.enabled=true
expect_fail "production local Postgres" --set localPostgres.enabled=true
expect_fail "production platform local Postgres" --set localPostgres.platform.enabled=true
expect_fail "production temporal local Postgres" --set localPostgres.temporal.enabled=true
grep -q 'localPostgres is dev-only' "$tmp/unexpected.err" || fail "production local Postgres failure message is not actionable"
expect_fail "production bundled agentgateway" --set agentgateway.enabled=true
expect_fail "production Tempo" --set tempo.enabled=true
expect_fail "production allowUnscrubbed" --set telemetry.allowUnscrubbed=true
expect_fail "production missing OTLP endpoint" --set telemetry.otlpEndpoint=
expect_fail "production Collector without external exporter" --set opentelemetry-collector.enabled=true --set telemetry.otlpEndpoint= --set-json 'networkPolicy.external.collector.cidrs=[]' --set-json 'networkPolicy.external.collector.ports=[]'
expect_fail "production unpinned sandbox init image" --set sandbox.initImage=busybox:1.36
expect_fail "production missing control-plane digest" --set control-plane.image.digest=
expect_fail "production missing agent-sandbox digest" --set agent-sandbox.image.digest=
expect_fail "liveness probe pointed at readiness endpoint" --set control-plane.probes.liveness.path=/readyz
expect_fail "ingress routed to a nonexistent numeric port" --set ingress.servicePort=8081
expect_fail "malformed digest schema" --set control-plane.image.digest=sha256:xyz
expect_fail "invalid auth mode schema" --set auth.mode=basic
expect_fail "ingress TLS without secret" --set ingress.tls.secretName=
expect_fail "ingress routed to metrics" --set ingress.servicePort=metrics
expect_fail "missing gateway NetworkPolicy destination" --set networkPolicy.gatewayNamespace= --set-json 'networkPolicy.external.gateway.cidrs=[]' --set-json 'networkPolicy.external.gateway.ports=[]'
expect_fail "bundled and external egress proxy" --set egressProxy.external.enabled=true
expect_fail "Temporal mTLS without CA" --set temporal.tls.mtls=true --set temporal.tls.caKey=
expect_fail "factory sync Job without repository" --set control-plane.factory.gitSync.enabled=false --set control-plane.factory.syncJob.enabled=true --set control-plane.factory.gitSync.repository=
expect_fail "factory gitSync and syncJob together" --set control-plane.factory.syncJob.enabled=true
expect_fail "multi-replica legacy factory.sourceDir" --set control-plane.factory.gitSync.enabled=false --set control-plane.factory.sourceDir=/factory/source
expect_fail "legacy factory.sourceDir with separate worker" --set control-plane.factory.gitSync.enabled=false --set control-plane.factory.sourceDir=/factory/source --set control-plane.replicaCount=1 --set control-plane.worker.enabled=true
expect_fail "external egress proxy without NetworkPolicy peers" --set egressProxy.enabled=false --set egressProxy.external.enabled=true --set egressProxy.external.url=http://proxy.example.com:3128
expect_fail "external proxy peers with external proxy disabled" --set egressProxy.external.cidrs[0]=198.51.100.0/24
expect_fail "duplicate external proxy peer locations" --set egressProxy.enabled=false --set egressProxy.external.enabled=true --set egressProxy.external.url=http://proxy.example.com:3128 --set egressProxy.external.cidrs[0]=198.51.100.0/24 --set networkPolicy.external.proxy.cidrs[0]=198.51.100.0/24
expect_fail "sandbox.initImage malformed tag and digest" --set "sandbox.initImage=busybox:1.36:2@$BUSYBOX_DIGEST"
expect_fail "sandbox.initImage without repository" --set "sandbox.initImage=@$BUSYBOX_DIGEST"
expect_fail "sandbox.initImage malformed digest" --set 'sandbox.initImage=busybox@sha256:xyz'
expect_fail "tunnel enabled without existing Secret" --set tunnel.enabled=true
expect_fail "tunnel enabled without token key" --set tunnel.enabled=true --set tunnel.existingSecret=tunnel-secret --set tunnel.tokenKey=
expect_fail "tunnel enabled without production image digest" --set tunnel.enabled=true --set tunnel.existingSecret=tunnel-secret --set tunnel.image.digest=
expect_fail "tunnel replicas below one" --set tunnel.enabled=true --set tunnel.existingSecret=tunnel-secret --set tunnel.replicas=0
expect_fail_local "local Postgres child enabled without parent" --set localPostgres.enabled=false --set localPostgres.platform.enabled=true
expect_fail_local "local tunnel enabled without existing Secret" --set tunnel.enabled=true
expect_fail "runtime builder enabled without a live harness base" --set control-plane.runtimeBuilder.enabled=true
expect_fail "runtime builder placeholder harness base" --set control-plane.runtimeBuilder.enabled=true --set "control-plane.runtimeBuilder.harnessBase=${HARNESS_BASE_REPOSITORY}@sha256:0000000000000000000000000000000000000000000000000000000000000000"
expect_fail "runtime builder harness base mismatch with factory" --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" --set "control-plane.factory.runtimeHarnessBase=${HARNESS_BASE_REPOSITORY}@sha256:1111111111111111111111111111111111111111111111111111111111111111"
expect_fail "runtime builder registry not in allowedImageRegistries" --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" --set-json 'control-plane.factory.allowedImageRegistries=[]'
expect_fail "runtime builder without workflow worker" --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" --set control-plane.worker.enabled=false --set control-plane.workflowWorker=false
expect_fail "runtime builder invalid platform repository" --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" --set control-plane.runtimeBuilder.platformRepository=not-a-repo
expect_fail "runtime builder invalid app Secret name" --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" --set control-plane.runtimeBuilder.appSecret=Bad_Secret
expect_fail "runtime builder invalid timeout schema" --set control-plane.runtimeBuilder.buildTimeout=soon
expect_fail "runtime builder concurrency below one" --set control-plane.runtimeBuilder.concurrency=0
expect_fail "runtime builder enabled with provider=none" --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.provider=none
grep -q 'control-plane.runtimeBuilder.enabled=true requires provider=github; set enabled=false or provider=github' "$tmp/unexpected.err" || fail "provider=none failure message is not exact"
expect_fail "runtime registry canonical/legacy conflict" \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.canonical.example.com \
  --set control-plane.runtimeBuilder.registry=registry.legacy.example.com
expect_fail "runtime prefix canonical/legacy conflict" \
  --set control-plane.runtimeRegistries.defaultImagePrefix=canonical/runtimes \
  --set control-plane.runtimeBuilder.imagePrefix=legacy/runtimes
expect_fail "runtime allowedHosts canonical/legacy conflict" \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["ghcr.io"]' \
  --set-json 'control-plane.factory.allowedImageRegistries=["quay.io"]'
expect_fail "runtime allowedHosts trailing slash" \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["ghcr.io/acme/"]'
expect_fail "runtime allowedHosts malformed port" \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["ghcr.io:99999"]'
expect_fail "runtime allowedHosts scheme" \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["https://ghcr.io"]'
expect_fail "harness base tag rejected while builder disabled" \
  --set control-plane.factory.runtimeHarnessBase=registry.internal.example.com:5000/team/harness-base:latest
expect_fail "harness base malformed port rejected while builder disabled" \
  --set control-plane.factory.runtimeHarnessBase=registry.internal.example.com:0/team/harness-base@$HARNESS_BASE_DIGEST
expect_fail "harness base placeholder rejected while builder disabled" \
  --set control-plane.factory.runtimeHarnessBase=registry.internal.example.com:5000/team/harness-base@sha256:0000000000000000000000000000000000000000000000000000000000000000
expect_fail "runtime pull secret invalid name" \
  --set control-plane.runtimeRegistries.pullSecrets[0]=Bad_Secret
expect_fail "images pull secret invalid name" \
  --set images.pullSecrets[0]=Bad_Secret
expect_fail "runtime allow-list rejects hostless path entry" \
  --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["ghcr.io/other"]'
expect_fail "runtime allow-list rejects prefix boundary acme-evil" \
  --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set control-plane.runtimeRegistries.defaultImagePrefix=acme \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["ghcr.io/acme-evil"]'
expect_fail "runtime allow-list rejects host prefix ghcr.io.evil" \
  --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set control-plane.runtimeRegistries.defaultImagePrefix=acme \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["ghcr.io.evil/acme"]'
expect_fail "runtime allow-list :port entry rejects host without port" \
  --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.example.com:5000 \
  --set control-plane.runtimeRegistries.defaultImagePrefix=team \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["registry.example.com/team"]'
expect_fail "runtime allow-list :port entry rejects another port" \
  --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.example.com:5000 \
  --set control-plane.runtimeRegistries.defaultImagePrefix=team \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["registry.example.com:50000/team"]'
expect_fail "runtime allow-list :port entry rejects other path" \
  --set control-plane.runtimeBuilder.enabled=true --set control-plane.runtimeBuilder.harnessBase="$HARNESS_BASE" \
  --set control-plane.runtimeRegistries.defaultRegistry=registry.example.com:5000 \
  --set control-plane.runtimeRegistries.defaultImagePrefix=team \
  --set-json 'control-plane.factory.allowedImageRegistries=[]' \
  --set-json 'control-plane.runtimeRegistries.allowedHosts=["registry.example.com:5000/other"]'

echo "chart-render-matrix: all checks passed"
