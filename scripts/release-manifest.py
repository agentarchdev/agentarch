#!/usr/bin/env python3
"""Release manifest generator, updater and drift checker.

deploy/release-manifest.json is the single source of truth for published
platform artifact pins and duplicated base-image pins. `check` is
cluster-free and network-free: it validates the manifest shape and digests,
then checks the chart, values files, harness-base pin and required docs
against it. `update` applies an explicit release digest (for example the
digest emitted by a publish workflow) to one manifest entry; it never contacts
a registry. `get` prints one manifest value for shell checks such as the chart
render matrix.

Usage:
  python3 scripts/release-manifest.py check
  python3 scripts/release-manifest.py check --root .
  python3 scripts/release-manifest.py get --path components.factoryctl.reference
  python3 scripts/release-manifest.py update --key control-plane \
      --version 0.2.1 --digest sha256:... --run-id 123 --commit abcdef0 \
      --workflow control-plane-image.yml --out dist/release-manifest.json
"""

from __future__ import annotations

import argparse
import copy
import json
import pathlib
import re
import sys

DIGEST_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
OWNED_PIN_RE = re.compile(
    r"(?P<repository>"
    r"oci://ghcr\.io/agentarchdev/charts/agentarch"
    r"|ghcr\.io/agentarchdev/agentarch/(?:control-plane|factoryctl|egress-proxy|harness-base)"
    r")@(?P<digest>sha256:[0-9a-f]{64})"
)
PLACEHOLDER_DIGESTS = {"sha256:" + char * 64 for char in "0123456789abcdef"}
SCAN_ROOTS = (
    "README.md",
    "Makefile",
    "deploy",
    "docs",
    "internal",
    "cmd",
    "runtimes",
    "scripts",
    "factory",
    "examples",
    ".github/workflows",
)
SCAN_SKIP_DIRS = {"deploy/charts"}
DEFAULT_MANIFEST = "deploy/release-manifest.json"

KEY_PATHS = {
    "chart": ("chart",),
    "control-plane": ("components", "control-plane"),
    "factoryctl": ("components", "factoryctl"),
    "egress-proxy": ("components", "egress-proxy"),
    "harness-base": ("components", "harness-base"),
    "busybox": ("baseImages", "busybox"),
    "cloudflared": ("baseImages", "cloudflared"),
    "agent-sandbox": ("baseImages", "agent-sandbox"),
    "git-sync": ("baseImages", "git-sync"),
    "postgres": ("baseImages", "postgres"),
}

REQUIRED_COMPONENTS = ("control-plane", "factoryctl", "egress-proxy", "harness-base")
REQUIRED_BASE_IMAGES = ("busybox", "cloudflared", "agent-sandbox", "git-sync", "postgres")

# Required documentation pins. Each path must contain every manifest value its
# list names. Keep this list intentional: a doc that names a release artifact
# must be updated with the manifest, not drift silently.
DOC_PINS = {
    "README.md": [
        "chart.reference",
        "chart.version",
        "components.control-plane.reference",
        "components.factoryctl.reference",
    ],
    "deploy/README.md": [
        "chart.reference",
        "chart.version",
        "components.control-plane.reference",
        "components.factoryctl.reference",
        "components.egress-proxy.reference",
        "components.harness-base.reference",
        "baseImages.busybox.reference",
        "baseImages.cloudflared.reference",
        "baseImages.agent-sandbox.reference",
        "baseImages.git-sync.reference",
    ],
    "docs/install-checklist.md": [
        "chart.reference",
        "chart.version",
    ],
    "docs/coding-harness.md": [
        "components.harness-base.reference",
    ],
    "docs/runtimes.md": [
        "components.harness-base.digest",
    ],
    "docs/secrets.md": [
        "components.factoryctl.reference",
    ],
    "docs/team-config.md": [
        "components.factoryctl.reference",
        "baseImages.busybox.reference",
    ],
    "docs/upgrade.md": [
        "components.factoryctl.reference",
    ],
}


class ManifestError(Exception):
    pass


def digest_path(doc: dict, path: str):
    current = doc
    for part in path.split("."):
        if not isinstance(current, dict) or part not in current:
            raise ManifestError(f"missing manifest path {path!r}")
        current = current[part]
    return current


def set_path(doc: dict, path: str, value) -> None:
    parts = path.split(".")
    current = doc
    for part in parts[:-1]:
        current = current[part]
    current[parts[-1]] = value


def validate_manifest(manifest: dict) -> list[str]:
    errors: list[str] = []
    if not isinstance(manifest, dict):
        return ["manifest must be a JSON object"]
    if manifest.get("schemaVersion") != 1:
        errors.append("schemaVersion must be 1")

    def check_entry(name: str, entry, require_source: bool = False) -> None:
        if not isinstance(entry, dict):
            errors.append(f"{name} must be an object")
            return
        for key in ("repository", "digest", "reference"):
            if not isinstance(entry.get(key), str) or not entry[key]:
                errors.append(f"{name}.{key} must be a non-empty string")
        digest = entry.get("digest")
        if isinstance(digest, str) and not DIGEST_RE.match(digest):
            errors.append(f"{name}.digest is not a sha256 digest: {digest!r}")
        repository = entry.get("repository")
        reference = entry.get("reference")
        if isinstance(repository, str) and isinstance(digest, str) and isinstance(reference, str):
            expected = f"{repository}@{digest}"
            if reference != expected:
                errors.append(f"{name}.reference must be {expected!r}, got {reference!r}")
        if "version" in entry and not isinstance(entry["version"], str):
            errors.append(f"{name}.version must be a string")
        if "tag" in entry and not isinstance(entry["tag"], str):
            errors.append(f"{name}.tag must be a string")
        source = entry.get("source")
        if require_source and not isinstance(source, dict):
            errors.append(f"{name}.source must be an object with workflow, runId and commit")
        if source is not None:
            if not isinstance(source, dict):
                errors.append(f"{name}.source must be an object")
            else:
                if not isinstance(source.get("workflow"), str) or not source["workflow"]:
                    errors.append(f"{name}.source.workflow must be a non-empty string")
                run_id = source.get("runId")
                if not isinstance(run_id, int) or isinstance(run_id, bool) or run_id <= 0:
                    errors.append(f"{name}.source.runId must be a positive integer")
                if not isinstance(source.get("commit"), str) or not source["commit"]:
                    errors.append(f"{name}.source.commit must be a non-empty string")

    chart = manifest.get("chart")
    check_entry("chart", chart, require_source=True)
    if isinstance(chart, dict):
        for key in ("name", "version", "tag"):
            if not isinstance(chart.get(key), str) or not chart[key]:
                errors.append(f"chart.{key} must be a non-empty string")
    components = manifest.get("components")
    if not isinstance(components, dict):
        errors.append("components must be an object")
    else:
        for name in REQUIRED_COMPONENTS:
            if name not in components:
                errors.append(f"components.{name} is required")
            else:
                check_entry(f"components.{name}", components[name], require_source=True)
        for name in components:
            if name not in REQUIRED_COMPONENTS:
                errors.append(f"components.{name} is not a known component")
    base_images = manifest.get("baseImages")
    if not isinstance(base_images, dict):
        errors.append("baseImages must be an object")
    else:
        for name in REQUIRED_BASE_IMAGES:
            if name not in base_images:
                errors.append(f"baseImages.{name} is required")
            else:
                check_entry(f"baseImages.{name}", base_images[name])
        for name in base_images:
            if name not in REQUIRED_BASE_IMAGES:
                errors.append(f"baseImages.{name} is not a known base image")
    return errors


def load_yaml(root: pathlib.Path, rel: str, errors: list[str]):
    try:
        import yaml
    except ImportError as exc:  # pragma: no cover - environment guard
        raise ManifestError("PyYAML is required for check") from exc
    path = root / rel
    try:
        return yaml.safe_load(path.read_text())
    except OSError as exc:
        errors.append(f"{rel}: cannot read file: {exc}")
    except Exception as exc:  # yaml.YAMLError
        errors.append(f"{rel}: invalid YAML: {exc}")
    return None


def expect(errors: list[str], label: str, actual, wanted) -> None:
    if actual != wanted:
        errors.append(f"{label} is {actual!r}, manifest expects {wanted!r}")


def check_repo(root: pathlib.Path, manifest: dict) -> list[str]:
    errors = validate_manifest(manifest)
    if errors:
        return errors
    chart = manifest["chart"]
    components = manifest["components"]
    base_images = manifest["baseImages"]

    def check_image(errors: list[str], label: str, image, entry: dict, check_tag: bool = False) -> None:
        if not isinstance(image, dict):
            errors.append(f"{label} is missing")
            return
        expect(errors, f"{label}.repository", image.get("repository"), entry["repository"])
        expect(errors, f"{label}.digest", image.get("digest"), entry["digest"])
        if check_tag and entry.get("tag"):
            expect(errors, f"{label}.tag", str(image.get("tag")), entry["tag"])

    chart_yaml = load_yaml(root, "deploy/Chart.yaml", errors)
    if isinstance(chart_yaml, dict):
        expect(errors, "deploy/Chart.yaml version", str(chart_yaml.get("version")), chart["version"])

    prod = load_yaml(root, "deploy/values-production.example.yaml", errors)
    if isinstance(prod, dict):
        cp = prod.get("control-plane") or {}
        check_image(errors, "values-production control-plane.image", cp.get("image"), components["control-plane"])
        if components["control-plane"].get("version"):
            expect(errors, "values-production control-plane.image.tag", str((cp.get("image") or {}).get("tag")), components["control-plane"]["version"])
        migrate = ((prod.get("database") or {}).get("migrate") or {}).get("image")
        check_image(errors, "values-production database.migrate.image", migrate, components["factoryctl"])
        tunnel_image = (prod.get("tunnel") or {}).get("image")
        check_image(errors, "values-production tunnel.image", tunnel_image, base_images["cloudflared"], check_tag=True)
        sandbox = prod.get("sandbox") or {}
        check_image(errors, "values-production sandbox.image", sandbox.get("image"), base_images["busybox"], check_tag=True)
        check_image(errors, "values-production tests.image", (prod.get("tests") or {}).get("image"), base_images["busybox"], check_tag=True)
        init_image = str(sandbox.get("initImage") or "")
        if init_image != base_images["busybox"]["reference"]:
            errors.append(
                f"values-production sandbox.initImage is {init_image!r}, manifest expects {base_images['busybox']['reference']!r}"
            )
        check_image(errors, "values-production agent-sandbox.image", (prod.get("agent-sandbox") or {}).get("image"), base_images["agent-sandbox"], check_tag=True)

    values = load_yaml(root, "deploy/values.yaml", errors)
    if isinstance(values, dict):
        migrate = ((values.get("database") or {}).get("migrate") or {}).get("image")
        check_image(errors, "values database.migrate.image", migrate, components["factoryctl"])
        check_image(errors, "values egressProxy.image", (values.get("egressProxy") or {}).get("image"), components["egress-proxy"])
        check_image(errors, "values tunnel.image", (values.get("tunnel") or {}).get("image"), base_images["cloudflared"], check_tag=True)
        sandbox = values.get("sandbox") or {}
        check_image(errors, "values sandbox.image", sandbox.get("image"), base_images["busybox"], check_tag=True)
        check_image(errors, "values tests.image", (values.get("tests") or {}).get("image"), base_images["busybox"], check_tag=True)
        init_image = str(sandbox.get("initImage") or "")
        if init_image != base_images["busybox"]["reference"]:
            errors.append(
                f"values sandbox.initImage is {init_image!r}, manifest expects {base_images['busybox']['reference']!r}"
            )
        cp_factory = ((values.get("control-plane") or {}).get("factory") or {})
        check_image(errors, "values control-plane.factory.gitSync.image", (cp_factory.get("gitSync") or {}).get("image"), base_images["git-sync"], check_tag=True)
        check_image(errors, "values control-plane.factory.syncJob.image", (cp_factory.get("syncJob") or {}).get("image"), components["factoryctl"])
        check_image(errors, "values agent-sandbox.image", (values.get("agent-sandbox") or {}).get("image"), base_images["agent-sandbox"], check_tag=True)

    local = load_yaml(root, "deploy/values-local.yaml", errors)
    if isinstance(local, dict):
        migrate = ((local.get("database") or {}).get("migrate") or {}).get("image")
        check_image(errors, "values-local database.migrate.image", migrate, components["factoryctl"])
        local_pg = local.get("localPostgres") or {}
        check_image(errors, "values-local localPostgres.image", local_pg.get("image"), base_images["postgres"], check_tag=True)
        litellm = local.get("litellm") or {}
        if litellm.get("enabled") and not (litellm.get("monolith") or {}).get("enabled"):
            errors.append("values-local litellm.enabled requires monolith.enabled=true")
        init_containers = ((litellm.get("migrationJob") or {}).get("extraInitContainers") or [])
        if not any(base_images["postgres"]["digest"] in str(c.get("image", "")) for c in init_containers if isinstance(c, dict)):
            errors.append("values-local litellm.migrationJob.extraInitContainers must wait on the pinned postgres image")

    harness = load_yaml(root, "runtimes/harness-base.yaml", errors)
    if isinstance(harness, dict):
        expect(errors, "runtimes/harness-base.yaml repository", harness.get("repository"), components["harness-base"]["repository"])
        expect(errors, "runtimes/harness-base.yaml digest", harness.get("digest"), components["harness-base"]["digest"])
        expect(errors, "runtimes/harness-base.yaml version", str(harness.get("version")), components["harness-base"].get("version"))

    recipe = load_yaml(root, "runtimes/recipes/go-helm.yaml", errors)
    if isinstance(recipe, dict):
        expect(errors, "runtimes/recipes/go-helm.yaml base", recipe.get("base"), components["harness-base"]["reference"])

    for rel, paths in DOC_PINS.items():
        path = root / rel
        try:
            text = path.read_text()
        except OSError as exc:
            errors.append(f"{rel}: cannot read file: {exc}")
            continue
        for value_path in paths:
            try:
                wanted = str(digest_path({"chart": chart, "components": components, "baseImages": base_images}, value_path))
            except ManifestError as exc:
                errors.append(str(exc))
                continue
            if wanted not in text:
                errors.append(f"{rel} is missing the manifest pin {value_path} ({wanted})")

    owned = {
        chart["repository"]: chart["digest"],
        **{entry["repository"]: entry["digest"] for entry in components.values()},
    }
    for base in SCAN_ROOTS:
        target = root / base
        if not target.exists():
            continue
        paths = [target] if target.is_file() else sorted(p for p in target.rglob("*") if p.is_file())
        for path in paths:
            rel = path.relative_to(root).as_posix()
            if any(rel == skip or rel.startswith(skip + "/") for skip in SCAN_SKIP_DIRS):
                continue
            if rel == DEFAULT_MANIFEST:
                continue
            try:
                text = path.read_text()
            except (OSError, UnicodeDecodeError):
                continue
            for match in OWNED_PIN_RE.finditer(text):
                digest = match.group("digest")
                if digest in PLACEHOLDER_DIGESTS:
                    continue
                expected = owned.get(match.group("repository"))
                if expected is not None and digest != expected:
                    errors.append(
                        f"{rel} has stale manifest pin {match.group('repository')}@{digest}; manifest expects {expected}"
                    )

    return errors


def resolve_key(key: str) -> tuple[str, ...]:
    if key in KEY_PATHS:
        return KEY_PATHS[key]
    if key.startswith("components.") or key.startswith("baseImages.") or key == "chart":
        return tuple(key.split("."))
    raise ManifestError(f"unknown key {key!r}; expected one of {', '.join(sorted(KEY_PATHS))}")


def update_manifest(manifest: dict, args) -> dict:
    updated = copy.deepcopy(manifest)
    if args.key is None:
        raise ManifestError("update requires --key")
    path = resolve_key(args.key)
    target = updated
    for part in path[:-1]:
        if part not in target or not isinstance(target[part], dict):
            raise ManifestError(f"manifest has no object at {'.'.join(path[:-1])}")
        target = target[part]
    name = path[-1]
    if name not in target:
        raise ManifestError(f"manifest has no entry {name!r} at {'.'.join(path[:-1])}")
    entry = target[name]
    if not isinstance(entry, dict):
        raise ManifestError(f"manifest entry {'.'.join(path)} is not an object")
    if args.version is not None:
        if path[0] == "chart":
            entry["version"] = args.version
            entry["tag"] = args.version
        elif path[0] == "components":
            entry["version"] = args.version
        else:
            raise ManifestError("--version is not valid for base image entries; use --tag")
    if args.tag is not None:
        if path[0] == "baseImages":
            entry["tag"] = args.tag
        elif path[0] == "chart":
            entry["tag"] = args.tag
        else:
            raise ManifestError("--tag is only valid for chart and base image entries")
    if args.repository is not None:
        entry["repository"] = args.repository
    if args.digest is not None:
        if not DIGEST_RE.match(args.digest):
            raise ManifestError(f"--digest is not a sha256 digest: {args.digest!r}")
        entry["digest"] = args.digest
    source_keys = [args.workflow, args.run_id, args.commit]
    if any(value is not None for value in source_keys):
        if path[0] == "baseImages":
            raise ManifestError("source metadata is only valid for chart and component entries")
        source = entry.get("source")
        if not isinstance(source, dict):
            source = {}
        if args.workflow is not None:
            source["workflow"] = args.workflow
        if args.run_id is not None:
            source["runId"] = args.run_id
        if args.commit is not None:
            source["commit"] = args.commit
        entry["source"] = source
    if "repository" not in entry or "digest" not in entry:
        raise ManifestError("entry must have repository and digest after update")
    entry["reference"] = f"{entry['repository']}@{entry['digest']}"
    errors = validate_manifest(updated)
    if errors:
        raise ManifestError("; ".join(errors))
    return updated


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)

    get_p = sub.add_parser("get", help="print one manifest value")
    get_p.add_argument("--manifest", default=DEFAULT_MANIFEST)
    get_p.add_argument("--path", required=True)

    check_p = sub.add_parser("check", help="check the manifest against the repository (network-free)")
    check_p.add_argument("--manifest", default=None)
    check_p.add_argument("--root", default=".")

    update_p = sub.add_parser("update", help="apply an explicit release digest to one entry")
    update_p.add_argument("--manifest", default=DEFAULT_MANIFEST)
    update_p.add_argument("--key", required=True)
    update_p.add_argument("--version")
    update_p.add_argument("--tag")
    update_p.add_argument("--repository")
    update_p.add_argument("--digest")
    update_p.add_argument("--run-id", type=int)
    update_p.add_argument("--commit")
    update_p.add_argument("--workflow")
    update_p.add_argument("--out", help="write the updated manifest here (default: overwrite --manifest)")

    args = parser.parse_args(argv)
    try:
        if args.command == "get":
            manifest_path = pathlib.Path(args.manifest)
            manifest = json.loads(manifest_path.read_text())
            value = digest_path(manifest, args.path)

            if isinstance(value, (dict, list)):
                print(json.dumps(value, sort_keys=True))
            else:
                print(value)
            return 0
        if args.command == "update":
            manifest_path = pathlib.Path(args.manifest)
            manifest = json.loads(manifest_path.read_text())
            updated = update_manifest(manifest, args)
            out = pathlib.Path(args.out) if args.out else manifest_path
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_text(json.dumps(updated, indent=2) + "\n")
            print(f"updated {out} ({args.key})")
            return 0
        if args.command == "check":
            root = pathlib.Path(args.root)
            manifest_path = pathlib.Path(args.manifest) if args.manifest else root / DEFAULT_MANIFEST
            manifest = json.loads(manifest_path.read_text())
            errors = check_repo(root, manifest)
            if errors:
                for error in errors:
                    print(f"release-manifest: FAIL: {error}", file=sys.stderr)
                return 1
            print("release-manifest: ok: manifest, chart, values, harness pin and docs agree")
            return 0
    except (ManifestError, OSError, json.JSONDecodeError) as exc:
        print(f"release-manifest: FAIL: {exc}", file=sys.stderr)
        return 1
    return 2


if __name__ == "__main__":
    sys.exit(main())
