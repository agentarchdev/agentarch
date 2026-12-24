package boardpuller

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type lockedBoard struct {
	mu    sync.Mutex
	items []board.WorkItem
}

func (b *lockedBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{}, nil
}
func (b *lockedBoard) Move(context.Context, board.ItemRef, string) error { return nil }
func (b *lockedBoard) Comment(context.Context, board.ItemRef, string, string) error {
	return nil
}
func (b *lockedBoard) ListItems(context.Context, string, string, []string) ([]board.WorkItem, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]board.WorkItem(nil), b.items...), nil
}

func postgresClaims(t *testing.T) *cardclaim.SQLStore {
	t.Helper()
	db := pgtest.New(t)
	db.Migrate(t)
	return cardclaim.New(db.Pool, ledger.New(db.Pool))
}

func TestPostgresPullRaceStartsOneCardOnce(t *testing.T) {
	claims := postgresClaims(t)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	adapter := &lockedBoard{items: []board.WorkItem{
		item("PVTI_race", "Todo", "P1", "o/r", now),
	}}
	starter := &fakeStarter{}
	index := testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, nil))
	makePuller := func() *Puller {
		return New(Config{
			Routes: index,
			Boards: func(context.Context, string) (board.Board, error) { return adapter, nil },
			Claims: claims, Starter: starter, Runs: &fakeRuns{},
			Repositories: map[string][]string{"ws": {"o/r"}},
			Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
			Now:          func() time.Time { return now },
		})
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = makePuller().SweepOnce(context.Background())
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("puller %d: %v", i, err)
		}
	}
	if len(starter.events) != 1 || starter.unique != 1 {
		t.Fatalf("race produced %d events (%d unique), want exactly one", len(starter.events), starter.unique)
	}
	// The puller's short dispatch claim is released after signalling so the
	// card workflow can take its own card-held lease; the claim row records
	// the released holder rather than leaving the card blocked.
	claim, found, err := claims.FindClaim(context.Background(), cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_race"}.Key())
	if err != nil || !found || claim.Active(now) || claim.Holder.Kind != "puller" {
		t.Fatalf("claim = %+v found=%v err=%v, want released puller claim", claim, found, err)
	}
}

func TestPostgresClaimedButNotStartedAndCapReleaseOrder(t *testing.T) {
	claims := postgresClaims(t)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	adapter := &lockedBoard{items: []board.WorkItem{
		item("PVTI_3", "Todo", "P3", "o/r", now.Add(3*time.Hour)),
		item("PVTI_1", "Todo", "P1", "o/r", now),
		item("PVTI_2", "Todo", "P2", "o/r", now.Add(time.Hour)),
	}}
	starter := &fakeStarter{}
	live := &fakeRuns{}
	index := testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, &factory.ConcurrencyPolicy{MaxRuns: 1}))
	p := New(Config{
		Routes: index,
		Boards: func(context.Context, string) (board.Board, error) { return adapter, nil },
		Claims: claims, Starter: starter, Runs: live,
		Repositories: map[string][]string{"ws": {"o/r"}},
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:          func() time.Time { return now },
	})

	// Simulate a crash after claiming PVTI_1 but before signalling: the stale
	// lease is expired, so the next sweep takes it over and starts the card.
	card := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}
	if _, err := claims.Acquire(context.Background(), cardclaim.AcquireRequest{
		Card: card, ClaimID: card.Key(), Holder: cardclaim.Holder{Kind: "card", ID: card.Key()},
		Lease: time.Minute, Now: now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("seed stale claim: %v", err)
	}
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("recover sweep: %v", err)
	}
	if len(starter.events) != 1 || !containsCard(starter, "PVTI_1") {
		t.Fatalf("recovered events = %+v, want PVTI_1 once", starter.events)
	}
	// Cap is full now; no more cards are pulled.
	live.set(liveRun("run-1", "o/r"))
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("full sweep: %v", err)
	}
	if len(starter.events) != 1 {
		t.Fatalf("full cap pulled more cards: %+v", starter.events)
	}
	// Freeing one slot pulls only PVTI_2, not PVTI_3 and not PVTI_1 again.
	live.set()
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("free sweep: %v", err)
	}
	if len(starter.events) != 2 || !containsCard(starter, "PVTI_2") {
		t.Fatalf("free slot events = %+v, want PVTI_2 next", starter.events)
	}
	// PVTI_2 has a live claim now, so a second free sweep advances to PVTI_3.
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("next sweep: %v", err)
	}
	if len(starter.events) != 3 || !containsCard(starter, "PVTI_3") {
		t.Fatalf("third sweep events = %+v, want PVTI_3", starter.events)
	}
}

func containsCard(starter *fakeStarter, item string) bool {
	starter.mu.Lock()
	defer starter.mu.Unlock()
	for i, ev := range starter.events {
		if ev.Kind == cardworkflow.EventPull && starter.inputs[i].Card.Item == item {
			return true
		}
	}
	return false
}

func liveRun(id, repo string) runs.Run {
	return runs.Run{ID: id, WorkspaceID: "ws", Status: runs.StatusRunning, Repository: repo,
		Definition: runs.AgentConfig{Kind: "coding"}}
}
