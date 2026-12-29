package specialist

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestPostgresStorePutGetListsAndIdempotency(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := NewPostgresStore(db.Pool)
	ctx := context.Background()

	first := validRecord()
	first.CreatedAt = time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	put, err := store.Put(ctx, first)
	if err != nil {
		t.Fatalf("Put() unexpected error: %v", err)
	}
	if put.Duplicate || put.Record.Status != ResultPass || put.Record.ID == "" {
		t.Fatalf("Put() = %+v", put)
	}
	duplicate, err := store.Put(ctx, first)
	if err != nil {
		t.Fatalf("Put(duplicate) unexpected error: %v", err)
	}
	if !duplicate.Duplicate || !duplicate.Record.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("duplicate = %+v, want duplicate keeping the original timestamp", duplicate)
	}
	conflict := first
	conflict.Result.Steps[0].Review = "different review"
	if _, err := store.Put(ctx, conflict); !errors.Is(err, ErrConflict) {
		t.Fatalf("Put(conflict) error = %v, want ErrConflict", err)
	}

	got, err := store.Get(ctx, put.Record.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.Repository != "owner/repo" || got.HeadSHA != "abcdef" || len(got.Result.Steps) != 1 {
		t.Fatalf("Get() = %+v", got)
	}
	if _, err := store.Get(ctx, "spec-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) error = %v, want ErrNotFound", err)
	}

	second := validRecord()
	second.Workflow = "qa-review"
	second.TriggerKey = "Review/2"
	second.Result.Steps[0].Result = ResultPass
	second.Result.Steps[0].RunID = "run-2"
	second.Result.Steps[0].NotSure = []string{"unsure"}
	second.CreatedAt = first.CreatedAt.Add(time.Minute)
	putSecond, err := store.Put(ctx, second)
	if err != nil {
		t.Fatalf("Put(second): %v", err)
	}
	if putSecond.Record.Status != ResultFail {
		t.Fatalf("second status = %q, want fail from not_sure", putSecond.Record.Status)
	}

	byCard, err := store.ListForCard(ctx, "ws/project/item", 10)
	if err != nil || len(byCard) != 2 || byCard[0].Workflow != "qa-review" || byCard[1].Workflow != "security-review" {
		t.Fatalf("ListForCard() = %+v err=%v, want newest first", byCard, err)
	}
	limited, err := store.ListForCard(ctx, "ws/project/item", 1)
	if err != nil || len(limited) != 1 || limited[0].Workflow != "qa-review" {
		t.Fatalf("ListForCard(limit) = %+v err=%v", limited, err)
	}
	byHead, err := store.ListForHead(ctx, "OWNER/REPO", 7, "ABCDEF")
	if err != nil || len(byHead) != 2 || byHead[0].Workflow != "qa-review" || byHead[1].Workflow != "security-review" {
		t.Fatalf("ListForHead() = %+v err=%v, want workflow order", byHead, err)
	}
	recent, err := store.ListRecent(ctx, first.CreatedAt, 10)
	if err != nil || len(recent) != 2 || recent[0].Workflow != "qa-review" || recent[1].Workflow != "security-review" {
		t.Fatalf("ListRecent() = %+v err=%v, want newest first", recent, err)
	}
	if _, err := store.ListForCard(ctx, "", 10); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ListForCard(empty) error = %v, want ErrInvalid", err)
	}
	otherCard := validRecord()
	otherCard.CardKey = "ws/project/other"
	otherCard.CreatedAt = first.CreatedAt
	otherPut, err := store.Put(ctx, otherCard)
	if err != nil || otherPut.Record.ID == put.Record.ID {
		t.Fatalf("Put(otherCard) = %+v err=%v, want a distinct result per card", otherPut, err)
	}
}

func TestRuntimeRoleCanPutAndReadButNotUpdateResults(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	runtimePool := db.RuntimePool(t, pgtest.RuntimeRole())
	store := NewPostgresStore(runtimePool)
	ctx := context.Background()
	record := validRecord()
	record.CreatedAt = time.Now().UTC()
	if _, err := store.Put(ctx, record); err != nil {
		t.Fatalf("runtime Put: %v", err)
	}
	got, err := store.Get(ctx, ResultID(record.Workspace, record.Workflow, record.WorkflowVersion, record.Trigger, record.TriggerKey, record.CardKey))
	if err != nil || got.Status != ResultPass {
		t.Fatalf("runtime Get = %+v err=%v", got, err)
	}
	if _, err := runtimePool.Exec(ctx, `UPDATE workflow_results SET status = 'fail'`); err == nil {
		t.Fatal("runtime role UPDATE succeeded, want append-only refusal")
	}
	if _, err := runtimePool.Exec(ctx, `DELETE FROM workflow_results`); err == nil {
		t.Fatal("runtime role DELETE succeeded, want append-only refusal")
	}
}
