package specialistschedule

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/specialistworkflow"
)

type fakeProvider struct{ snapshot factory.Snapshot }

func (f fakeProvider) Current(context.Context, string) (factory.Snapshot, error) {
	return f.snapshot, nil
}

type fakeRefs struct {
	head  string
	calls []string
}

func (f *fakeRefs) CommitHead(_ context.Context, workspace, repository, ref string) (string, error) {
	f.calls = append(f.calls, workspace+"/"+repository+"@"+ref)
	return f.head, nil
}

type fakeStarter struct {
	reqs []specialistworkflow.ScheduleRequest
}

func (f *fakeStarter) StartSchedule(_ context.Context, req specialistworkflow.ScheduleRequest) (string, error) {
	f.reqs = append(f.reqs, req)
	return "wf-schedule", nil
}

func TestScheduleStartsOncePerSlotAndAgainNextSlot(t *testing.T) {
	base := time.Date(2026, 12, 28, 10, 20, 0, 0, time.UTC)
	provider := fakeProvider{snapshot: factory.Snapshot{
		Workspace: "ws", Version: "v1",
		Workflows: map[string]factory.Workflow{
			"scan": {
				Name: "scan", Agents: []string{"verifier"},
				Outputs: factory.WorkflowOutputs{GateEvidence: true},
				Triggers: []factory.WorkflowTrigger{{
					On: factory.WorkflowTriggerSchedule, Mode: factory.WorkflowTriggerModeAdvisory,
					Every: "24h", Repository: "Owner/Repo", Ref: "main",
				}},
			},
		},
	}}
	refs := &fakeRefs{head: "abcdef"}
	starter := &fakeStarter{}
	now := base
	r := New(Config{
		Workspaces: []string{"ws"}, Factory: provider, Refs: refs, Starter: starter,
		Repositories: map[string][]string{"ws": {"owner/repo"}},
		Now:          func() time.Time { return now },
	})
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce() unexpected error: %v", err)
	}
	if len(starter.reqs) != 1 {
		t.Fatalf("starts = %d, want 1", len(starter.reqs))
	}
	req := starter.reqs[0]
	if req.Workspace != "ws" || req.Workflow != "scan" || req.WorkflowVersion != "v1" ||
		req.Repository != "owner/repo" || req.Ref != "main" || req.HeadSHA != "abcdef" || req.Slot == "" {
		t.Fatalf("request = %+v", req)
	}
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce(same slot) unexpected error: %v", err)
	}
	if len(starter.reqs) != 1 {
		t.Fatalf("starts = %d, want same-slot dedupe", len(starter.reqs))
	}
	now = base.Add(24 * time.Hour)
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce(next slot) unexpected error: %v", err)
	}
	if len(starter.reqs) != 2 || starter.reqs[1].Slot == starter.reqs[0].Slot {
		t.Fatalf("starts = %+v, want a new slot", starter.reqs)
	}
	if len(refs.calls) != 2 {
		t.Fatalf("ref reads = %v, want two slots", refs.calls)
	}
}

func TestScheduleSkipsRepositoryOutsideAllowlist(t *testing.T) {
	base := time.Date(2026, 12, 28, 10, 20, 0, 0, time.UTC)
	provider := fakeProvider{snapshot: factory.Snapshot{
		Workspace: "ws", Version: "v1",
		Workflows: map[string]factory.Workflow{
			"scan": {
				Name: "scan",
				Triggers: []factory.WorkflowTrigger{{
					On: factory.WorkflowTriggerSchedule, Mode: factory.WorkflowTriggerModeAdvisory,
					Every: "24h", Repository: "other/repo",
				}},
			},
		},
	}}
	refs := &fakeRefs{head: "abcdef"}
	starter := &fakeStarter{}
	r := New(Config{
		Workspaces: []string{"ws"}, Factory: provider, Refs: refs, Starter: starter,
		Repositories: map[string][]string{"ws": {"owner/repo"}},
		Now:          func() time.Time { return base },
	})
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce() unexpected error: %v", err)
	}
	if len(starter.reqs) != 0 || len(refs.calls) != 0 {
		t.Fatalf("started/read for disallowed repo: %+v %+v", starter.reqs, refs.calls)
	}
}
