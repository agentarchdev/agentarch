package runcreate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func queuedRunForTest(id string, limits runs.ConcurrencyLimits) runs.Run {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	return runs.Run{
		ID: id, WorkspaceID: "ws", Repository: "owner/repo", Agent: "coder", Model: "m",
		Status:   runs.StatusPending,
		KeyAlias: "run-" + id, BudgetUSD: 1, TimeoutSeconds: 60,
		Definition: runs.AgentConfig{Name: "coder", Kind: "coding"},
		CreatedAt:  now, UpdatedAt: now,
		Queued: &runs.QueuedDispatch{
			Namespace: "control-plane", Timeout: time.Minute, KeyDuration: 2 * time.Minute,
			Concurrency: limits,
		},
	}
}

func TestDispatchQueuedStartsQueuedRunAndClearsQueue(t *testing.T) {
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	svc := &Service{deps: Deps{Store: store, Keys: keys, Workflow: starter}}
	run := queuedRunForTest("run-queue-1", runs.ConcurrencyLimits{})
	if _, err := store.Queue(context.Background(), run, "idem-q1", "h"); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	started, err := svc.DispatchQueued(context.Background())
	if err != nil || started != 1 {
		t.Fatalf("DispatchQueued = %d, %v; want 1", started, err)
	}
	if len(starter.starts) != 1 || starter.starts[0].Run.ID != run.ID ||
		starter.starts[0].Run.Status != runs.StatusPending ||
		starter.starts[0].Namespace != "control-plane" {
		t.Fatalf("starts = %+v, want one pending start", starter.starts)
	}
	got, err := store.Get(context.Background(), run.ID)
	if err != nil || got.Status != runs.StatusPending || got.Queued != nil {
		t.Fatalf("stored run = %+v, %v; want pending without queued payload", got, err)
	}
	remaining, _ := store.ListQueued(context.Background())
	if len(remaining) != 0 {
		t.Fatalf("queued remaining = %+v, want none", remaining)
	}
	if keys.generated != 1 || keys.deleted != 0 {
		t.Fatalf("keys generated=%d deleted=%d, want 1/0", keys.generated, keys.deleted)
	}
}

func TestDispatchQueuedWaitsForConcurrencySlotAndRevokesUnusedKey(t *testing.T) {
	store := runs.NewMemoryStore()
	limits := runs.ConcurrencyLimits{MaxRuns: 1}
	active := queuedRunForTest("run-active", limits)
	active.Queued = nil
	if _, err := store.Create(context.Background(), active, "idem-active", "h",
		func(context.Context) (string, error) { return "sk-active", nil }); err != nil {
		t.Fatalf("Create active: %v", err)
	}
	queued := queuedRunForTest("run-queued", limits)
	if _, err := store.Queue(context.Background(), queued, "idem-queued", "h"); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	svc := &Service{deps: Deps{Store: store, Keys: keys, Workflow: starter}}
	started, err := svc.DispatchQueued(context.Background())
	if err != nil || started != 0 {
		t.Fatalf("DispatchQueued with full workspace = %d, %v; want 0", started, err)
	}
	if len(starter.starts) != 0 || keys.generated != 0 || keys.deleted != 0 {
		t.Fatalf("starts=%d keys generated=%d deleted=%d, want 0/0/0 (blocked runs do not mint)",
			len(starter.starts), keys.generated, keys.deleted)
	}
	remaining, _ := store.ListQueued(context.Background())
	if len(remaining) != 1 || remaining[0].ID != queued.ID {
		t.Fatalf("queued remaining = %+v, want the queued run", remaining)
	}

	active.Status = runs.StatusFailed
	if err := store.Update(context.Background(), active); err != nil {
		t.Fatal(err)
	}
	started, err = svc.DispatchQueued(context.Background())
	if err != nil || started != 1 {
		t.Fatalf("DispatchQueued after slot free = %d, %v; want 1", started, err)
	}
	if len(starter.starts) != 1 || starter.starts[0].Run.ID != queued.ID {
		t.Fatalf("starts = %+v, want queued run started", starter.starts)
	}
}

func TestDispatchQueuedFailsRunWhenWorkflowCannotStart(t *testing.T) {
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{err: errors.New("temporal unavailable")}
	svc := &Service{deps: Deps{Store: store, Keys: keys, Workflow: starter}}
	run := queuedRunForTest("run-queue-fail", runs.ConcurrencyLimits{})
	if _, err := store.Queue(context.Background(), run, "idem-qfail", "h"); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	started, err := svc.DispatchQueued(context.Background())
	if err != nil || started != 0 {
		t.Fatalf("DispatchQueued = %d, %v; want 0", started, err)
	}
	got, err := store.Get(context.Background(), run.ID)
	if err != nil || got.Status != runs.StatusFailed || got.Queued == nil || got.Error == nil {
		t.Fatalf("stored run = %+v, %v; want failed with error and no-workflow marker", got, err)
	}
	if keys.generated != 1 || keys.deleted != 1 {
		t.Fatalf("keys generated=%d deleted=%d, want key revoked after start failed", keys.generated, keys.deleted)
	}
	remaining, _ := store.ListQueued(context.Background())
	if len(remaining) != 0 {
		t.Fatalf("queued remaining = %+v, want none", remaining)
	}
}

func TestDispatchQueuedFailsRunWithStaleClaim(t *testing.T) {
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &staleClaimStore{}
	svc := &Service{deps: Deps{Store: store, Keys: keys, Workflow: starter, Claims: claims}}
	run := queuedRunForTest("run-queue-stale", runs.ConcurrencyLimits{})
	run.Queued.CardKey = "card-ws-7-item"
	run.Queued.FencingToken = 3
	if _, err := store.Queue(context.Background(), run, "idem-qstale", "h"); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	started, err := svc.DispatchQueued(context.Background())
	if err != nil || started != 0 {
		t.Fatalf("DispatchQueued = %d, %v; want 0", started, err)
	}
	got, err := store.Get(context.Background(), run.ID)
	if err != nil || got.Status != runs.StatusFailed || got.Error == nil ||
		!strings.Contains(*got.Error, "card_claim_stale") {
		t.Fatalf("stored run = %+v, %v; want failed card_claim_stale", got, err)
	}
	if keys.generated != 0 || len(starter.starts) != 0 {
		t.Fatalf("keys generated=%d starts=%d, want no key and no workflow", keys.generated, len(starter.starts))
	}
	if !claims.ended[run.ID] {
		t.Fatalf("claim run %s was not ended", run.ID)
	}
}

type staleClaimStore struct {
	ended map[string]bool
}

func (s *staleClaimStore) Acquire(context.Context, cardclaim.AcquireRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, errors.New("not used")
}
func (s *staleClaimStore) Renew(context.Context, cardclaim.RenewRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, errors.New("not used")
}
func (s *staleClaimStore) Release(context.Context, cardclaim.ReleaseRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, errors.New("not used")
}
func (s *staleClaimStore) Verify(context.Context, cardclaim.VerifyRequest) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, cardclaim.ErrStale
}
func (s *staleClaimStore) LinkRun(context.Context, cardclaim.RunLink, int) (cardclaim.Claim, error) {
	return cardclaim.Claim{}, errors.New("not used")
}
func (s *staleClaimStore) EndRun(_ context.Context, runID string) error {
	if s.ended == nil {
		s.ended = map[string]bool{}
	}
	s.ended[runID] = true
	return nil
}
func (s *staleClaimStore) LinkPullRequest(context.Context, cardclaim.PullRequestLink) error {
	return errors.New("not used")
}
func (s *staleClaimStore) LiveRuns(context.Context, string) (int, error) { return 0, nil }
func (s *staleClaimStore) LinkIssue(context.Context, cardclaim.IssueLink) error {
	return errors.New("not used")
}
func (s *staleClaimStore) LookupIssue(context.Context, string) (cardclaim.IssueLink, bool, error) {
	return cardclaim.IssueLink{}, false, nil
}

func TestDispatchQueuedPublishesQueueMetricsAndDispatchDecision(t *testing.T) {
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	metricSet := metrics.New()
	decisions := &fakeDecisions{}
	svc := &Service{deps: Deps{
		Store: store, Keys: keys, Workflow: starter, Metrics: metricSet, Decisions: decisions,
	}}
	run := queuedRunForTest("run-queue-metric", runs.ConcurrencyLimits{})
	run.CreatedAt = time.Now().UTC().Add(-30 * time.Second)
	if _, err := store.Queue(context.Background(), run, "idem-qmetric", "h"); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	started, err := svc.DispatchQueued(context.Background())
	if err != nil || started != 1 {
		t.Fatalf("DispatchQueued = %d, %v; want 1", started, err)
	}
	var decided bool
	for _, entry := range decisions.entries {
		if entry.Kind == "queue_dispatched" && entry.RunID == run.ID {
			decided = true
			if wait := entry.Outcome.(map[string]any)["wait_seconds"].(float64); wait < 30 {
				t.Fatalf("queue wait = %v, want >= 30", wait)
			}
		}
	}
	if !decided {
		t.Fatalf("decisions = %+v, want queue_dispatched", decisions.entries)
	}
	families, err := metricSet.Gatherer().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	foundDepth, foundWait := false, false
	for _, family := range families {
		switch family.GetName() {
		case "agentarch_run_queue_depth":
			foundDepth = true
			if got := family.GetMetric()[0].GetGauge().GetValue(); got != 0 {
				t.Fatalf("queue depth = %v, want 0 after dispatch", got)
			}
		case "agentarch_run_queue_wait_seconds":
			foundWait = true
			if got := family.GetMetric()[0].GetHistogram().GetSampleCount(); got != 1 {
				t.Fatalf("queue wait samples = %d, want 1", got)
			}
		}
	}
	if !foundDepth || !foundWait {
		t.Fatalf("queue metrics missing: depth=%v wait=%v", foundDepth, foundWait)
	}
}
