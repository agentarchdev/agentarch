#!/usr/bin/env bash
# Asserts the rendered Alloy log-shipper ClusterRole cannot read Secrets.
#
# The shipper only needs pods, pods/log and namespaces; a rule for secrets
# would let a compromised shipper read every credential in the cluster.
# This checks the rendered manifest, so a chart upgrade that quietly adds the
# permission fails `make observability-verify` instead of shipping.
#
# Usage: check-rbac.sh <rendered-manifests.yaml>
set -euo pipefail

rendered=${1:?usage: check-rbac.sh <rendered-manifests.yaml>}

python3 - "$rendered" <<'PY'
import re
import sys

docs = open(sys.argv[1]).read().split("\n---\n")
roles = [d for d in docs if re.search(r"^kind: ClusterRole$", d, re.M)]

def name_of(doc):
    match = re.search(r"^  name: (\S+)$", doc, re.M)
    return match.group(1) if match else "<unnamed>"

alloy = [d for d in roles if name_of(d).endswith("-alloy")]
if len(alloy) != 1:
    sys.exit(f"expected exactly one Alloy ClusterRole, found {len(alloy)}")

role = alloy[0]
if "secrets" in role:
    sys.exit(f"ClusterRole {name_of(role)} grants secrets access")
if "pods/log" in role:
    sys.exit(f"ClusterRole {name_of(role)} grants pods/log access")

for resource in ("pods", "namespaces"):
    if not re.search(rf"^\s+- {re.escape(resource)}$", role, re.M):
        sys.exit(f"ClusterRole {name_of(role)} lost its {resource} rule")

print(f"PASS {name_of(role)} has no secrets or pods/log rule")
PY
