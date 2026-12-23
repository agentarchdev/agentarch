package boardoutbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

type sqlTestBoard struct {
	moves    []string
	comments []string
	err      error
}

func (b *sqlTestBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{}, nil
}
func (b *sqlTestBoard) Move(_ context.Context, _ board.ItemRef, column string) error {
	b.moves = append(b.moves, column)
	return b.err
}
func (b *sqlTestBoard) Comment(_ context.Context, _ board.ItemRef, body, marker string) error {
	b.comments = append(b.comments, body+marker)
	return b.err
}

func TestPostgresOutboxCoalescesMovesAndDeduplicatesComments(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	queue := NewPostgres(db.Pool)
	queue.pollInterval = 5 * time.Millisecond
	ref := board.ItemRef{Board: "1", Item: "PVTI_1"}

	first, err := queue.EnqueueMove(ctx, "ws", "github", ref, "Verify")
	if err != nil {
		t.Fatalf("EnqueueMove(first) error = %v", err)
	}
	second, err := queue.EnqueueMove(ctx, "ws", "github", ref, "Review")
	if err != nil {
		t.Fatalf("EnqueueMove(second) error = %v", err)
	}
	if first != second {
		t.Fatalf("pending moves coalesced to ids %d and %d, want the same job", first, second)
	}
	var count int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM board_outbox`).Scan(&count); err != nil {
		t.Fatalf("count outbox rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("outbox rows = %d, want 1 coalesced move", count)
	}

	adapter := &sqlTestBoard{}
	worker := NewWorker(queue, func(context.Context, string) (board.Board, error) { return adapter, nil }, WorkerOptions{})
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatalf("ProcessOnce() error = %v", err)
	}
	if len(adapter.moves) != 1 || adapter.moves[0] != "Review" {
		t.Fatalf("moves = %v, want the latest coalesced column", adapter.moves)
	}
	if err := queue.Wait(ctx, second); err != nil {
		t.Fatalf("Wait(move) error = %v", err)
	}

	commentID, err := queue.EnqueueComment(ctx, "ws", "github", ref, "body", "handoff:run-1")
	if err != nil {
		t.Fatalf("EnqueueComment(first) error = %v", err)
	}
	duplicate, err := queue.EnqueueComment(ctx, "ws", "github", ref, "body", "handoff:run-1")
	if err != nil {
		t.Fatalf("EnqueueComment(second) error = %v", err)
	}
	if duplicate != commentID {
		t.Fatalf("duplicate comment ids = %d and %d, want the same job", commentID, duplicate)
	}
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatalf("ProcessOnce(comment) error = %v", err)
	}
	if len(adapter.comments) != 1 {
		t.Fatalf("comments = %v, want one deduplicated post", adapter.comments)
	}
	if err := queue.Wait(ctx, commentID); err != nil {
		t.Fatalf("Wait(comment) error = %v", err)
	}
}

func TestPostgresOutboxRetriesAndRebuildsBoardErrors(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	queue := NewPostgres(db.Pool)
	queue.pollInterval = 5 * time.Millisecond
	ref := board.ItemRef{Board: "1", Item: "PVTI_1"}

	adapter := &sqlTestBoard{err: board.ErrUnconfirmed}
	worker := NewWorker(queue, func(context.Context, string) (board.Board, error) { return adapter, nil }, WorkerOptions{
		RetryBase: 5 * time.Millisecond, RetryMax: 10 * time.Millisecond,
	})
	if _, err := queue.EnqueueMove(ctx, "ws", "github", ref, "Review"); err != nil {
		t.Fatalf("EnqueueMove() error = %v", err)
	}
	// Drain through the retry budget: each attempt fails then waits briefly.
	deadline := time.Now().Add(2 * time.Second)
	for {
		adapter.err = board.ErrUnconfirmed
		if err := worker.ProcessOnce(ctx); err != nil {
			t.Fatalf("ProcessOnce() error = %v", err)
		}
		var state string
		if err := db.Pool.QueryRow(ctx, `SELECT state FROM board_outbox LIMIT 1`).Scan(&state); err != nil {
			t.Fatalf("read state: %v", err)
		}
		if state == stateFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not reach failed state, last state %q", state)
		}
		time.Sleep(5 * time.Millisecond)
	}
	var id int64
	if err := db.Pool.QueryRow(ctx, `SELECT id FROM board_outbox LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("read id: %v", err)
	}
	if err := queue.Wait(ctx, id); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Wait() error = %v, want ErrUnconfirmed", err)
	}
}
