#!/usr/bin/env python3
"""Deterministic invariant checks for the control-plane OpenAPI contract.

This gate uses only the Python standard library and no network. It parses the
subset of YAML the contract uses, then asserts the properties that generated
clients depend on. Redocly still validates the full document in CI, but this
script is the blocking check.

Run from anywhere:  python3 scripts/check_openapi.py
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

CONTRACT = Path(__file__).resolve().parent.parent / "api" / "openapi" / "control-plane.yaml"

RUN_STATES = [
    "queued",
    "pending",
    "running",
    "waiting_for_approval",
    "succeeded",
    "failed",
    "canceled",
    "budget_exhausted",
]


class ParseError(Exception):
    """The contract used YAML this focused parser does not understand."""


class _Parser:
    """A small indentation-based parser for the YAML subset in this contract."""

    BLOCK_MARKERS = {"|", ">", "|-", ">-", "|+", ">+"}

    def __init__(self, text: str) -> None:
        self.lines = text.splitlines()
        self.pos = 0

    def parse(self):
        node = self._parse_node(0)
        if self._peek() is not None:
            raise ParseError(f"unexpected content at line {self.pos + 1}")
        return node

    def _peek(self):
        while self.pos < len(self.lines):
            raw = self.lines[self.pos]
            stripped = raw.strip()
            if not stripped or stripped.startswith("#"):
                self.pos += 1
                continue
            indent = len(raw) - len(raw.lstrip(" "))
            if "\t" in raw[:indent]:
                raise ParseError(f"tab indentation at line {self.pos + 1}")
            return indent, stripped
        return None

    def _parse_node(self, indent: int):
        peek = self._peek()
        if peek is None or peek[0] != indent:
            raise ParseError(f"expected indentation {indent} at line {self.pos + 1}")
        text = peek[1]
        if text == "-" or text.startswith("- "):
            return self._parse_sequence(indent)
        return self._parse_mapping(indent)

    def _parse_mapping(self, indent: int) -> dict:
        result = {}
        while True:
            peek = self._peek()
            if peek is None or peek[0] < indent:
                return result
            current, text = peek
            if current > indent:
                raise ParseError(f"unexpected indentation at line {self.pos + 1}")
            if text == "-" or text.startswith("- "):
                return result
            key, value = self._split_key(text)
            if key in result:
                raise ParseError(f"duplicate key {key!r} at line {self.pos + 1}")
            self.pos += 1
            result[key] = self._parse_value(value, indent)
        return result

    def _parse_sequence(self, indent: int) -> list:
        result = []
        while True:
            peek = self._peek()
            if peek is None or peek[0] != indent:
                return result
            _, text = peek
            if not (text == "-" or text.startswith("- ")):
                return result
            rest = text[1:].strip()
            self.pos += 1
            if rest == "":
                nested = self._peek()
                if nested is None or nested[0] <= indent:
                    result.append(None)
                else:
                    result.append(self._parse_node(nested[0]))
                continue
            if self._is_mapping_entry(rest):
                key_indent = indent + 2
                key, value = self._split_key(rest)
                item = {key: self._parse_value(value, key_indent)}
                nested = self._peek()
                if nested is not None and nested[0] > indent:
                    for extra_key, extra_value in self._parse_mapping(nested[0]).items():
                        if extra_key in item:
                            raise ParseError(
                                f"duplicate key {extra_key!r} at line {self.pos + 1}"
                            )
                        item[extra_key] = extra_value
                result.append(item)
            else:
                result.append(self._parse_scalar(rest))
        return result

    def _parse_value(self, value: str, parent_indent: int):
        if value == "":
            nested = self._peek()
            if nested is None or nested[0] <= parent_indent:
                return None
            return self._parse_node(nested[0])
        if value in self.BLOCK_MARKERS:
            return self._parse_block_scalar(parent_indent)
        return self._parse_scalar(value)

    def _parse_block_scalar(self, parent_indent: int) -> str:
        chunks = []
        while self.pos < len(self.lines):
            raw = self.lines[self.pos]
            if raw.strip() == "":
                chunks.append("")
                self.pos += 1
                continue
            indent = len(raw) - len(raw.lstrip(" "))
            if indent <= parent_indent:
                break
            chunks.append(raw)
            self.pos += 1
        return "\n".join(chunks).strip("\n")

    @staticmethod
    def _is_mapping_entry(text: str) -> bool:
        if text[0] in "'\"":
            end = _quoted_end(text)
            rest = text[end + 1 :].lstrip()
            return rest.startswith(":")
        return re.match(r"^[^:]+:(?:[ \t].*)?$", text) is not None

    @staticmethod
    def _split_key(text: str):
        if text[0] in "'\"":
            end = _quoted_end(text)
            key = text[1:end]
            rest = text[end + 1 :].lstrip()
            if not rest.startswith(":"):
                raise ParseError(f"missing ':' after key {key!r}")
            return key, rest[1:].strip()
        match = re.match(r"^([^:]+):(?:[ \t]+(.*))?$", text)
        if match is None:
            raise ParseError(f"expected 'key: value', got {text!r}")
        return match.group(1).strip(), (match.group(2) or "").strip()

    def _parse_scalar(self, text: str):
        if text == "[]":
            return []
        if text == "{}":
            return {}
        if text.startswith("[") and text.endswith("]"):
            inner = text[1:-1].strip()
            if not inner:
                return []
            return [self._parse_scalar(part.strip()) for part in _split_flow(inner)]
        if text.startswith("'") and text.endswith("'") and len(text) >= 2:
            return text[1:-1].replace("''", "'")
        if text.startswith('"') and text.endswith('"') and len(text) >= 2:
            return text[1:-1].replace('\\"', '"').replace("\\\\", "\\")
        lowered = text.lower()
        if lowered in {"null", "~"}:
            return None
        if lowered == "true":
            return True
        if lowered == "false":
            return False
        if re.fullmatch(r"-?[0-9]+", text):
            return int(text)
        if re.fullmatch(r"-?[0-9]+\.[0-9]+", text):
            return float(text)
        return text


def _quoted_end(text: str) -> int:
    quote = text[0]
    index = 1
    while index < len(text):
        if text[index] == quote:
            if quote == "'" and index + 1 < len(text) and text[index + 1] == "'":
                index += 2
                continue
            return index
        if quote == '"' and text[index] == "\\":
            index += 2
            continue
        index += 1
    raise ParseError(f"unterminated quoted string: {text!r}")


def _split_flow(text: str) -> list[str]:
    parts = []
    buffer = []
    quote = None
    for char in text:
        if quote is not None:
            buffer.append(char)
            if char == quote:
                quote = None
        elif char in "'\"":
            quote = char
            buffer.append(char)
        elif char == ",":
            parts.append("".join(buffer))
            buffer = []
        else:
            buffer.append(char)
    parts.append("".join(buffer))
    return parts


def _resolve(doc, ref: str):
    if not ref.startswith("#/"):
        raise ParseError(f"only local references are supported: {ref!r}")
    node = doc
    for part in ref[2:].split("/"):
        try:
            node = node[part]
        except (KeyError, TypeError) as exc:
            raise ParseError(f"unresolvable reference {ref!r}") from exc
    return node


def _collect(schema: dict, doc) -> tuple[dict, set[str]]:
    """Return the effective properties and required names, following allOf."""
    properties = dict(schema.get("properties", {}))
    required = set(schema.get("required", []))
    for branch in schema.get("allOf", []):
        if "$ref" in branch:
            branch = _resolve(doc, branch["$ref"])
        branch_properties, branch_required = _collect(branch, doc)
        properties.update(branch_properties)
        required |= branch_required
    return properties, required


def _find_write_only(node, path: str, errors: list[str]) -> None:
    if isinstance(node, dict):
        if node.get("writeOnly") is True:
            errors.append(f"writeOnly is true at {path}")
        for key, value in node.items():
            _find_write_only(value, f"{path}/{key}", errors)
    elif isinstance(node, list):
        for index, value in enumerate(node):
            _find_write_only(value, f"{path}/{index}", errors)


def check(doc) -> list[str]:
    errors: list[str] = []
    schemas = doc["components"]["schemas"]
    run = schemas["Run"]
    run_properties, _ = _collect(run, doc)

    post = doc["paths"]["/v1/runs"]["post"]

    # 1. The create response resolves to a schema that requires key.
    created_schema = post["responses"]["201"]["content"]["application/json"]["schema"]
    if created_schema.get("$ref") != "#/components/schemas/RunCreated":
        errors.append(
            "POST /v1/runs 201 must reference #/components/schemas/RunCreated, "
            f"got {created_schema!r}"
        )
    else:
        created = _resolve(doc, created_schema["$ref"])
        created_properties, created_required = _collect(created, doc)
        if "key" not in created_properties:
            errors.append("RunCreated does not define a key property")
        if "key" not in created_required:
            errors.append("RunCreated does not require key")

    # 2. Reads never expose the key.
    if "key" in run_properties:
        errors.append("Run must not define a key property")

    # 3. Nothing is request-only in a response.
    _find_write_only(doc, "#", errors)

    # 4. Run.status carries exactly the eight public states.
    status = run_properties.get("status", {}).get("enum")
    if status != RUN_STATES:
        errors.append(f"Run.status enum must be {RUN_STATES}, got {status!r}")

    # 5. Create requires the Idempotency-Key header.
    parameters = post.get("parameters", [])
    idempotency = next(
        (param for param in parameters if param.get("name") == "Idempotency-Key"),
        None,
    )
    if idempotency is None:
        errors.append("POST /v1/runs must declare the Idempotency-Key parameter")
    else:
        if idempotency.get("in") != "header":
            errors.append("Idempotency-Key must be a header parameter")
        if idempotency.get("required") is not True:
            errors.append("Idempotency-Key must be required")

    # 6. Revoke deletes the key and never writes run state.
    revoke = doc["paths"]["/v1/internal/runs/{run_id}/revoke"]["post"]
    revoke_description = revoke.get("description", "")
    if "marks the run terminal" in revoke_description:
        errors.append(
            "revoke description must not say it marks the run terminal; "
            "the run workflow owns terminal state"
        )
    if "Idempotent" not in revoke_description:
        errors.append("revoke description must state that revocation is idempotent")

    # 7. The external reference is closed and required wherever it appears, so
    # a run cannot name a card without naming all of its parts.
    external_ref = schemas.get("ExternalRef")
    if external_ref is None:
        errors.append("components.schemas must define ExternalRef")
    else:
        if external_ref.get("additionalProperties") is not False:
            errors.append("ExternalRef must be closed (additionalProperties: false)")
        external_properties, external_required = _collect(external_ref, doc)
        for member in ("provider", "board", "item"):
            if member not in external_properties:
                errors.append(f"ExternalRef does not define {member}")
            if member not in external_required:
                errors.append(f"ExternalRef must require {member}")
        provider = external_properties.get("provider", {})
        if "github" not in (provider.get("enum") or []):
            errors.append("ExternalRef.provider must enumerate github")

    # 8. RunCreate and Run point external_ref at that closed schema.
    for schema_name in ("RunCreate", "Run"):
        properties, _ = _collect(schemas.get(schema_name, {}), doc)
        reference = properties.get("external_ref", {}).get("$ref")
        if reference != "#/components/schemas/ExternalRef":
            errors.append(
                f"{schema_name}.external_ref must reference "
                "#/components/schemas/ExternalRef"
            )

    # 9. The approval gate is in the contract, and the read-only policy and
    # audit fields never become create inputs.
    run_create_properties, _ = _collect(schemas.get("RunCreate", {}), doc)
    for name in (
        "config_source",
        "approved_by",
        "pull_request",
        "requested_by",
        "stage",
        "role",
        "claim_id",
        "parent",
        "target_run_id",
        "target_commit",
        "target_pull_request",
        "verification",
        "compute",
    ):
        property_ = run_properties.get(name)
        if property_ is None:
            errors.append(f"Run does not define {name}")
            continue
        if property_.get("readOnly") is not True and property_.get("$ref") is None:
            errors.append(f"Run.{name} must be readOnly")
        if name in run_create_properties:
            errors.append(f"RunCreate must not accept {name}")

    # 10. The pull request is a read-only pointer with a URL, and the schema
    # it references is closed.
    pull_request = run_properties.get("pull_request", {})
    if pull_request.get("$ref") != "#/components/schemas/PullRequest":
        errors.append(
            "Run.pull_request must reference #/components/schemas/PullRequest"
        )
    pull_schema = schemas.get("PullRequest")
    if pull_schema is None:
        errors.append("components.schemas must define PullRequest")
    else:
        if pull_schema.get("readOnly") is not True:
            errors.append("PullRequest must be readOnly")
        if pull_schema.get("additionalProperties") is not False:
            errors.append("PullRequest must be closed (additionalProperties: false)")
        pull_properties, pull_required = _collect(pull_schema, doc)
        for member in ("url", "number", "branch", "base_commit"):
            if member not in pull_properties:
                errors.append(f"PullRequest does not define {member}")
        if "url" not in pull_required:
            errors.append("PullRequest must require url")

    sources = run_properties.get("config_source", {}).get("properties", {})
    for member in ("repository", "commit"):
        if member not in sources:
            errors.append(f"Run.config_source does not define {member}")

    timeout = run_properties.get("timeout_seconds", {})
    if not timeout:
        errors.append("Run does not define timeout_seconds")
    elif timeout.get("readOnly") is not True:
        errors.append("Run.timeout_seconds must be readOnly")

    approval = doc["paths"].get("/v1/runs/{run_id}/approval", {}).get("post")
    if approval is None:
        errors.append("POST /v1/runs/{run_id}/approval must exist")
    else:
        schema = approval.get("requestBody", {}).get("content", {}).get(
            "application/json", {}
        ).get("schema", {})
        if schema.get("$ref") != "#/components/schemas/RunApproval":
            errors.append(
                "POST /v1/runs/{run_id}/approval must reference "
                "#/components/schemas/RunApproval"
            )
        decision = schemas.get("RunApproval", {}).get("properties", {}).get("decision", {})
        if decision.get("enum") != ["approve", "reject"]:
            errors.append(
                "RunApproval.decision must enumerate approve and reject, "
                f"got {decision.get('enum')!r}"
            )
        parameters = approval.get("parameters", [])
        if not any(param.get("$ref") == "#/components/parameters/RunID" for param in parameters):
            errors.append("POST /v1/runs/{run_id}/approval must declare the RunID parameter")

    # 11. Lesson refs are a closed read-only schema, Run.lessons is read-only,
    # and RunCreate rejects lessons input.
    lesson_ref = schemas.get("LessonRef")
    if lesson_ref is None:
        errors.append("components.schemas must define LessonRef")
    else:
        if lesson_ref.get("readOnly") is not True:
            errors.append("LessonRef must be readOnly")
        if lesson_ref.get("additionalProperties") is not False:
            errors.append("LessonRef must be closed (additionalProperties: false)")
        lesson_properties, lesson_required = _collect(lesson_ref, doc)
        for member in ("id", "digest", "source_url", "run_id", "review_id", "reviewed_by"):
            if member not in lesson_properties:
                errors.append(f"LessonRef does not define {member}")
        for member in ("id", "digest", "source_url"):
            if member not in lesson_required:
                errors.append(f"LessonRef must require {member}")
    lessons_property = run_properties.get("lessons")
    if lessons_property is None:
        errors.append("Run does not define lessons")
    else:
        if lessons_property.get("readOnly") is not True:
            errors.append("Run.lessons must be readOnly")
        if lessons_property.get("type") != "array":
            errors.append("Run.lessons must be an array")
        items = lessons_property.get("items", {})
        if items.get("$ref") != "#/components/schemas/LessonRef":
            errors.append("Run.lessons items must reference #/components/schemas/LessonRef")
    run_create_schema = schemas.get("RunCreate", {})
    if run_create_schema.get("additionalProperties") is not False:
        errors.append("RunCreate must be closed (additionalProperties: false)")
    if "lessons" in run_create_properties:
        errors.append("RunCreate must reject lessons input")

    # 12. Runtime builder: the create contract requires Idempotency-Key,
    # returns 202 with a Location, cannot set base_update, reads statuses from
    # the closed seven-state enum, and its schemas are closed.
    runtime_build = schemas.get("RuntimeBuild")
    runtime_create = schemas.get("RuntimeBuildCreate")
    if runtime_build is None or runtime_create is None:
        errors.append("components.schemas must define RuntimeBuild and RuntimeBuildCreate")
    else:
        runtime_properties, _ = _collect(runtime_build, doc)
        status = runtime_properties.get("status", {}).get("enum")
        want_status = [
            "queued",
            "dispatching",
            "building",
            "pinning",
            "succeeded",
            "failed",
            "canceled",
        ]
        if status != want_status:
            errors.append(
                f"RuntimeBuild.status enum must be {want_status}, got {status!r}"
            )
        for member in (
            "id",
            "recipe",
            "base",
            "platforms",
            "image",
            "pin",
            "failure",
            "trigger",
            "requested_by",
            "stage_history",
        ):
            if member not in runtime_properties:
                errors.append(f"RuntimeBuild does not define {member}")
        if runtime_build.get("additionalProperties") is not False:
            errors.append("RuntimeBuild must be closed (additionalProperties: false)")
        if runtime_create.get("additionalProperties") is not False:
            errors.append("RuntimeBuildCreate must be closed (additionalProperties: false)")
        create_properties, create_required = _collect(runtime_create, doc)
        for member in ("commit", "runtime"):
            if member not in create_properties:
                errors.append(f"RuntimeBuildCreate does not define {member}")
            if member not in create_required:
                errors.append(f"RuntimeBuildCreate must require {member}")
        for member in ("status", "recipe", "base", "image", "pin", "failure", "requested_by", "stage_history"):
            if member in create_properties:
                errors.append(f"RuntimeBuildCreate must not accept {member}")
        trigger = create_properties.get("trigger", {})
        if trigger and trigger.get("enum") not in (None, ["request"]):
            errors.append(
                f"RuntimeBuildCreate.trigger must allow only request, got {trigger.get('enum')!r}"
            )
        for name, schema in schemas.items():
            if name.startswith("RuntimeBuild") and schema.get("additionalProperties") is not False:
                errors.append(
                    f"{name} must be closed (additionalProperties: false)"
                )
    create_post = doc["paths"].get("/v1/runtime-builds", {}).get("post")
    if create_post is None:
        errors.append("POST /v1/runtime-builds must exist")
    else:
        parameters = create_post.get("parameters", [])
        idempotency = next(
            (param for param in parameters if param.get("name") == "Idempotency-Key"),
            None,
        )
        if idempotency is None or idempotency.get("in") != "header" or idempotency.get("required") is not True:
            errors.append(
                "POST /v1/runtime-builds must declare a required Idempotency-Key header"
            )
        accepted = create_post.get("responses", {}).get("202", {})
        schema_ref = accepted.get("content", {}).get("application/json", {}).get("schema", {}).get("$ref")
        if schema_ref != "#/components/schemas/RuntimeBuild":
            errors.append(
                "POST /v1/runtime-builds 202 must reference #/components/schemas/RuntimeBuild"
            )
        if "Location" not in accepted.get("headers", {}):
            errors.append("POST /v1/runtime-builds 202 must declare a Location header")
    for path in (
        "/v1/internal/runtime-builds/base-updates",
        "/v1/internal/runtime-builds/{build_id}/poll",
    ):
        operation = doc["paths"].get(path, {}).get("post")
        if operation is None:
            errors.append(f"POST {path} must exist")
            continue
        security = operation.get("security", [])
        if not any("internalAuth" in item for item in security):
            errors.append(f"POST {path} must require internalAuth")

    return errors


def main() -> int:
    try:
        text = CONTRACT.read_text(encoding="utf-8")
        doc = _Parser(text).parse()
    except (OSError, ParseError) as exc:
        print(f"check_openapi: FAIL: {exc}", file=sys.stderr)
        return 1

    errors = check(doc)
    if errors:
        print("check_openapi: FAIL", file=sys.stderr)
        for error in errors:
            print(f"  - {error}", file=sys.stderr)
        return 1

    print("check_openapi: ok (12 invariant groups)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
