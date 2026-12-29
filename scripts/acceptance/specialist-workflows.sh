#!/usr/bin/env bash
# Hermetic acceptance for specialist workflows: definitions, stores, card
# triggers/blocks, manual/PR/schedule starts, reconciler, read route, report.
# Live k3s and real GitHub delivery checks remain operator-run.
set -euo pipefail
cd "$(dirname "$0")/../.."

echo "== definitions and result store =="
go test ./internal/factory ./internal/specialist ./internal/specialistworkflow -run 'Workflow|Schedule|Manual|Cardless|Specialist' -count=1

echo "== card triggers, blocking stage and rework =="
go test ./internal/cardworkflow -run 'Specialist|Blocking|GateEvidence|GateVerdict' -count=1

echo "== reconciler, scheduler, report and API =="
go test ./internal/specialistreconcile ./internal/specialistschedule ./internal/factoryreport ./internal/httpapi -run 'Reconcile|Schedule|Specialist|FactoryReport|Manual' -count=1
go test ./cmd/factoryctl -run 'SpecialistResults|Stats' -count=1

if [ -n "${TEST_DATABASE_URL:-}" ]; then
  echo "== Postgres-backed stores =="
  go test ./internal/specialist ./internal/factoryreport ./internal/ledger -run 'Postgres|RuntimeRole|Append|List' -count=1
fi

echo "== OpenAPI invariants =="
python3 scripts/check_openapi.py
echo "specialist-workflows acceptance: ok"
