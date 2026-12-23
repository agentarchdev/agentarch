package boardoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
)

type fakeQueue struct {
	moves    []string
	comments []string
	waitErr  error
}

func (q *fakeQueue) EnqueueMove(_ context.Context, _, _ string, _ board.ItemRef, column string) (int64, error) {
	q.moves = append(q.moves, column)
	return int64(len(q.moves)), nil
}

func (q *fakeQueue) EnqueueComment(_ context.Context, _, _ string, _ board.ItemRef, _, marker string) (int64, error) {
	q.comments = append(q.comments, marker)
	return int64(len(q.comments)), nil
}

func (q *fakeQueue) Wait(context.Context, int64) error { return q.waitErr }

type readOnlyBoard struct {
	readColumn string
}

func (b *readOnlyBoard) Read(_ context.Context, ref board.ItemRef) (board.Item, error) {
	return board.Item{Ref: ref, Column: b.readColumn}, nil
}
func (b *readOnlyBoard) Move(context.Context, board.ItemRef, string) error            { return nil }
func (b *readOnlyBoard) Comment(context.Context, board.ItemRef, string, string) error { return nil }

func TestQueuedBoardRoutesWritesThroughTheQueueAndReadsDirectly(t *testing.T) {
	queue := &fakeQueue{}
	inner := &readOnlyBoard{readColumn: "In Progress"}
	boardWrap := Wrap(queue, "ws-1", "github", inner).(*QueuedBoard)
	ref := board.ItemRef{Board: "1", Item: "PVTI_1"}

	item, err := boardWrap.Read(context.Background(), ref)
	if err != nil || item.Column != "In Progress" {
		t.Fatalf("Read() = %+v, %v", item, err)
	}
	if err := boardWrap.Move(context.Background(), ref, "Review"); err != nil {
		t.Fatalf("Move() error = %v", err)
	}
	if err := boardWrap.Comment(context.Background(), ref, "done", "handoff:run-1"); err != nil {
		t.Fatalf("Comment() error = %v", err)
	}
	if len(queue.moves) != 1 || queue.moves[0] != "Review" {
		t.Fatalf("queued moves = %v", queue.moves)
	}
	if len(queue.comments) != 1 || queue.comments[0] != "handoff:run-1" {
		t.Fatalf("queued comments = %v", queue.comments)
	}

	queue.waitErr = board.ErrUnconfirmed
	if err := boardWrap.Move(context.Background(), ref, "Done"); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Move() error = %v, want ErrUnconfirmed from Wait", err)
	}
}

type claimedJob struct {
	job     Job
	attempt int
}

type fakeStore struct {
	claimed   []claimedJob
	completed []int64
	retries   []retryCall
	released  []releaseCall
	claimErr  error
}

type retryCall struct {
	id       int64
	code     string
	message  string
	retryIn  time.Duration
	terminal bool
}

type releaseCall struct {
	id      int64
	retryIn time.Duration
}

func (s *fakeStore) ClaimDue(context.Context, int, time.Duration) ([]Job, error) {
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	jobs := make([]Job, 0, len(s.claimed))
	for _, c := range s.claimed {
		jobs = append(jobs, c.job)
	}
	return jobs, nil
}

func (s *fakeStore) Complete(_ context.Context, id int64) error {
	s.completed = append(s.completed, id)
	return nil
}

func (s *fakeStore) Retry(_ context.Context, id int64, code, message string, retryIn time.Duration, terminal bool) error {
	s.retries = append(s.retries, retryCall{id: id, code: code, message: message, retryIn: retryIn, terminal: terminal})
	return nil
}

func (s *fakeStore) Release(_ context.Context, id int64, retryIn time.Duration) error {
	s.released = append(s.released, releaseCall{id: id, retryIn: retryIn})
	return nil
}

type execBoard struct {
	moves    []string
	comments []string
	err      error
}

func (b *execBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{}, nil
}
func (b *execBoard) Move(_ context.Context, _ board.ItemRef, column string) error {
	b.moves = append(b.moves, column)
	return b.err
}
func (b *execBoard) Comment(_ context.Context, _ board.ItemRef, body, marker string) error {
	b.comments = append(b.comments, body+marker)
	return b.err
}

func movePayload(t *testing.T, column string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"column": column})
	if err != nil {
		t.Fatalf("encode payload: %v", err)
	}
	return raw
}

func commentPayload(t *testing.T, body, marker string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"body": body, "marker": marker})
	if err != nil {
		t.Fatalf("encode payload: %v", err)
	}
	return raw
}

func TestWorkerExecutesMoveAndCommentJobs(t *testing.T) {
	store := &fakeStore{claimed: []claimedJob{
		{job: Job{ID: 1, Workspace: "ws", Project: "1", Item: "PVTI_1", Kind: KindMove,
			Payload: movePayload(t, "Review"), Attempts: 1, MaxAttempts: 5}},
		{job: Job{ID: 2, Workspace: "ws", Project: "1", Item: "PVTI_1", Kind: KindComment,
			Payload: commentPayload(t, "done", "handoff:1"), Attempts: 1, MaxAttempts: 5}},
	}}
	adapter := &execBoard{}
	worker := NewWorker(store, func(context.Context, string) (board.Board, error) { return adapter, nil }, WorkerOptions{})
	if err := worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce() error = %v", err)
	}
	if len(adapter.moves) != 1 || adapter.moves[0] != "Review" {
		t.Fatalf("moves = %v", adapter.moves)
	}
	if len(adapter.comments) != 1 || adapter.comments[0] != "donehandoff:1" {
		t.Fatalf("comments = %v", adapter.comments)
	}
	if len(store.completed) != 2 || len(store.retries) != 0 || len(store.released) != 0 {
		t.Fatalf("completed=%v retries=%v released=%v", store.completed, store.retries, store.released)
	}
}

func TestWorkerPersistsErrorCodeAndPermanentFailure(t *testing.T) {
	store := &fakeStore{claimed: []claimedJob{
		{job: Job{ID: 1, Workspace: "ws", Project: "1", Item: "PVTI_1", Kind: KindMove,
			Payload: movePayload(t, "Review"), Attempts: 1, MaxAttempts: 5}},
	}}
	adapter := &execBoard{err: board.ErrAccessDenied}
	worker := NewWorker(store, func(context.Context, string) (board.Board, error) { return adapter, nil }, WorkerOptions{})
	if err := worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce() error = %v", err)
	}
	if len(store.retries) != 1 || !store.retries[0].terminal || store.retries[0].code != codeAccessDenied {
		t.Fatalf("retries = %+v, want terminal access_denied", store.retries)
	}

	store = &fakeStore{claimed: []claimedJob{
		{job: Job{ID: 2, Workspace: "ws", Project: "1", Item: "PVTI_1", Kind: KindMove,
			Payload: movePayload(t, "Review"), Attempts: 5, MaxAttempts: 5}},
	}}
	adapter = &execBoard{err: board.ErrUnconfirmed}
	worker = NewWorker(store, func(context.Context, string) (board.Board, error) { return adapter, nil }, WorkerOptions{})
	if err := worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce() error = %v", err)
	}
	if len(store.retries) != 1 || !store.retries[0].terminal || store.retries[0].code != codeUnconfirmed {
		t.Fatalf("retries = %+v, want terminal unconfirmed", store.retries)
	}
	if err := decodeError(store.retries[0].code, store.retries[0].message); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("decodeError() = %v, want ErrUnconfirmed", err)
	}
}

func TestWorkerRateLimitsEachWorkspaceAndReleasesExcess(t *testing.T) {
	store := &fakeStore{claimed: []claimedJob{
		{job: Job{ID: 1, Workspace: "ws", Project: "1", Item: "PVTI_1", Kind: KindMove,
			Payload: movePayload(t, "A"), Attempts: 1, MaxAttempts: 5}},
		{job: Job{ID: 2, Workspace: "ws", Project: "1", Item: "PVTI_2", Kind: KindMove,
			Payload: movePayload(t, "B"), Attempts: 1, MaxAttempts: 5}},
	}}
	adapter := &execBoard{}
	worker := NewWorker(store, func(context.Context, string) (board.Board, error) { return adapter, nil }, WorkerOptions{
		RatePerSecond: 1, Burst: 1,
	})
	if err := worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce() error = %v", err)
	}
	if len(adapter.moves) != 1 {
		t.Fatalf("moves = %v, want one call under burst 1", adapter.moves)
	}
	if len(store.released) != 1 || store.released[0].id != 2 {
		t.Fatalf("released = %+v, want job 2 released", store.released)
	}
}

func TestWorkerBackoffGrowsAndCaps(t *testing.T) {
	worker := NewWorker(nil, nil, WorkerOptions{RetryBase: 2 * time.Second, RetryMax: 10 * time.Second})
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 2 * time.Second},
		{2, 4 * time.Second},
		{3, 8 * time.Second},
		{4, 10 * time.Second},
		{10, 10 * time.Second},
	}
	for _, tc := range cases {
		if got := worker.retryDelay(tc.attempt); got != tc.want {
			t.Fatalf("retryDelay(%d) = %s, want %s", tc.attempt, got, tc.want)
		}
	}
}

func TestWorkerHonorsRateLimitRetryAfter(t *testing.T) {
	store := &fakeStore{claimed: []claimedJob{
		{job: Job{ID: 1, Workspace: "ws", Project: "1", Item: "PVTI_1", Kind: KindMove,
			Payload: movePayload(t, "Review"), Attempts: 1, MaxAttempts: 5}},
	}}
	adapter := &execBoard{err: &board.RateLimitError{RetryAfter: 45 * time.Second, Message: "slow down"}}
	worker := NewWorker(store, func(context.Context, string) (board.Board, error) { return adapter, nil }, WorkerOptions{})
	if err := worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce() error = %v", err)
	}
	if len(store.retries) != 1 || store.retries[0].terminal || store.retries[0].code != codeRateLimited {
		t.Fatalf("retries = %+v, want non-terminal rate_limited", store.retries)
	}
	if store.retries[0].retryIn != 45*time.Second {
		t.Fatalf("retryIn = %s, want 45s from Retry-After", store.retries[0].retryIn)
	}
	if err := decodeError(codeRateLimited, "slow down"); !errors.As(err, new(*board.RateLimitError)) {
		t.Fatalf("decodeError(rate_limited) = %v, want *board.RateLimitError", err)
	}
}
