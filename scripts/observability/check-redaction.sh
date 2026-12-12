#!/usr/bin/env bash
# Proves the Alloy redaction stage, as rendered, rewrites virtual keys before
# any line reaches Loki.
#
# The expression is read out of the rendered ConfigMap rather than repeated
# here, so changing the chart's pattern without changing its behaviour is
# caught: the fixture below is matched against the pattern that will actually
# run in the cluster. LiteLLM and Langfuse keys both start with sk- (and some
# SDKs emit sk_), followed by token characters.
#
# Usage: check-redaction.sh <rendered-manifests.yaml>
set -euo pipefail

rendered=${1:?usage: check-redaction.sh <rendered-manifests.yaml>}

python3 - "$rendered" <<'PY'
import re
import sys

manifest = open(sys.argv[1]).read()
match = re.search(r'stage\.replace \{\s*expression = "([^"]+)"\s*replace\s*= "([^"]*)"', manifest)
if not match:
    sys.exit("no stage.replace expression found in the rendered Alloy config")
pattern, replacement = match.group(1), match.group(2)

# Alloy's stage.replace substitutes capture groups, not the whole match: a
# pattern without parentheses is a silent no-op that would still pass a naive
# fixture test. Require the single group to span the whole pattern, which is
# the case this test can model with a plain substitution.
if not (pattern.startswith("(") and pattern.endswith(")") and pattern.count("(") == 1):
    sys.exit(f"stage.replace pattern must capture the whole match, got {pattern!r}")

# Each fixture is (input line, fragments that must not survive, fragments that
# must survive untouched). The fragments are what makes the test meaningful:
# a pattern that redacted the whole line would pass a laxer check.
fixtures = [
    (
        'level=info msg="calling litellm" key=sk-live-9fA3k_2xQZ request=42',
        ["sk-live-9fA3k_2xQZ", "9fA3k_2xQZ"],
        ["calling litellm", "request=42"],
    ),
    (
        "upstream rejected key sk_live_7Hh2-aa after 3 retries",
        ["sk_live_7Hh2-aa", "7Hh2-aa"],
        ["upstream rejected key", "after 3 retries"],
    ),
    (
        "langfuse project pk-lf-0123 is fine",
        [],
        ["pk-lf-0123 is fine"],
    ),
    (
        "registered task=skeleton with sk not followed by a separator",
        [],
        ["task=skeleton", "sk not followed"],
    ),
]

failures = 0
for line, gone, kept in fixtures:
    out = re.sub(pattern, replacement, line)
    for fragment in gone:
        if fragment in out:
            print(f"FAIL redaction left {fragment!r} in {out!r}")
            failures += 1
    for fragment in kept:
        if fragment not in out:
            print(f"FAIL redaction changed {fragment!r} in {out!r}")
            failures += 1
    if gone and replacement not in out:
        print(f"FAIL redaction did not emit {replacement!r} in {out!r}")
        failures += 1

if failures:
    sys.exit(f"{failures} redaction assertion(s) failed")

print(f"PASS {len(fixtures)} fixtures redacted by the rendered stage.replace pattern {pattern!r}")
PY
