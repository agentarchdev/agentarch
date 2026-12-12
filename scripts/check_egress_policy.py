#!/usr/bin/env python3
"""Check the run pod's effective egress boundary.

The platform promises a coding run reaches only the model gateway, the OTel
Collector, DNS and GitHub. Two objects make that true: a NetworkPolicy that
admits only the gateway, the Collector, DNS and the egress proxy, and a proxy
whose allow-list names GitHub (and the Go module proxy the harness needs). A
third setting keeps the sandbox controller from adding its own permissive
policy: the SandboxTemplate must be `networkPolicyManagement: Unmanaged`.

The chart check is deliberate and strict. A rule that admits every destination,
every port, or any public address from a run pod fails. It also asserts the
template opt-out, because the controller's `Managed` policy selects the same
pods and NetworkPolicy is additive.

Usage:
  helm template agentarch deploy | python3 scripts/check_egress_policy.py
  python3 scripts/check_egress_policy.py --live

`--live` reads the installed objects through kubectl and asserts the effective
state, including that the controller's `agent-run-network-policy` is gone.
"""

from __future__ import annotations

import argparse
import subprocess
import sys

import yaml

RUN_SELECTOR = {"app.kubernetes.io/name": "agentarch-run"}
PROXY_SELECTOR = {"app.kubernetes.io/name": "agentarch-egress-proxy"}
REQUIRED_HOSTS = {
    "github.com",
    "api.github.com",
    "codeload.github.com",
    "objects.githubusercontent.com",
}
PRIVATE_EXCEPT = {
    "10.0.0.0/8",
    "172.16.0.0/12",
    "192.168.0.0/16",
    "169.254.0.0/16",
    "127.0.0.0/8",
    "100.64.0.0/10",
}


def fail(message: str) -> None:
    print(f"check_egress_policy: FAIL: {message}", file=sys.stderr)
    raise SystemExit(1)


def documents_from_stdin():
    return [document for document in yaml.safe_load_all(sys.stdin) if isinstance(document, dict)]


def kubectl_get(kind: str, name: str | None, namespace: str) -> dict:
    command = ["kubectl", "get", kind]
    if name:
        command.append(name)
    command += ["-n", namespace, "-o", "yaml"]
    try:
        output = subprocess.run(command, check=True, capture_output=True, text=True).stdout
    except FileNotFoundError:
        fail("kubectl is not on PATH; --live needs a cluster")
    except subprocess.CalledProcessError as error:
        fail(f"{' '.join(command)} failed: {error.stderr.strip()}")
    return yaml.safe_load(output)


def documents_from_cluster(namespace: str) -> list[dict]:
    documents = [
        kubectl_get("sandboxtemplate", None, namespace),
        kubectl_get("networkpolicy", None, namespace),
        kubectl_get("configmap", None, namespace),
        kubectl_get("deployment", None, namespace),
        kubectl_get("service", None, namespace),
    ]
    expanded: list[dict] = []
    for document in documents:
        if document.get("kind") == "List":
            expanded.extend(item for item in document.get("items", []) if isinstance(item, dict))
        else:
            expanded.append(document)
    return expanded


def named(documents, kind: str, name: str) -> dict:
    for document in documents:
        if document.get("kind") == kind and document.get("metadata", {}).get("name") == name:
            return document
    fail(f"expected {kind} {name}; it is missing")


def policy_types(spec: dict) -> set[str]:
    return set(spec.get("policyTypes") or [])


def namespace_rule(rule: dict, namespace: str) -> bool:
    for peer in rule.get("to") or []:
        selector = peer.get("namespaceSelector") or {}
        if (selector.get("matchLabels") or {}).get("kubernetes.io/metadata.name") == namespace:
            return True
    return False


def pod_rule(rule: dict, labels: dict) -> bool:
    for peer in rule.get("to") or []:
        if ((peer.get("podSelector") or {}).get("matchLabels") or {}) == labels:
            return True
    return False


def rule_ports(rule: dict) -> set[tuple[str, int]]:
    ports = set()
    for port in rule.get("ports") or []:
        protocol = port.get("protocol") or "TCP"
        ports.add((protocol, port.get("port")))
    return ports


def check_run_policy(policy: dict) -> None:
    spec = policy.get("spec", {})
    name = policy.get("metadata", {}).get("name")

    selector = (spec.get("podSelector") or {}).get("matchLabels") or {}
    if selector != RUN_SELECTOR:
        fail(f"run policy {name} podSelector must select exactly {RUN_SELECTOR}, got {selector!r}")

    types = policy_types(spec)
    for needed in ("Ingress", "Egress"):
        if needed not in types:
            fail(f"run policy {name} policyTypes must include {needed}, got {sorted(types)}")
    # The API server omits an empty list on read; absent and [] are the same
    # deny-all ingress posture when Ingress is in policyTypes.
    if spec.get("ingress") not in (None, []):
        fail(f"run policy {name} ingress must be empty (deny all inbound), got {spec.get('ingress')!r}")

    rules = spec.get("egress") or []
    if len(rules) != 4:
        fail(f"run policy {name} must have exactly four egress rules (DNS, gateway, Collector, proxy), got {len(rules)}")
    for index, rule in enumerate(rules):
        if not rule.get("to"):
            fail(f"run policy {name} rule {index} has no destination: it would admit every host")
        if not rule.get("ports"):
            fail(f"run policy {name} rule {index} has no ports: it would admit every port")
        for peer in rule["to"]:
            if "ipBlock" in peer:
                fail(
                    f"run policy {name} rule {index} names an ipBlock {peer['ipBlock']!r}: "
                    "a run pod must reach the proxy, not a public address"
                )

    if not any(namespace_rule(rule, "kube-system") and rule_ports(rule) == {("UDP", 53), ("TCP", 53)} for rule in rules):
        fail(f"run policy {name} has no DNS rule (kube-system, UDP and TCP 53)")
    if not any(namespace_rule(rule, "agentgateway-system") and rule_ports(rule) == {("TCP", 80)} for rule in rules):
        fail(f"run policy {name} has no model-gateway rule (agentgateway-system, TCP 80)")
    if not any(namespace_rule(rule, "control-plane") and rule_ports(rule) == {("TCP", 4317), ("TCP", 4318)} for rule in rules):
        fail(f"run policy {name} has no Collector rule (control-plane, TCP 4317/4318)")
    if not any(pod_rule(rule, PROXY_SELECTOR) and rule_ports(rule) == {("TCP", 8080)} for rule in rules):
        fail(f"run policy {name} has no egress-proxy rule (agentarch-egress-proxy, TCP 8080)")


def check_proxy_policy(policy: dict) -> None:
    spec = policy.get("spec", {})
    name = policy.get("metadata", {}).get("name")
    selector = (spec.get("podSelector") or {}).get("matchLabels") or {}
    if selector != PROXY_SELECTOR:
        fail(f"proxy policy {name} podSelector must select exactly {PROXY_SELECTOR}, got {selector!r}")

    types = policy_types(spec)
    for needed in ("Ingress", "Egress"):
        if needed not in types:
            fail(f"proxy policy {name} policyTypes must include {needed}, got {sorted(types)}")

    ingress = spec.get("ingress") or []
    if len(ingress) != 1:
        fail(f"proxy policy {name} must have exactly one ingress rule (the run pods), got {len(ingress)}")
    peer = (ingress[0].get("from") or [{}])[0].get("podSelector", {}).get("matchLabels") or {}
    if peer != RUN_SELECTOR:
        fail(f"proxy policy {name} ingress must allow only run pods, got {peer!r}")
    if rule_ports(ingress[0]) != {("TCP", 8080)}:
        fail(f"proxy policy {name} ingress must allow only TCP 8080, got {sorted(rule_ports(ingress[0]))}")

    rules = spec.get("egress") or []
    if len(rules) != 2:
        fail(f"proxy policy {name} must have exactly two egress rules (DNS and the internet), got {len(rules)}")
    if not any(namespace_rule(rule, "kube-system") and {("UDP", 53), ("TCP", 53)} <= rule_ports(rule) for rule in rules):
        fail(f"proxy policy {name} has no DNS rule")

    internet = [rule for rule in rules if any("ipBlock" in peer for peer in rule.get("to") or [])]
    if len(internet) != 1:
        fail(f"proxy policy {name} must have exactly one public egress rule, got {len(internet)}")
    rule = internet[0]
    if len(rule.get("to") or []) != 1:
        fail(f"proxy policy {name} public rule must name exactly one ipBlock")
    block = rule["to"][0]["ipBlock"]
    if block.get("cidr") != "0.0.0.0/0":
        fail(f"proxy policy {name} public rule must target 0.0.0.0/0, got {block.get('cidr')!r}")
    excepted = set(block.get("except") or [])
    if not PRIVATE_EXCEPT <= excepted:
        fail(f"proxy policy {name} public rule must exclude {sorted(PRIVATE_EXCEPT - excepted)}")
    if rule_ports(rule) != {("TCP", 80), ("TCP", 443)}:
        fail(f"proxy policy {name} public rule must allow only TCP 80 and 443, got {sorted(rule_ports(rule))}")


def check_template(documents, template: str) -> None:
    resource = named(documents, "SandboxTemplate", template)
    management = resource.get("spec", {}).get("networkPolicyManagement")
    if management != "Unmanaged":
        fail(
            f"SandboxTemplate {template} networkPolicyManagement is {management!r}; it must be "
            "'Unmanaged' or the controller adds agent-run-network-policy, which admits every public address"
        )
    check_runner_proxy(documents, template)


def check_runner_proxy(documents, template: str) -> None:
    """The runner must not proxy its in-cluster calls.

    The pod carries HTTP_PROXY so its external egress is filtered, but busybox
    wget reads that variable and ignores NO_PROXY. A bare call to the gateway
    or the Collector therefore goes to the egress proxy, which refuses a host
    it does not allow-list: the model call dies with a 403 and the telemetry
    export fails silently.
    """
    resource = named(documents, "SandboxTemplate", template)
    containers = resource.get("spec", {}).get("podTemplate", {}).get("spec", {}).get("containers") or []
    script = "\n".join("".join(container.get("command") or []) for container in containers)
    if not script.strip():
        fail(f"SandboxTemplate {template} has no container command to inspect")

    for endpoint in ("${OPENAI_BASE_URL}/chat/completions", "${OTEL_EXPORTER_OTLP_ENDPOINT}/v1/traces"):
        if endpoint not in script:
            fail(
                f"the runner no longer calls {endpoint}; this check asserts how that call reaches "
                "the cluster, so update it together with the runner"
            )
    # "wget -q -O -" is not a substring of "wget -q -Y off -O -", so this catches
    # a call that was added back without the switch.
    if "wget -q -O -" in script:
        fail(
            "a runner wget call carries no -Y off: busybox wget ignores NO_PROXY, so an in-cluster "
            "call goes to the egress proxy, which refuses a host it does not allow-list"
        )
    direct = script.count("wget -q -Y off -O -")
    if direct < 2:
        fail(
            f"the runner has {direct} wget call(s) with -Y off; the gateway call and the OTLP export "
            "both name cluster endpoints and both need it"
        )


def check_proxy_objects(documents, release: str) -> None:
    configmap = named(documents, "ConfigMap", f"{release}-egress-proxy")
    hosts = {
        line.strip()
        for line in (configmap.get("data", {}).get("hosts.txt") or "").splitlines()
        if line.strip() and not line.strip().startswith("#")
    }
    missing = REQUIRED_HOSTS - hosts
    if missing:
        fail(f"the proxy allow-list is missing {sorted(missing)}")
    for host in hosts:
        if "*" in host or "/" in host or ":" in host or " " in host:
            fail(f"the proxy allow-list entry {host!r} is not a bare hostname")
    if len(hosts) > 32:
        fail(f"the proxy allow-list has {len(hosts)} hosts; that is too broad to be an allow-list")

    deployment = named(documents, "Deployment", f"{release}-egress-proxy")
    containers = deployment.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or []
    if len(containers) != 1:
        fail(f"proxy Deployment {release}-egress-proxy must have one container, got {len(containers)}")
    image = containers[0].get("image", "")
    prefix = "ghcr.io/agentarchdev/agentarch/egress-proxy@sha256:"
    digest = image[len(prefix):] if image.startswith(prefix) else ""
    if len(digest) != 64 or any(character not in "0123456789abcdef" for character in digest):
        fail(f"proxy image must be pinned to a full digest, got {image!r}")
    env = {entry.get("name"): entry.get("value") for entry in containers[0].get("env") or []}
    if env.get("EGRESS_PROXY_HOSTS_FILE") != "/etc/egress-proxy/hosts.txt":
        fail("the proxy Deployment must point at the mounted allow-list file")

    named(documents, "Service", f"{release}-egress-proxy")


def check_control_plane(documents, release: str) -> None:
    for document in documents:
        if document.get("kind") != "ConfigMap":
            continue
        name = document.get("metadata", {}).get("name")
        if not name or name.endswith("-egress-proxy"):
            continue
        data = document.get("data") or {}
        if "EGRESS_PROXY_URL" in data:
            if not data["EGRESS_PROXY_URL"]:
                fail(f"ConfigMap {name} leaves EGRESS_PROXY_URL empty while the egress proxy is enabled")
            if ".svc" not in (data.get("EGRESS_NO_PROXY") or ""):
                fail(f"ConfigMap {name} EGRESS_NO_PROXY must cover in-cluster names")


def check_live(namespace: str, release: str, template: str) -> int:
    documents = documents_from_cluster(namespace)
    policies = [document for document in documents if document.get("kind") == "NetworkPolicy"]
    for policy in policies:
        selector = (policy.get("spec", {}).get("podSelector") or {}).get("matchLabels") or {}
        name = policy.get("metadata", {}).get("name")
        if selector == RUN_SELECTOR and name == f"{template}-network-policy":
            fail(
                f"the controller-owned permissive policy {namespace}/{name} still exists; "
                "set networkPolicyManagement=Unmanaged and let the controller delete it"
            )
        # The controller's own policy selects the template hash label, not the
        # run label. Catch it by shape too: no policy that names a sandbox
        # template may admit a public address.
        if (name and name.endswith("-network-policy")) or any(
            key.startswith("agents.x-k8s.io/") for key in selector
        ):
            for rule in policy.get("spec", {}).get("egress") or []:
                for peer in rule.get("to") or []:
                    block = peer.get("ipBlock") or {}
                    if block.get("cidr") in ("0.0.0.0/0", "::/0"):
                        fail(
                            f"policy {namespace}/{name} admits a public range "
                            f"({block.get('cidr')}); the controller is still managing the template"
                        )
    selecting = [
        policy
        for policy in policies
        if set(((policy.get("spec", {}).get("podSelector") or {}).get("matchLabels") or {}).items()) == set(RUN_SELECTOR.items())
    ]
    if len(selecting) != 1:
        fail(f"expected exactly one policy selecting run pods in {namespace}, found {[p['metadata']['name'] for p in selecting]}")
    check_run_policy(selecting[0])
    check_proxy_policy(named(documents, "NetworkPolicy", f"{release}-egress-proxy"))
    check_template(documents, template)
    check_proxy_objects(documents, release)
    check_control_plane(documents, release)
    print("check_egress_policy: ok (live: one narrowed run policy, managed policy gone, proxy allow-list pinned)")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--live", action="store_true", help="read the installed objects through kubectl")
    parser.add_argument("--namespace", default="control-plane", help="namespace holding the run objects")
    parser.add_argument("--release", default="agentarch", help="Helm release name")
    parser.add_argument("--template", default="agent-run", help="SandboxTemplate name")
    args = parser.parse_args()

    if args.live:
        return check_live(args.namespace, args.release, args.template)

    documents = documents_from_stdin()
    policies = [document for document in documents if document.get("kind") == "NetworkPolicy"]
    names = sorted(document.get("metadata", {}).get("name") for document in policies)
    expected = sorted([f"{args.release}-agent-run", f"{args.release}-egress-proxy"])
    if names != expected:
        fail(f"expected exactly the run policy and the proxy policy ({expected}), found {names}")
    check_run_policy(named(documents, "NetworkPolicy", f"{args.release}-agent-run"))
    check_proxy_policy(named(documents, "NetworkPolicy", f"{args.release}-egress-proxy"))
    check_template(documents, args.template)
    check_proxy_objects(documents, args.release)
    check_control_plane(documents, args.release)
    print(
        "check_egress_policy: ok (run pod reaches only DNS, gateway, Collector and the proxy; "
        "proxy allow-list pinned; template Unmanaged)"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
