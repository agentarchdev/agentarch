package boardpuller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakeBoard struct {
	items []board.WorkItem
	err   error
	got   []string
}

func (f *fakeBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{}, errors.New("not used")
}
func (f *fakeBoard) Move(context.Context, board.ItemRef, string) error {
	return errors.New("not used")
}
func (f *fakeBoard) Comment(context.Context, board.ItemRef, string, string) error {
	return errors.New("not used")
}
func (f *fakeBoard) ListItems(_ context.Context, _ string, _ string, columns []string) ([]board.WorkItem, error) {
	f.got = append([]string(nil), columns...)
	return f.items, f.err
}

type fakeClaims struct {
	mu       sync.Mutex
	claims   map[string]cardclaim.Claim
	held     map[string]bool
	releases int
}

func newFakeClaims() *fakeClaims {
	return &fakeClaims{claims: map[string]cardclaim.Claim{}, held: map[string]bool{}}
}

func (f *fakeClaims) Acquire(_ context.Context, req cardclaim.AcquireRequest) (cardclaim.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.Card.Key()
	if f.held[key] {
		return cardclaim.Claim{}, cardclaim.HeldError{Claim: cardclaim.Claim{CardKey: key}}
	}
	if existing, ok := f.claims[key]; ok && existing.Active(req.Now) && existing.Holder != req.Holder {
		return cardclaim.Claim{}, cardclaim.HeldError{Claim: existing}
	}
	claim, ok := f.claims[key]
	if !ok {
		claim = cardclaim.Claim{CardKey: key, ClaimID: req.ClaimID, Holder: req.Holder, FencingToken: 1}
	} else if !claim.Active(req.Now) {
		claim.FencingToken++
		claim.Holder = req.Holder
		claim.ClaimID = req.ClaimID
	}
	claim.State = cardclaim.StateActive
	claim.AcquiredAt = req.Now
	claim.RenewedAt = req.Now
	claim.ExpiresAt = req.Now.Add(req.Lease)
	f.claims[key] = claim
	return claim, nil
}

func (f *fakeClaims) FindClaim(_ context.Context, cardKey string) (cardclaim.Claim, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	claim, ok := f.claims[cardKey]
	return claim, ok, nil
}

func (f *fakeClaims) Release(_ context.Context, req cardclaim.ReleaseRequest) (cardclaim.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases++
	claim, ok := f.claims[req.CardKey]
	if !ok || claim.FencingToken != req.FencingToken {
		return cardclaim.Claim{}, cardclaim.ErrStale
	}
	claim.State = cardclaim.StateReleased
	f.claims[req.CardKey] = claim
	return claim, nil
}

type fakeStarter struct {
	mu      sync.Mutex
	events  []cardworkflow.CardEvent
	inputs  []cardworkflow.Input
	err     error
	seen    map[string]bool
	unique  int
	onStart func(cardworkflow.CardEvent)
}

func (f *fakeStarter) SignalWithStart(_ context.Context, in cardworkflow.Input, event cardworkflow.CardEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.events = append(f.events, event)
	f.inputs = append(f.inputs, in)
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if !f.seen[event.DeliveryID] {
		f.seen[event.DeliveryID] = true
		f.unique++
	}
	if f.onStart != nil {
		f.onStart(event)
	}
	return nil
}

type fakeRuns struct {
	mu    sync.Mutex
	items []runs.Run
}

func (f *fakeRuns) All(context.Context) ([]runs.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runs.Run(nil), f.items...), nil
}

func (f *fakeRuns) set(items ...runs.Run) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = items
}

func testEntry(columns []string, action string, limits *factory.ConcurrencyPolicy) boardroute.Entry {
	squad := &factory.Squad{
		Leader:  "lead",
		Members: []factory.SquadMember{{Role: "writer", Agent: "lead"}},
		Stages: []factory.SquadStage{
			{Column: "Todo", Action: action, Role: "writer"},
			{Column: "Review", Action: factory.SquadActionHuman},
		},
	}
	var policy *factory.Policy
	if limits != nil {
		policy = &factory.Policy{Concurrency: limits}
	}
	return boardroute.Entry{
		Workspace: "ws", ProjectNumber: "7", PolicyVersion: "v1", Squad: squad,
		Leader: factory.SnapshotAgent{Name: "lead", Model: "deepseek-chat", Instructions: "plan"},
		Policy: policy, PullColumns: columns,
	}
}

func testIndex(t *testing.T, entries ...boardroute.Entry) *boardroute.Index {
	t.Helper()
	// Build routes through the public constructor so the entry lookup rules
	// match production; entries here share one project per test.
	snapshots := make([]factory.Snapshot, 0, len(entries))
	for i, entry := range entries {
		project := entry.ProjectNumber
		if project == "" {
			project = "7"
		}
		snapshots = append(snapshots, factory.Snapshot{
			Workspace: entry.Workspace, Version: entry.PolicyVersion,
			Settings: factory.Settings{
				Board: &factory.BoardSettings{
					Provider: "github", ProjectNumber: project,
					SuccessColumn: "Review", FailureColumn: "Blocked",
					Pull: &factory.BoardPullSettings{Columns: entry.PullColumns},
				},
				Policy: entry.Policy,
			},
			Squad: entry.Squad,
			Agents: map[string]factory.SnapshotAgent{
				"lead": {Name: "lead", Model: "deepseek-chat", Instructions: "plan"},
			},
		})
		_ = i
	}
	index, err := boardroute.Build("github", snapshots)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return index
}

func testPuller(t *testing.T, adapter board.Board, claims ClaimStore, starter Starter, live RunStore, index *boardroute.Index, repos map[string][]string) *Puller {
	t.Helper()
	return New(Config{
		Routes: index,
		Boards: func(context.Context, string) (board.Board, error) { return adapter, nil },
		Claims: claims, Starter: starter, Runs: live, Repositories: repos,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC) },
	})
}

func item(id, column, priority, repo string, created time.Time) board.WorkItem {
	return board.WorkItem{
		Ref: board.ItemRef{Board: "7", Item: id}, Column: column, Priority: priority,
		Title: id, URL: "https://example.test/" + id, Repository: repo, ContentID: "I_" + id,
		CreatedAt: created, UpdatedAt: created.Add(time.Hour),
	}
}

func TestPullerOrdersByPriorityAndFiltersAllowList(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	adapter := &fakeBoard{items: []board.WorkItem{
		item("PVTI_3", "Todo", "P3", "o/r", base.Add(3*time.Hour)),
		item("PVTI_1", "Todo", "P1", "o/r", base.Add(5*time.Hour)),
		item("PVTI_2", "Todo", "priority:P2", "o/r", base.Add(time.Hour)),
		item("PVTI_none", "Todo", "", "o/r", base.Add(-time.Hour)),
		item("PVTI_other", "Todo", "P0", "o/other", base),
		func() board.WorkItem {
			w := item("PVTI_draft", "Todo", "P0", "o/r", base)
			w.Draft = true
			return w
		}(),
		item("PVTI_done", "Done", "P0", "o/r", base),
	}}
	claims := newFakeClaims()
	starter := &fakeStarter{}
	p := testPuller(t, adapter, claims, starter, &fakeRuns{}, testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, nil)), map[string][]string{"ws": {"o/r"}})
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if len(adapter.got) != 1 || adapter.got[0] != "Todo" {
		t.Fatalf("ListItems columns = %v, want [Todo]", adapter.got)
	}
	var got []string
	for _, ev := range starter.events {
		got = append(got, ev.To+":"+ev.Principal.ID)
	}
	if len(got) != 4 {
		t.Fatalf("pulled %d cards, want 4: %v", len(got), got)
	}
	if !strings.Contains(starter.inputs[0].Card.Item, "PVTI_1") ||
		!strings.Contains(starter.inputs[1].Card.Item, "PVTI_2") ||
		!strings.Contains(starter.inputs[2].Card.Item, "PVTI_3") ||
		!strings.Contains(starter.inputs[3].Card.Item, "PVTI_none") {
		t.Fatalf("priority order = %s, %s, %s, %s",
			starter.inputs[0].Card.Item, starter.inputs[1].Card.Item, starter.inputs[2].Card.Item, starter.inputs[3].Card.Item)
	}
	for _, ev := range starter.events {
		if ev.Kind != cardworkflow.EventPull || ev.Principal.Kind != "system" || ev.From != "" {
			t.Fatalf("event = %+v, want a system pull event with no approval", ev)
		}
	}
}

func TestPullerSkipsEmptyBoardAndDisallowedWorkspace(t *testing.T) {
	adapter := &fakeBoard{}
	starter := &fakeStarter{}
	p := testPuller(t, adapter, newFakeClaims(), starter, &fakeRuns{}, testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, nil)), map[string][]string{"ws": {"o/r"}})
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if len(starter.events) != 0 {
		t.Fatalf("empty board pulled %d cards", len(starter.events))
	}

	adapter.items = []board.WorkItem{item("PVTI_1", "Todo", "P1", "o/r", time.Now())}
	p = testPuller(t, adapter, newFakeClaims(), starter, &fakeRuns{}, testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, nil)), nil)
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("SweepOnce without allow-list: %v", err)
	}
	if len(starter.events) != 0 {
		t.Fatalf("workspace without repository allow-list pulled %d cards", len(starter.events))
	}
}

func TestPullerNeverPullsHumanColumn(t *testing.T) {
	adapter := &fakeBoard{items: []board.WorkItem{item("PVTI_1", "Review", "P0", "o/r", time.Now())}}
	starter := &fakeStarter{}
	p := testPuller(t, adapter, newFakeClaims(), starter, &fakeRuns{}, testIndex(t, testEntry([]string{"Review"}, factory.SquadActionHuman, nil)), map[string][]string{"ws": {"o/r"}})
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if len(starter.events) != 0 {
		t.Fatalf("human column pulled %d cards", len(starter.events))
	}
}

func TestPullerRespectsCapAndFreesOneSlotAtATime(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	adapter := &fakeBoard{items: []board.WorkItem{
		item("PVTI_3", "Todo", "P3", "o/r", now.Add(3*time.Hour)),
		item("PVTI_1", "Todo", "P1", "o/r", now),
		item("PVTI_2", "Todo", "P2", "o/r", now.Add(time.Hour)),
	}}
	starter := &fakeStarter{}
	live := &fakeRuns{}
	entry := testEntry([]string{"Todo"}, factory.SquadActionAgent, &factory.ConcurrencyPolicy{MaxRuns: 1})
	p := testPuller(t, adapter, newFakeClaims(), starter, live, testIndex(t, entry), map[string][]string{"ws": {"o/r"}})
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	if len(starter.events) != 1 || !strings.Contains(starter.inputs[0].Card.Item, "PVTI_1") {
		t.Fatalf("first sweep = %d events, want PVTI_1 only", len(starter.events))
	}
	live.set(runs.Run{ID: "run-1", WorkspaceID: "ws", Status: runs.StatusRunning, Repository: "o/r", Definition: runs.AgentConfig{Kind: "coding"}})
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("blocked sweep: %v", err)
	}
	if len(starter.events) != 1 {
		t.Fatalf("sweep while cap full pulled %d more", len(starter.events)-1)
	}
	live.set()
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("freed sweep: %v", err)
	}
	if len(starter.events) != 2 || !strings.Contains(starter.inputs[1].Card.Item, "PVTI_2") {
		t.Fatalf("freed slot = %d total events, want PVTI_2 next", len(starter.events))
	}
	// PVTI_1 is still claimed, so a third sweep with capacity again does not
	// duplicate it and moves to PVTI_3.
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("third sweep: %v", err)
	}
	if len(starter.events) != 3 || !strings.Contains(starter.inputs[2].Card.Item, "PVTI_3") {
		t.Fatalf("third sweep = %d total events, want PVTI_3", len(starter.events))
	}
}

func TestPullerReleasesClaimOnSignalFailureAndRetriesSameDeliveryID(t *testing.T) {
	adapter := &fakeBoard{items: []board.WorkItem{item("PVTI_1", "Todo", "P1", "o/r", time.Now())}}
	claims := newFakeClaims()
	starter := &fakeStarter{err: errors.New("temporal unavailable")}
	p := testPuller(t, adapter, claims, starter, &fakeRuns{}, testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, nil)), map[string][]string{"ws": {"o/r"}})
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("failed sweep: %v", err)
	}
	if claims.releases != 1 || starter.unique != 0 {
		t.Fatalf("after failure releases=%d unique=%d, want 1/0", claims.releases, starter.unique)
	}
	starter.err = nil
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("retry sweep: %v", err)
	}
	if len(starter.events) != 1 {
		t.Fatalf("retry events = %d, want 1", len(starter.events))
	}
	firstID := starter.events[0].DeliveryID
	// Same instance skips the recently signalled card while the board still
	// shows it in Todo.
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("follow-up sweep: %v", err)
	}
	if len(starter.events) != 1 || starter.unique != 1 {
		t.Fatalf("follow-up sweep duplicated a signalled card: %+v", starter.events)
	}
	// A restarted puller has no in-memory memory; if the event was accepted but
	// the run/board update was lost, it resends the same deterministic delivery
	// id, which the card workflow dedupes.
	restarted := testPuller(t, adapter, claims, starter, &fakeRuns{}, testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, nil)), map[string][]string{"ws": {"o/r"}})
	if err := restarted.SweepOnce(context.Background()); err != nil {
		t.Fatalf("restart sweep: %v", err)
	}
	if starter.unique != 1 || starter.events[len(starter.events)-1].DeliveryID != firstID {
		t.Fatalf("replay unique=%d events=%+v, want same delivery id %s", starter.unique, starter.events, firstID)
	}
}

func TestPullerSkipsHeldCardAndPullsNext(t *testing.T) {
	adapter := &fakeBoard{items: []board.WorkItem{
		item("PVTI_1", "Todo", "P1", "o/r", time.Now()),
		item("PVTI_2", "Todo", "P2", "o/r", time.Now()),
	}}
	claims := newFakeClaims()
	held := cardref.Ref{Workspace: "ws", Project: "7", Item: "PVTI_1"}
	claims.held[held.Key()] = true
	starter := &fakeStarter{}
	p := testPuller(t, adapter, claims, starter, &fakeRuns{}, testIndex(t, testEntry([]string{"Todo"}, factory.SquadActionAgent, nil)), map[string][]string{"ws": {"o/r"}})
	if err := p.SweepOnce(context.Background()); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if len(starter.events) != 1 || !strings.Contains(starter.inputs[0].Card.Item, "PVTI_2") {
		t.Fatalf("pulled = %d inputs=%+v, want only PVTI_2", len(starter.events), starter.inputs)
	}
}

func TestPullerRequiresStarterAndClaims(t *testing.T) {
	p := New(Config{})
	if err := p.SweepOnce(context.Background()); err == nil {
		t.Fatal("SweepOnce without collaborators succeeded")
	}
}
