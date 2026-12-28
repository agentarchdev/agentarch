package ledger_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestAppendDigestDuplicateAndConflict(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := ledger.New(db.Pool)
	ctx := context.Background()
	occurred := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	entry := ledger.Entry{
		ID: "intake:d-1", Kind: "intake_resolved", OccurredAt: occurred,
		CardKey: "card-ws-7-PVTI_1", CardProvider: "github", CardProject: "7", CardItem: "PVTI_1",
		ActorKind: "user", ActorID: "u-1", ActorLogin: "alice",
		Outcome: map[string]any{"stage": "intake"}, Why: "column intake",
		SourceDeliveryID: "d-1",
	}
	first, err := store.Append(ctx, entry)
	if err != nil {
		t.Fatalf("Append first: %v", err)
	}
	if first.Duplicate || first.Entry.RecordedAt.IsZero() || first.Entry.Digest == "" {
		t.Fatalf("first AppendResult = %+v", first)
	}
	second, err := store.Append(ctx, entry)
	if err != nil {
		t.Fatalf("Append duplicate: %v", err)
	}
	if !second.Duplicate {
		t.Fatal("identical retry was not reported duplicate")
	}
	if !second.Entry.RecordedAt.Equal(first.Entry.RecordedAt) {
		t.Fatalf("recorded_at changed on retry: %s vs %s", second.Entry.RecordedAt, first.Entry.RecordedAt)
	}
	exists, err := store.Has(ctx, entry.ID)
	if err != nil || !exists {
		t.Fatalf("Has(existing) = %v, %v, want true", exists, err)
	}
	exists, err = store.Has(ctx, "intake:missing")
	if err != nil || exists {
		t.Fatalf("Has(missing) = %v, %v, want false", exists, err)
	}
	changed := entry
	changed.Why = "something else"
	if _, err := store.Append(ctx, changed); !errors.Is(err, ledger.ErrConflict) {
		t.Fatalf("Append changed content error = %v, want ErrConflict", err)
	}
}

func TestListFiltersOrderAndKeysetPaging(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := ledger.New(db.Pool)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	entries := []ledger.Entry{
		{ID: "card-1", Kind: "intake_resolved", OccurredAt: base, CardKey: "card-a", RunID: "run-1", PullRequestRepo: "o/r", PullRequestNumber: 4},
		{ID: "card-2", Kind: "stage_started", OccurredAt: base.Add(time.Second), CardKey: "card-a", RunID: "run-1"},
		{ID: "card-3", Kind: "run_finished", OccurredAt: base.Add(2 * time.Second), CardKey: "card-a", RunID: "run-1", PullRequestRepo: "o/r", PullRequestNumber: 4},
		{ID: "run-2-entry", Kind: "run_finished", OccurredAt: base.Add(3 * time.Second), CardKey: "card-b", RunID: "run-2", PullRequestRepo: "o/r", PullRequestNumber: 5},
	}
	for _, entry := range entries {
		if _, err := store.Append(ctx, entry); err != nil {
			t.Fatalf("Append %s: %v", entry.ID, err)
		}
	}
	byCard, next, err := store.List(ctx, ledger.Filter{CardKey: "card-a", Limit: 2})
	if err != nil {
		t.Fatalf("List card: %v", err)
	}
	if len(byCard) != 2 || byCard[0].ID != "card-1" || byCard[1].ID != "card-2" || next == "" {
		t.Fatalf("first card page = %+v next=%q", byCard, next)
	}
	second, next2, err := store.List(ctx, ledger.Filter{CardKey: "card-a", Limit: 2, Cursor: next})
	if err != nil {
		t.Fatalf("List card second page: %v", err)
	}
	if len(second) != 1 || second[0].ID != "card-3" || next2 != "" {
		t.Fatalf("second card page = %+v next=%q", second, next2)
	}
	byRun, _, err := store.List(ctx, ledger.Filter{RunID: "run-1"})
	if err != nil || len(byRun) != 3 || byRun[0].ID != "card-1" || byRun[2].ID != "card-3" {
		t.Fatalf("List run = %+v err=%v", byRun, err)
	}
	byPR, _, err := store.List(ctx, ledger.Filter{PullRequestRepo: "o/r", PullRequestNumber: 4})
	if err != nil || len(byPR) != 2 || byPR[0].ID != "card-1" || byPR[1].ID != "card-3" {
		t.Fatalf("List PR = %+v err=%v", byPR, err)
	}
	if _, _, err := store.List(ctx, ledger.Filter{}); !errors.Is(err, ledger.ErrInvalid) {
		t.Fatalf("List no filter error = %v, want ErrInvalid", err)
	}
	if _, _, err := store.List(ctx, ledger.Filter{CardKey: "card-a", RunID: "run-1"}); !errors.Is(err, ledger.ErrInvalid) {
		t.Fatalf("List multiple filters error = %v, want ErrInvalid", err)
	}
	if _, _, err := store.List(ctx, ledger.Filter{CardKey: "card-a", Cursor: "not-a-cursor"}); !errors.Is(err, ledger.ErrInvalid) {
		t.Fatalf("List bad cursor error = %v, want ErrInvalid", err)
	}
}

func TestRuntimeRoleCannotMutateDecisions(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	runtime := db.RuntimePool(t, pgtest.RuntimeRole())
	store := ledger.New(runtime)
	ctx := context.Background()
	entry := ledger.Entry{ID: "decision-1", Kind: "intake_resolved", OccurredAt: time.Now().UTC(), CardKey: "card-a"}
	if _, err := store.Append(ctx, entry); err != nil {
		t.Fatalf("runtime Append: %v", err)
	}
	if _, _, err := store.List(ctx, ledger.Filter{CardKey: "card-a"}); err != nil {
		t.Fatalf("runtime List: %v", err)
	}
	if _, err := runtime.Exec(ctx, `UPDATE decisions SET why = 'changed' WHERE id = $1`, entry.ID); err == nil {
		t.Fatal("runtime UPDATE on decisions succeeded")
	}
	if _, err := runtime.Exec(ctx, `DELETE FROM decisions WHERE id = $1`, entry.ID); err == nil {
		t.Fatal("runtime DELETE on decisions succeeded")
	}
}
