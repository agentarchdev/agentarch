package steering

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func TestSteerAuditEntryPersistsInPostgresLedger(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	decisions := ledger.New(db.Pool)
	service := &Service{
		Channel: Channel{Dir: t.TempDir()},
		Runs:    &staticRunState{status: runs.StatusRunning},
		Ledger:  decisions,
		Now:     func() time.Time { return time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC) },
	}
	receipt, err := service.Steer(context.Background(),
		Request{RunID: "run-pg", Text: "tighten the parser test", Actor: human("alice")}, "ws-1", "ws-1")
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	entries, _, err := decisions.List(context.Background(), ledger.Filter{RunID: "run-pg"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 1 || entries[0].Kind != "steering_delivered" || entries[0].ID != "steering:"+receipt.Digest {
		t.Fatalf("entries = %+v, want steering_delivered audit row", entries)
	}
}
