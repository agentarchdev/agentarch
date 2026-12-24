#!/usr/bin/env bash
# Repeatable negative acceptance suite: each case proves a refusal path with a
# local fixture/fake gateway or fake model, no live credentials.
set -euo pipefail
cd "$(dirname "$0")/../.."

# Unlisted egress host: the proxy refuses a host outside the allow-list.
go test ./internal/egressproxy -run 'TestConnectRefusesHostNotOnAllowList|TestConnectRefusesUnexpectedPort' -count=1

# Coding wrapper refusals: push to main, workflow edit, credential-shaped diff,
# and committing a mounted secret file read by the harness.
go test ./runtimes/coding/entrypoint -count=1 -run 'TestPrePushHookRefusesMainAndTags|TestRunRefusesAWorkflowFileTheHarnessCommitted|TestRunRefusesAWorkflowFileChange|TestRunRefusesACredentialInTheDiff|TestNegativeAcceptanceRefusesSecretFileReadCommittedByHarness'

# Verifier rubric fails closed on uncertainty/truncation and the platform rejects
# unframed or malformed findings.
go test ./runtimes/verify/entrypoint -count=1 -run 'TestRunStructuredRubricUncertainFailsVerification|TestBoundFindingsMarksTruncatedAndBoundsFields|TestParseModelRubricRejectsInvalidAndOversized'
go test ./internal/workflow -count=1 -run 'TestVerificationEvidenceRequiresFramedMarkersAndValidatesRubric'
