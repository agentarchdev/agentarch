package runcreate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"

	"sync"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/runmeta"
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
	err       error
	deleted   int
	generated int
	requests  []litellm.GenerateRequest
}

func (f *fakeKeys) Generate(_ context.Context, req litellm.GenerateRequest) (litellm.Generated, error) {
	if f.err != nil {
		return litellm.Generated{}, f.err
	}
	f.generated++
	f.requests = append(f.requests, req)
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
		Repositories:   map[string][]string{"ws": {"agentarchdev/agentarch"}},
		KeyTTL:         time.Minute,
		StartupTimeout: time.Minute,
		RunMeta:        newFakeRunMeta(),
	})
}

// fakeRunMeta is an in-memory runmeta.Recorder that records the order of
// writes and can fail the first write.
type fakeRunMeta struct {
	mu        sync.Mutex
	records   map[string]runmeta.Record
	calls     int
	err       error
	deleteErr error
	deleted   []string
	onRecord  func()
}

func newFakeRunMeta() *fakeRunMeta {
	return &fakeRunMeta{records: map[string]runmeta.Record{}}
}

func (f *fakeRunMeta) Record(_ context.Context, record runmeta.Record) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.onRecord != nil {
		f.onRecord()
	}
	if f.err != nil {
		return false, f.err
	}
	if _, exists := f.records[record.RunID]; exists {
		return false, nil
	}
	f.records[record.RunID] = record
	return true, nil
}

func (f *fakeRunMeta) Get(_ context.Context, runID string) (runmeta.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.records[runID]
	if !ok {
		return runmeta.Record{}, runmeta.ErrNotFound
	}
	return record, nil
}

func (f *fakeRunMeta) Delete(_ context.Context, runID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, runID)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.records, runID)
	return nil
}

func (f *fakeRunMeta) get(runID string) (runmeta.Record, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.records[runID]
	return record, ok
}

func (f *fakeRunMeta) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.records)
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

	t.Run("concurrent coding run is allowed", func(t *testing.T) {
		store := newFaultStore()
		ctx := context.Background()
		if _, err := store.MemoryStore.Create(ctx, runs.Run{
			ID: "run-active", WorkspaceID: "ws", Status: runs.StatusRunning,
			Definition: runs.AgentConfig{Name: "coder", Kind: factory.KindCoding},
		}, "other", "hash", func(context.Context) (string, error) { return "sk-x", nil }); err != nil {
			t.Fatalf("seed an active run: %v", err)
		}
		starter := &fakeStarter{}
		svc := newService(store, &fakeKeys{}, starter, testSnapshot(factory.KindCoding))
		if _, err := svc.Create(ctx, Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1"); err != nil {
			t.Fatalf("Create() beside an active run error = %v, want success", err)
		}
		if starter.calls != 1 {
			t.Fatalf("started %d workflows, want 1", starter.calls)
		}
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

func TestCodingRunWritesDurableMetadataBeforeStart(t *testing.T) {
	snapshot := codingSnapshot()
	snapshot.Settings.Board = &factory.BoardSettings{Provider: "github", ProjectNumber: "7"}
	store := runs.NewMemoryStore()
	rm := newFakeRunMeta()
	starter := &fakeStarter{}
	svc := newService(store, &fakeKeys{}, starter, snapshot)
	svc.deps.RunMeta = rm
	var startedBeforeMetadataWrite bool
	rm.onRecord = func() {
		// The starter must not have run yet: metadata is durable before start.
		startedBeforeMetadataWrite = starter.calls == 0
	}
	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "development", Role: "writer",
		ClaimID: "card-ws-1-PVTI_1", Attempt: 2, Parent: "card-ws-1-PVTI_1",
		ExternalRef: &runs.ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"},
		PlanSummary: strings.Repeat("p", runmeta.MaxPlanSummaryChars+20),
		TaskTitles:  []string{strings.Repeat("t", runmeta.MaxTaskTitleChars+20), "Run verify"},
		BriefDigest: strings.Repeat("d", runmeta.MaxBriefDigestChars+10),
		TurnReason:  strings.Repeat("r", runmeta.MaxTurnReasonChars+20),
	}, "k-meta", "h-meta")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if !startedBeforeMetadataWrite {
		t.Fatal("workflow started before the metadata record was written")
	}
	record, ok := rm.get(result.Creation.Run.ID)
	if !ok {
		t.Fatalf("no metadata record for run %s", result.Creation.Run.ID)
	}
	if record.Workspace != "ws" || record.Repository != "agentarchdev/agentarch" ||
		record.Agent != "coder" || record.Model != "test-model" ||
		record.Stage != "development" || record.Role != "writer" ||
		record.ClaimID != "card-ws-1-PVTI_1" || record.Attempt != 2 ||
		record.Parent != "card-ws-1-PVTI_1" || record.ConfigVersion != "v1" ||
		record.CardProvider != "github" || record.CardProject != "7" || record.CardItem != "PVTI_1" ||
		!record.CreatedAt.Equal(result.Creation.Run.CreatedAt) {
		t.Fatalf("metadata record = %+v, want the run's join fields", record)
	}
	if record.CardURL != "" {
		t.Fatalf("metadata card_url = %q, want empty at create (P4 resolves it by card refs)", record.CardURL)
	}
	if len([]rune(record.PlanSummary)) > runmeta.MaxPlanSummaryChars ||
		len([]rune(record.TurnReason)) > runmeta.MaxTurnReasonChars ||
		len([]rune(record.BriefDigest)) > runmeta.MaxBriefDigestChars ||
		len(record.TaskTitles) != 2 || len([]rune(record.TaskTitles[0])) > runmeta.MaxTaskTitleChars {
		t.Fatalf("plan context not bounded: %+v", record)
	}
	raw, _ := json.Marshal(record)
	if strings.Contains(string(raw), "sk-test") || strings.Contains(string(raw), "\"key\"") {
		t.Fatalf("metadata record leaked a credential: %s", raw)
	}
}

func TestShellRunDoesNotWriteRunMetadata(t *testing.T) {
	rm := newFakeRunMeta()
	svc := newService(runs.NewMemoryStore(), &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindShell))
	svc.deps.RunMeta = rm
	if _, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-shell-meta", "h"); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if rm.calls != 0 || rm.count() != 0 {
		t.Fatalf("shell run wrote metadata: calls=%d records=%d", rm.calls, rm.count())
	}
}

func TestMetadataWriteFailureCleansUpLikeAFailedStart(t *testing.T) {
	t.Run("revoke and discard succeed", func(t *testing.T) {
		store := newFaultStore()
		keys := &fakeKeys{}
		starter := &fakeStarter{}
		rm := newFakeRunMeta()
		rm.err = errors.New("apiserver unavailable")
		svc := newService(store, keys, starter, codingSnapshot())
		svc.deps.RunMeta = rm
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-meta-fail", "h-meta-fail")
		assertFacts(t, err, facts{recorded: true, kept: false, runID: true})
		var failure *Failure
		if !errors.As(err, &failure) {
			t.Fatalf("error = %v, want *Failure", err)
		}
		if failure.Outcome != "start_failed" || !strings.Contains(failure.Problem, "metadata") {
			t.Fatalf("failure = %+v, want start_failed and a metadata problem", failure)
		}
		if keys.deleted != 1 {
			t.Fatalf("revoked %d keys, want 1", keys.deleted)
		}
		if store.discarded != 1 {
			t.Fatalf("discarded %d run records, want 1", store.discarded)
		}
		if starter.calls != 0 {
			t.Fatalf("started %d workflows, want none", starter.calls)
		}
	})

	t.Run("revoke fails releases the idempotency record", func(t *testing.T) {
		store := newFaultStore()
		keys := &fakeKeys{}
		starter := &fakeStarter{}
		rm := newFakeRunMeta()
		rm.err = errors.New("apiserver unavailable")
		svc := newService(store, keys, starter, codingSnapshot())
		svc.deps.RunMeta = rm
		svc.deps.Keys = &failingDeleteKeys{fakeKeys: keys}
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-meta-fail-2", "h")
		assertFacts(t, err, facts{recorded: true, kept: true, runID: true})
		if store.released != 1 {
			t.Fatalf("released %d idempotency records, want 1", store.released)
		}
		if starter.calls != 0 {
			t.Fatalf("started %d workflows, want none", starter.calls)
		}
	})

	t.Run("discard fails keeps the run", func(t *testing.T) {
		store := newFaultStore()
		store.discardErr = errors.New("store unavailable")
		rm := newFakeRunMeta()
		rm.err = errors.New("apiserver unavailable")
		svc := newService(store, &fakeKeys{}, &fakeStarter{}, codingSnapshot())
		svc.deps.RunMeta = rm
		_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-meta-fail-3", "h")
		assertFacts(t, err, facts{recorded: true, kept: true, runID: true})
	})
}

func TestReplayEnsuresTheRunMetadataRecordExists(t *testing.T) {
	store := runs.NewMemoryStore()
	rm := newFakeRunMeta()
	svc := newService(store, &fakeKeys{}, &fakeStarter{}, codingSnapshot())
	svc.deps.RunMeta = rm
	req := Request{WorkspaceID: "ws", Agent: "coder", Stage: "development", Role: "writer"}
	first, err := svc.Create(context.Background(), req, "k-replay-meta", "hash")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if rm.count() != 1 {
		t.Fatalf("metadata records = %d, want 1", rm.count())
	}
	// A lost record is healed by the replay, and a present one is a duplicate.
	if err := rm.Delete(context.Background(), first.Creation.Run.ID); err != nil {
		t.Fatalf("delete metadata: %v", err)
	}
	replayed, err := svc.Create(context.Background(), req, "k-replay-meta", "hash")
	if err != nil {
		t.Fatalf("replayed Create() unexpected error: %v", err)
	}
	if !replayed.Creation.Replayed || replayed.Outcome != "replayed" {
		t.Fatalf("replay result = %+v, want replayed", replayed)
	}
	if _, ok := rm.get(first.Creation.Run.ID); !ok {
		t.Fatal("replay did not restore the missing metadata record")
	}
	if rm.calls != 2 {
		t.Fatalf("metadata Record calls = %d, want 2 (create + ensuring replay)", rm.calls)
	}
}

func TestReplayMetadataFailureLeavesTheExistingRunAlone(t *testing.T) {
	store := newFaultStore()
	rm := newFakeRunMeta()
	svc := newService(store, &fakeKeys{}, &fakeStarter{}, codingSnapshot())
	svc.deps.RunMeta = rm
	req := Request{WorkspaceID: "ws", Agent: "coder"}
	first, err := svc.Create(context.Background(), req, "k-replay-fail", "hash")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	rm.err = errors.New("apiserver unavailable")
	_, err = svc.Create(context.Background(), req, "k-replay-fail", "hash")
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("replay error = %v, want *Failure", err)
	}
	if failure.Recorded != true || failure.Kept != true || failure.RunID != first.Creation.Run.ID {
		t.Fatalf("replay failure facts = %+v, want the existing run kept", failure)
	}
	if store.discarded != 0 || store.released != 0 {
		t.Fatalf("replay failure cleaned up the run: discarded=%d released=%d", store.discarded, store.released)
	}
}

func TestStartFailureDeletesTheMetadataWhenTheRunIsDiscarded(t *testing.T) {
	store := runs.NewMemoryStore()
	rm := newFakeRunMeta()
	starter := &fakeStarter{err: errors.New("temporal unavailable")}
	svc := newService(store, &fakeKeys{}, starter, codingSnapshot())
	svc.deps.RunMeta = rm
	_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-start-fail-meta", "h")
	assertFacts(t, err, facts{recorded: true, kept: false, runID: true, mayHaveStarted: true})
	if rm.count() != 0 || len(rm.deleted) != 1 {
		t.Fatalf("metadata after discarded start: records=%d deleted=%v", rm.count(), rm.deleted)
	}
}

func TestCreatePinsRequiredChecksInStartRequest(t *testing.T) {
	snapshot := testSnapshot(factory.KindShell)
	snapshot.Settings.Checks = &factory.WorkspaceChecks{RequiredChecks: []string{"unit", "lint"}}
	starter := &fakeStarter{}
	svc := newService(runs.NewMemoryStore(), &fakeKeys{}, starter, snapshot)
	if _, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-required-checks", "h"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(starter.starts) != 1 || strings.Join(starter.starts[0].RequiredChecks, ",") != "unit,lint" {
		t.Fatalf("StartRequest.RequiredChecks = %+v, want unit,lint", starter.starts)
	}
}

type noQueueStore struct{ inner *faultStore }

func (s *noQueueStore) Replay(ctx context.Context, key, hash string) (runs.Creation, bool, error) {
	return s.inner.Replay(ctx, key, hash)
}
func (s *noQueueStore) Create(
	ctx context.Context, r runs.Run, key, hash string, mint func(context.Context) (string, error),
) (runs.Creation, error) {
	return s.inner.Create(ctx, r, key, hash, mint)
}
func (s *noQueueStore) Get(ctx context.Context, id string) (runs.Run, error) {
	return s.inner.Get(ctx, id)
}
func (s *noQueueStore) All(ctx context.Context) ([]runs.Run, error) { return s.inner.All(ctx) }
func (s *noQueueStore) Update(ctx context.Context, r runs.Run) error {
	return s.inner.Update(ctx, r)
}
func (s *noQueueStore) Key(ctx context.Context, id string) (string, error) {
	return s.inner.Key(ctx, id)
}
func (s *noQueueStore) Discard(ctx context.Context, id, key string) error {
	return s.inner.Discard(ctx, id, key)
}
func (s *noQueueStore) ReleaseIdempotency(ctx context.Context, id, key string) error {
	return s.inner.ReleaseIdempotency(ctx, id, key)
}

func TestCreateQueuesWhenConcurrencyCapIsFull(t *testing.T) {
	store := newFaultStore()
	store.createErr = &runs.ConcurrencyLimitError{
		Scope: runs.ConcurrencyScopeWorkspace, Live: 2, Limit: 2, Kind: "coding",
	}
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	svc := newService(store, keys, starter, testSnapshot(factory.KindShell))
	result, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-limit", "h")
	if err != nil {
		t.Fatalf("Create error = %v, want queued run", err)
	}
	if result.Outcome != "queued" || result.Creation.Run.Status != runs.StatusQueued ||
		result.Creation.Key != "" || result.Creation.Run.Queued == nil {
		t.Fatalf("result = %+v, want queued run with dispatch payload", result)
	}
	if len(starter.starts) != 0 {
		t.Fatalf("workflow starts = %d, want none for queued run", len(starter.starts))
	}

}

func TestCreateConcurrencyRefusalWhenStoreCannotQueue(t *testing.T) {
	store := &noQueueStore{inner: newFaultStore()}
	store.inner.createErr = &runs.ConcurrencyLimitError{
		Scope: runs.ConcurrencyScopeWorkspace, Live: 2, Limit: 2, Kind: "coding",
	}
	svc := newService(store, &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindShell))
	_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-limit-nq", "h")
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("Create error = %v, want *Failure", err)
	}
	if failure.Status != 409 || failure.Outcome != "workspace_concurrency_limit" || !failure.Refused || failure.Recorded {
		t.Fatalf("failure = %+v, want 409 workspace_concurrency_limit refusal with no stored run", failure)
	}
}

func TestFailedStartReportsMetadataRetainedWhenDeleteFails(t *testing.T) {
	store := runs.NewMemoryStore()
	rm := newFakeRunMeta()
	rm.deleteErr = errors.New("apiserver unavailable")
	starter := &fakeStarter{err: errors.New("temporal unavailable")}
	svc := newService(store, &fakeKeys{}, starter, codingSnapshot())
	svc.deps.RunMeta = rm
	_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-start-fail-meta-delete", "h")
	assertFacts(t, err, facts{recorded: true, kept: true, runID: true, mayHaveStarted: true})
	if rm.count() != 1 || len(rm.deleted) != 1 {
		t.Fatalf("metadata after failed delete: records=%d deleted=%v, want one retained record and one delete attempt", rm.count(), rm.deleted)
	}
}
