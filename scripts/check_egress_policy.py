#!/usr/bin/env python3
"""Check the run pod's egress NetworkPolicy.

A run that holds a repository write token must not reach arbitrary cluster or
internet destinations. This script reads the rendered chart, finds the
NetworkPolicy, and asserts the shape the coding bundle depends on: no inbound
traffic, DNS, the platform's gateway and Collector, and public HTTPS only with
the private ranges excluded. It is deliberately strict; a rule that admits
every destination or every port fails the check.

Usage: helm template agentarch deploy --set networkPolicy.enabled=true \
         | python3 scripts/check_egress_policy.py
"""

from __future__ import annotations

import sys

import yaml


def fail(message: str) -> None:
    print(f"check_egress_policy: FAIL: {message}", file=sys.stderr)
    raise SystemExit(1)


def policies(documents):
    for document in documents:
        if not isinstance(document, dict):
            continue
        if document.get("kind") == "NetworkPolicy":
            yield document


def main() -> int:
    documents = list(yaml.safe_load_all(sys.stdin))
    found = list(policies(documents))
    if len(found) != 1:
        fail(f"expected exactly one NetworkPolicy, found {len(found)}")
    policy = found[0]
    spec = policy.get("spec", {})

    selector = spec.get("podSelector", {}).get("matchLabels", {})
    if selector.get("app.kubernetes.io/name") != "agentarch-run":
        fail(f"podSelector must select app.kubernetes.io/name=agentarch-run, got {selector!r}")

    types = spec.get("policyTypes", [])
    for needed in ("Ingress", "Egress"):
        if needed not in types:
            fail(f"policyTypes must include {needed}, got {types!r}")

    if spec.get("ingress") != []:
        fail("ingress must be an empty list (deny all inbound)")

    rules = spec.get("egress", [])
    if not rules:
        fail("egress must contain the allow-list rules")

    dns = False
    internal = set()
    https = False
    for index, rule in enumerate(rules):
        ports = rule.get("ports") or []
        if not ports:
            fail(f"egress rule {index} has no ports: it would admit every port")
        if not rule.get("to"):
            fail(f"egress rule {index} has no destination: it would admit every host")
        for port in ports:
            number = port.get("port")
            if number == 53 and port.get("protocol") == "UDP":
                dns = True
            if number in (4000, 4317, 4318):
                internal.add(number)
            if number == 443:
                block = rule["to"][0].get("ipBlock", {})
                if block.get("cidr") != "0.0.0.0/0":
                    fail(f"https rule must target 0.0.0.0/0, got {block.get('cidr')!r}")
                excepted = set(block.get("except", []))
                required = {"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"}
                if not required <= excepted:
                    fail(f"https rule must exclude the private ranges, missing {required - excepted}")
                https = True

    if not dns:
        fail("no DNS egress rule on UDP/53")
    if internal != {4000, 4317, 4318}:
        fail(f"internal egress must admit the gateway and Collector ports, got {sorted(internal)}")
    if not https:
        fail("no public HTTPS egress rule on 443")

    print("check_egress_policy: ok (deny inbound, DNS, gateway, collector, public HTTPS)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
