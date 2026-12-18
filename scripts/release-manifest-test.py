#!/usr/bin/env python3
"""Fixture tests for scripts/release-manifest.py (cluster-free, network-free)."""

from __future__ import annotations

import json
import pathlib
import shutil
import subprocess
import sys
import tempfile

REPO = pathlib.Path(__file__).resolve().parent.parent
SCRIPT = REPO / "scripts" / "release-manifest.py"
FILES = [
    "deploy/release-manifest.json",
    "deploy/Chart.yaml",
    "deploy/values.yaml",
    "deploy/values-local.yaml",
    "deploy/values-production.example.yaml",
    "runtimes/harness-base.yaml",
    "runtimes/recipes/go-helm.yaml",
    "README.md",
    "deploy/README.md",
    "docs/install-checklist.md",
    "docs/coding-harness.md",
    "docs/runtimes.md",
    "docs/secrets.md",
    "docs/team-config.md",
    "docs/upgrade.md",
]


def run_check(root: pathlib.Path, manifest: pathlib.Path | None = None):
    cmd = [sys.executable, str(SCRIPT), "check", "--root", str(root)]
    if manifest is not None:
        cmd += ["--manifest", str(manifest)]
    return subprocess.run(cmd, text=True, capture_output=True)


def make_fixture(tmp: pathlib.Path) -> pathlib.Path:
    for rel in FILES:
        target = tmp / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(REPO / rel, target)
    return tmp


def replace_once(path: pathlib.Path, old: str, new: str) -> None:
    text = path.read_text()
    assert old in text, f"{path} does not contain {old!r}"
    path.write_text(text.replace(old, new, 1))


def main() -> int:
    failures: list[str] = []

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))

        result = run_check(root)
        if result.returncode != 0:
            failures.append(f"baseline fixture should pass: {result.stderr.strip()}")

        # Independent component versions are valid as long as each entry
        # agrees with its own values/doc pin; the chart version is not a
        # shared release version.
        result = subprocess.run(
            [
                sys.executable,
                str(SCRIPT),
                "update",
                "--manifest",
                str(root / "deploy/release-manifest.json"),
                "--key",
                "control-plane",
                "--version",
                "0.2.9",
                "--digest",
                "sha256:" + "a" * 64,
                "--out",
                str(root / "updated-manifest.json"),
            ],
            text=True,
            capture_output=True,
        )
        if result.returncode != 0:
            failures.append(f"independent component update failed: {result.stderr.strip()}")
        else:
            updated = json.loads((root / "updated-manifest.json").read_text())
            original = json.loads((REPO / "deploy/release-manifest.json").read_text())
            if updated["components"]["control-plane"]["version"] != "0.2.9":
                failures.append("control-plane update did not change its version")
            if updated["components"]["control-plane"]["digest"] != "sha256:" + "a" * 64:
                failures.append("control-plane update did not change its digest")
            if updated["components"]["factoryctl"] != original["components"]["factoryctl"]:
                failures.append("control-plane update changed factoryctl")
            if updated["chart"]["version"] != original["chart"]["version"]:
                failures.append("component update changed the chart version")

            stale = run_check(root, root / "updated-manifest.json")
            if stale.returncode == 0 or "values-production control-plane.image.digest" not in stale.stderr:
                failures.append(f"updated manifest should fail values drift check: {stale.stderr.strip()}")

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))
        manifest = root / "deploy/release-manifest.json"
        doc = json.loads(manifest.read_text())
        doc["chart"]["version"] = "9.9.9"
        manifest.write_text(json.dumps(doc))
        result = run_check(root)
        if result.returncode == 0 or "deploy/Chart.yaml version" not in result.stderr:
            failures.append(f"stale manifest version should fail: {result.stderr.strip()}")

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))
        manifest = root / "deploy/release-manifest.json"
        doc = json.loads(manifest.read_text())
        doc["components"]["factoryctl"]["digest"] = "sha256:xyz"
        manifest.write_text(json.dumps(doc))
        result = run_check(root)
        if result.returncode == 0 or "not a sha256 digest" not in result.stderr:
            failures.append(f"bad digest should fail: {result.stderr.strip()}")

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))
        original = json.loads((root / "deploy/release-manifest.json").read_text())
        readme = root / "README.md"
        readme.write_text(readme.read_text().replace(original["chart"]["reference"], "oci://example.invalid/chart"))
        result = run_check(root)
        if result.returncode == 0 or "README.md is missing the manifest pin chart.reference" not in result.stderr:
            failures.append(f"missing doc pin should fail: {result.stderr.strip()}")

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))
        original = json.loads((root / "deploy/release-manifest.json").read_text())
        readme = root / "README.md"
        readme.write_text(
            readme.read_text()
            + f"\nstale: {original['components']['factoryctl']['repository']}@sha256:{'0123456789abcdef' * 4}\n"
        )
        result = run_check(root)
        if result.returncode == 0 or "stale manifest pin" not in result.stderr:
            failures.append(f"stale duplicate pin should fail: {result.stderr.strip()}")

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))
        original = json.loads((root / "deploy/release-manifest.json").read_text())
        local = root / "deploy/values-local.yaml"
        local.write_text(
            local.read_text().replace(
                original["components"]["factoryctl"]["digest"], "sha256:" + "c" * 64, 1
            )
        )
        result = run_check(root)
        if result.returncode == 0 or "values-local database.migrate.image.digest" not in result.stderr:
            failures.append(f"stale local migration pin should fail: {result.stderr.strip()}")

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))
        manifest = json.loads((root / "deploy/release-manifest.json").read_text())
        local = root / "deploy/values-local.yaml"
        local.write_text(
            local.read_text().replace(
                manifest["baseImages"]["postgres"]["digest"], "sha256:" + "d" * 64
            )
        )
        result = run_check(root)
        if (
            result.returncode == 0
            or "values-local litellm.gateway.extraInitContainers must wait on the pinned postgres image"
            not in result.stderr
        ):
            failures.append(f"local migration wait image drift should fail: {result.stderr.strip()}")

    with tempfile.TemporaryDirectory() as raw:
        root = make_fixture(pathlib.Path(raw))
        manifest = root / "deploy/release-manifest.json"
        result = subprocess.run(
            [
                sys.executable,
                str(SCRIPT),
                "update",
                "--manifest",
                str(manifest),
                "--key",
                "factoryctl",
                "--version",
                "0.5.0",
                "--digest",
                "not-a-digest",
            ],
            text=True,
            capture_output=True,
        )
        if result.returncode == 0:
            failures.append("update accepted a malformed digest")

    if failures:
        for failure in failures:
            print(f"release-manifest-test: FAIL: {failure}", file=sys.stderr)
        return 1
    print("release-manifest-test: ok: baseline, independent version bump, stale manifest, bad digest, missing doc pin, stale duplicate pin, stale local pin, local migration wait image drift")
    return 0


if __name__ == "__main__":
    sys.exit(main())
