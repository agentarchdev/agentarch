package runcreate

import (
	"context"
	"errors"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// The card holding a reservation reads these facts, so every failure site is
// driven through the real Service rather than a synthetic error: a planner's
// task survives a bad minute only if the platform says what exists.

type faultStore struct {
	*runs.MemoryStore
	replayErr    error
	createErr    error
	createStored bool
	allErr       error
	discardErr   error
	discarded    int
	released     int
}

func newFaultStore() *faultStore { return &faultStore{MemoryStore: runs.NewMemoryStore()} }

func (s *faultStore) Replay(ctx context.Context, key, hash string) (runs.Creation, bool, error) {
	if s.replayErr != nil {
		return runs.Creation{}, false, s.replayErr
	}
	return s.MemoryStore.Replay(ctx, key, hash)
}

func (s *faultStore) Create(
	ctx context.Context, r runs.Run, key, hash string, mint func(context.Context) (string, error),
) (runs.Creation, error) {
	if s.createErr != nil {
		return runs.Creation{Stored: s.createStored}, s.createErr
	}
	return s.MemoryStore.Create(ctx, r, key, hash, mint)
}

func (s *faultStore) All(ctx context.Context) ([]runs.Run, error) {
	if s.allErr != nil {
		return nil, s.allErr
	}
	return s.MemoryStore.All(ctx)
}

func (s *faultStore) Discard(ctx context.Context, id, key string) error {
	s.discarded++
	if s.discardErr != nil {
		return s.discardErr
	}
	return s.MemoryStore.Discard(ctx, id, key)
}

func (s *faultStore) ReleaseIdempotency(ctx context.Context, id, key string) error {
	s.released++
	return s.MemoryStore.ReleaseIdempotency(ctx, id, key)
}

type fakeKeys struct {
	err     error
	deleted int
}

func (f *fakeKeys) Generate(context.Context, litellm.GenerateRequest) (litellm.Generated, error) {
	if f.err != nil {
		return litellm.Generated{}, f.err
	}
	return litellm.Generated{Key: "sk-test"}, nil
}

func (f *fakeKeys) Info(context.Context, string) (litellm.KeyInfo, error) {
	return litellm.KeyInfo{}, nil
}

func (f *fakeKeys) Spend(context.Context, litellm.SpendRequest) (litellm.SpendRecord, error) {
	return litellm.SpendRecord{}, nil
}

func (f *fakeKeys) Delete(context.Context, string) error {
	f.deleted++
	return nil
}

type fakeStarter struct {
	err     error
	calls   int
	cancels int
	starts  []runs.StartRequest
}

func (f *fakeStarter) Start(_ context.Context, req runs.StartRequest) error {
	f.calls++
	f.starts = append(f.starts, req)
	return f.err
}

func (f *fakeStarter) Cancel(context.Context, string) error {
	f.cancels++
	return nil
}

func (f *fakeStarter) Approve(context.Context, string, runs.ApprovalDecision, string) error {
	return nil
}

type fakeFactory struct {
	snapshot factory.Snapshot
	err      error
}

func (f *fakeFactory) Current(context.Context, string) (factory.Snapshot, error) {
	if f.err != nil {
		return factory.Snapshot{}, f.err
	}
	return f.snapshot, nil
}

func testSnapshot(kind string) factory.Snapshot {
	return factory.Snapshot{
		Workspace: "ws",
		Name:      "ws",
		Version:   "v1",
		Settings: factory.Settings{
			Runtime: kind,
			Model:   "test-model",
			Policy: &factory.Policy{
				Timeout: &factory.TimeoutPolicy{DefaultSeconds: iptr(60), MaxSeconds: iptr(600)},
			},
		},
		Agents: map[string]factory.SnapshotAgent{
			"coder": {Name: "coder", Runtime: kind, Model: "test-model", Image: "img", Kind: kind},
		},
	}
}

func iptr(v int) *int { return &v }

func newService(store runs.Store, keys litellm.Client, starter *fakeStarter, snapshot factory.Snapshot) *Service {
	return New(Deps{
		Store:          store,
		Keys:           keys,
		Workflow:       starter,
		Factory:        &fakeFactory{snapshot: snapshot},
		Repositories:   map[string]string{"ws": "agentarchdev/agentarch"},
		KeyTTL:         time.Minute,
		StartupTimeout: time.Minute,
	})
}

// Every site the create can fail at, driven through Service.Create.
func TestCreateReportsWhatExistsWhenItFails(t *testing.T) {
	t.Run("replay error", func(t *testing.T) {
		store := newFaultStore()
		store.replayErr = errors.New("temporal: unavailable")
		keys := &fakeKeys{}
		starter := &fakeStarter{}
		svc := newService(store, keys, starter, testSnapshot(factory.KindShell))
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		// The store could not say whether the key holds a run, which is not an
		// absence: the caller holds its reservation and asks the key.
		assertFacts(t, err, facts{unknown: true})
		if starter.calls != 0 {
			t.Fatalf("started %d workflows, want none", starter.calls)
		}
	})

	t.Run("resolve error", func(t *testing.T) {
		store := newFaultStore()
		svc := newService(store, &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindShell))
		svc.deps.Factory = &fakeFactory{err: errors.New("temporal: unavailable")}
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: false, refused: false})
	})

	t.Run("policy error", func(t *testing.T) {
		store := newFaultStore()
		budget := 20.0
		max := 1.0
		snapshot := testSnapshot(factory.KindShell)
		snapshot.Settings.Policy.BudgetUSD = &factory.BudgetPolicy{Default: &max, Max: &max}
		svc := newService(store, &fakeKeys{}, &fakeStarter{}, snapshot)
		_, err := svc.Create(context.Background(), Request{
			WorkspaceID: "ws", Agent: "coder", BudgetUSD: &budget,
		}, "k1", "h1")
		assertFacts(t, err, facts{recorded: false, refused: true})
	})

	t.Run("active-run error", func(t *testing.T) {
		store := newFaultStore()
		store.allErr = errors.New("store unavailable")
		svc := newService(store, &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindCoding))
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: false, refused: false})
	})

	t.Run("busy coding queue", func(t *testing.T) {
		store := newFaultStore()
		ctx := context.Background()
		// An active coding run in the same workspace is what the queue check
		// finds: the run itself needs no workflow.
		if _, err := store.MemoryStore.Create(ctx, runs.Run{
			ID: "run-active", WorkspaceID: "ws", Status: runs.StatusRunning,
			Definition: runs.AgentConfig{Name: "coder", Kind: factory.KindCoding},
		}, "other", "hash", func(context.Context) (string, error) { return "sk-x", nil }); err != nil {
			t.Fatalf("seed an active run: %v", err)
		}
		svc := newService(store, &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindCoding))
		_, err := svc.Create(ctx, Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: false, refused: true})
	})

	t.Run("id allocation error", func(t *testing.T) {
		original := newID
		newID = func() (string, error) { return "", errors.New("no ids") }
		t.Cleanup(func() { newID = original })
		store := newFaultStore()
		svc := newService(store, &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindShell))
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: false, refused: false})
	})

	t.Run("store create error", func(t *testing.T) {
		store := newFaultStore()
		store.createErr = errors.New("disk full")
		svc := newService(store, &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindShell))
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		// The id is allocated and reported for the log line, and `recorded`
		// is what the caller acts on: the store says its write did not land,
		// so no run exists and the reservation may go back.
		assertFacts(t, err, facts{recorded: false, refused: false, runID: true})
	})

	t.Run("workflow start error, cleanup succeeds", func(t *testing.T) {
		store := newFaultStore()
		starter := &fakeStarter{err: errors.New("temporal: namespace unavailable")}
		svc := newService(store, &fakeKeys{}, starter, testSnapshot(factory.KindShell))
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: true, kept: false, runID: true, mayHaveStarted: true})
		if store.discarded != 1 {
			t.Fatalf("discarded %d records, want the failed start cleaned up", store.discarded)
		}
	})

	t.Run("workflow start error, discard fails", func(t *testing.T) {
		store := newFaultStore()
		store.discardErr = errors.New("store unavailable")
		starter := &fakeStarter{err: errors.New("temporal: namespace unavailable")}
		svc := newService(store, &fakeKeys{}, starter, testSnapshot(factory.KindShell))
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: true, kept: true, runID: true, mayHaveStarted: true})
	})

	t.Run("workflow start error, revoke fails", func(t *testing.T) {
		store := newFaultStore()
		keys := &fakeKeys{err: nil}
		starter := &fakeStarter{err: errors.New("temporal: namespace unavailable")}
		svc := newService(store, keys, starter, testSnapshot(factory.KindShell))
		svc.deps.Keys = &failingDeleteKeys{fakeKeys: keys}
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: true, kept: true, runID: true, mayHaveStarted: true})
		if store.released != 1 {
			t.Fatalf("released %d idempotency records, want the kept run's record released", store.released)
		}
	})

	// A start the server rejected never ran. The card may release the money a
	// run would have spent, and the kept record says why nothing spent it.
	t.Run("workflow start rejected, record kept", func(t *testing.T) {
		store := newFaultStore()
		keys := &fakeKeys{}
		starter := &fakeStarter{err: serviceerror.NewInvalidArgument("workflow type is not registered")}
		svc := newService(store, keys, starter, testSnapshot(factory.KindShell))
		svc.deps.Keys = &failingDeleteKeys{fakeKeys: keys}
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: true, kept: true, runID: true, mayHaveStarted: false})
	})

	// A start that timed out after the cluster accepted the execution may be
	// running: the record is kept and the facts say so, even when the key
	// could not be revoked.
	t.Run("workflow start timeout, revoke fails", func(t *testing.T) {
		store := newFaultStore()
		keys := &fakeKeys{}
		starter := &fakeStarter{err: temporal.NewTimeoutError(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, nil)}
		svc := newService(store, keys, starter, testSnapshot(factory.KindShell))
		svc.deps.Keys = &failingDeleteKeys{fakeKeys: keys}
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
		assertFacts(t, err, facts{recorded: true, kept: true, runID: true, mayHaveStarted: true})
		if store.released != 1 {
			t.Fatalf("released %d idempotency records, want the kept run's record released", store.released)
		}
	})

	t.Run("created", func(t *testing.T) {
		store := newFaultStore()
		starter := &fakeStarter{}
		svc := newService(store, &fakeKeys{}, starter, testSnapshot(factory.KindShell))
		if _, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1"); err != nil {
			t.Fatalf("Create() unexpected error: %v", err)
		}
		if starter.calls != 1 {
			t.Fatalf("started %d workflows, want one", starter.calls)
		}
	})
}

// failingDeleteKeys refuses every revoke, which is what keeps a run record
// after a failed start.
type failingDeleteKeys struct{ *fakeKeys }

func (f *failingDeleteKeys) Delete(context.Context, string) error {
	return errors.New("gateway: unavailable")
}

type facts struct {
	refused, recorded, kept, runID, unknown, mayHaveStarted bool
}

func assertFacts(t *testing.T, err error, want facts) {
	t.Helper()
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v, want a *Failure with facts", err)
	}
	if failure.Refused != want.refused {
		t.Fatalf("%s: refused = %v, want %v", failure.Problem, failure.Refused, want.refused)
	}
	if failure.Recorded != want.recorded {
		t.Fatalf("%s: recorded = %v, want %v", failure.Problem, failure.Recorded, want.recorded)
	}
	if failure.Kept != want.kept {
		t.Fatalf("%s: kept = %v, want %v", failure.Problem, failure.Kept, want.kept)
	}
	if (failure.RunID != "") != want.runID {
		t.Fatalf("%s: run id = %q, want one: %v", failure.Problem, failure.RunID, want.runID)
	}
	if failure.Unknown != want.unknown {
		t.Fatalf("%s: unknown = %v, want %v", failure.Problem, failure.Unknown, want.unknown)
	}
	if failure.MayHaveStarted != want.mayHaveStarted {
		t.Fatalf("%s: may have started = %v, want %v", failure.Problem, failure.MayHaveStarted, want.mayHaveStarted)
	}
	if got := failure.RunExists(); got != (want.recorded && want.kept) {
		t.Fatalf("%s: RunExists() = %v, want %v", failure.Problem, got, want.recorded && want.kept)
	}
}

// A replay answers from the key, not from the factory: the stored body comes
// back even when the agent it named is gone, and an unused key is a definite
// absence rather than an error.
func TestReplayAnswersFromTheKeyAlone(t *testing.T) {
	store := newFaultStore()
	svc := newService(store, &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindShell))
	svc.deps.Factory = &fakeFactory{err: errors.New("the factory is unreachable")}

	if _, found, err := svc.Replay(context.Background(), "k1", "h1"); err != nil || found {
		t.Fatalf("Replay(unused key) = found %v, err %v: want a definite absence", found, err)
	}

	if _, err := store.Create(context.Background(),
		runs.Run{ID: "run-1", WorkspaceID: "ws", Agent: "coder", Status: runs.StatusRunning},
		"k1", "h1", func(context.Context) (string, error) { return "sk-1", nil }); err != nil {
		t.Fatalf("seed the key: %v", err)
	}
	creation, found, err := svc.Replay(context.Background(), "k1", "h1")
	if err != nil || !found {
		t.Fatalf("Replay(used key) = found %v, err %v: want the stored run", found, err)
	}
	if creation.Run.ID != "run-1" {
		t.Fatalf("run = %q, want the stored run", creation.Run.ID)
	}
	if _, _, err := svc.Replay(context.Background(), "k1", "other"); !errors.Is(err, runs.ErrIdempotencyConflict) {
		t.Fatalf("Replay(different body) = %v, want a conflict", err)
	}

	store.replayErr = errors.New("temporal: unavailable")
	if _, found, err := svc.Replay(context.Background(), "k1", "h1"); err == nil {
		t.Fatalf("Replay(unreadable store) = found %v, err nil: want an error, never an absence", found)
	}
}

// The resolved plan carries the workspace's approval wait as declared; the
// platform ceiling on it is a publication rule, checked in package factory, not
// a resolve-time rewrite.
func TestResolveKeepsTheDeclaredApprovalWait(t *testing.T) {
	required := true
	seconds := 1800
	policy := &factory.Policy{Approval: &factory.ApprovalPolicy{
		Required: &required, TimeoutSeconds: &seconds,
	}}
	plan, err := computePolicy("ws", policy, Request{WorkspaceID: "ws"},
		time.Minute, policyCeilings{TimeoutSeconds: 86400}, 0)
	if err != nil {
		t.Fatalf("computePolicy() unexpected error: %v", err)
	}
	if want := 30 * time.Minute; plan.ApprovalTimeout != want {
		t.Fatalf("approval timeout = %v, want the declared %v", plan.ApprovalTimeout, want)
	}
}

// A stage's own failure column is pinned on the run at create: the run's
// handoff and the card's reading of the delivery that follows come from the
// same two values, so they cannot disagree about where a failure goes.
func TestAStagesFailureColumnIsPinnedOnTheRun(t *testing.T) {
	snapshot := testSnapshot(factory.KindShell)
	snapshot.Settings.Board = &factory.BoardSettings{
		Provider:      "github",
		ProjectNumber: "1",
		SuccessColumn: "Done",
		FailureColumn: "Blocked",
	}
	snapshot.Squad = &factory.Squad{
		Leader:  "coder",
		Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
		Stages: []factory.SquadStage{
			{Column: "In Progress", Action: factory.SquadActionAgent, Role: "writer", OnFailure: "Needs a human"},
			{Column: "Review", Action: factory.SquadActionAgent, Role: "writer"},
		},
	}
	svc := newService(runs.NewMemoryStore(), &fakeKeys{}, &fakeStarter{}, snapshot)

	resolved, err := svc.resolveAgent(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "In Progress",
	})
	if err != nil {
		t.Fatalf("resolveAgent() unexpected error: %v", err)
	}
	board := resolved.boardConfig("In Progress", "")
	if board == nil {
		t.Fatal("boardConfig() = nil, want the workspace's board")
	}
	if board.FailureColumn != "Needs a human" {
		t.Fatalf("failure column = %q, want the stage's own on_failure", board.FailureColumn)
	}

	// A stage that names no on_failure uses the workspace's failure column.
	resolved, err = svc.resolveAgent(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "Review",
	})
	if err != nil {
		t.Fatalf("resolveAgent() unexpected error: %v", err)
	}
	if got := resolved.boardConfig("Review", "").FailureColumn; got != "Blocked" {
		t.Fatalf("failure column = %q, want the workspace's failure_column", got)
	}

	// A card passes the column it will classify the run's failure against, and
	// the run pins that value even when the current snapshot disagrees: a squad
	// published between the card's first delivery and this create cannot make
	// the run land where the card does not read a failure.
	resolved, err = svc.resolveAgent(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "In Progress", FailureColumn: "Blocked",
	})
	if err != nil {
		t.Fatalf("resolveAgent() unexpected error: %v", err)
	}
	if got := resolved.boardConfig("In Progress", "Blocked").FailureColumn; got != "Blocked" {
		t.Fatalf("failure column = %q, want the card's pinned column, not the snapshot's", got)
	}
}

// Every human stage column is pinned on the run at create, with or without
// approvers, and a public create carries it although the create names no stage:
// the handoff is told the workspace's human columns so that it never moves a
// card out of one, whatever kind of run asked.
func TestEveryHumanColumnIsPinnedOnTheRunWhateverItsApprovers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		approvers []string
	}{
		{"named approvers", []string{"alice"}},
		{"no approvers", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := testSnapshot(factory.KindShell)
			snapshot.Settings.Board = &factory.BoardSettings{
				Provider:      "github",
				ProjectNumber: "1",
				SuccessColumn: "Done",
				FailureColumn: "Todo",
			}
			snapshot.Squad = &factory.Squad{
				Leader:  "coder",
				Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
				Stages: []factory.SquadStage{
					{Column: "In Progress", Action: factory.SquadActionAgent, Role: "writer"},
					{Column: "Review", Action: factory.SquadActionHuman, Approvers: tc.approvers},
					{Column: "Done", Action: factory.SquadActionNone},
				},
			}
			starter := &fakeStarter{}
			svc := newService(runs.NewMemoryStore(), &fakeKeys{}, starter, snapshot)

			if _, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1"); err != nil {
				t.Fatalf("Create() unexpected error: %v", err)
			}
			if len(starter.starts) != 1 {
				t.Fatalf("started %d workflows, want 1", len(starter.starts))
			}
			start := starter.starts[0]
			if start.Run.Stage != "" || start.Run.Parent != "" {
				t.Fatalf("public create run = stage %q parent %q, want neither", start.Run.Stage, start.Run.Parent)
			}
			if len(start.HumanColumns) != 1 || start.HumanColumns[0] != "Review" {
				t.Fatalf("human columns = %v, want the squad's human stage column", start.HumanColumns)
			}
		})
	}
}
