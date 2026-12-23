package runcreate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func TestCreateAllowsConcurrentCodingRunsOnDifferentRepositories(t *testing.T) {
	store := newFaultStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	meta := newFakeRunMeta()
	svc := newService(store, keys, starter, testSnapshot(factory.KindCoding))
	svc.deps.Repositories = map[string][]string{
		"ws": {"acme/one", "acme/two"},
	}
	svc.deps.RunMeta = meta
	ctx := context.Background()

	first, err := svc.Create(ctx, Request{
		WorkspaceID: "ws", Agent: "coder", Repository: "acme/one",
	}, "k1", "h1")
	if err != nil || first.Outcome != "created" {
		t.Fatalf("first Create() = %+v, %v; want created", first, err)
	}
	second, err := svc.Create(ctx, Request{
		WorkspaceID: "ws", Agent: "coder", Repository: "acme/two",
	}, "k2", "h2")
	if err != nil || second.Outcome != "created" {
		t.Fatalf("second Create() = %+v, %v; want created on the other repository", second, err)
	}
	if len(starter.starts) != 2 ||
		starter.starts[0].Repository != "acme/one" ||
		starter.starts[1].Repository != "acme/two" {
		t.Fatalf("workflow starts = %+v, want one per repository", starter.starts)
	}
	if record, ok := meta.get(first.Creation.Run.ID); !ok || record.Repository != "acme/one" {
		t.Fatalf("first run metadata = %+v, %v; want repository acme/one", record, ok)
	}
	if record, ok := meta.get(second.Creation.Run.ID); !ok || record.Repository != "acme/two" {
		t.Fatalf("second run metadata = %+v, %v; want repository acme/two", record, ok)
	}

	// A second card may run on the same repository at the same time.
	third, err := svc.Create(ctx, Request{
		WorkspaceID: "ws", Agent: "coder", Repository: "acme/one",
	}, "k3", "h3")
	if err != nil || third.Outcome != "created" {
		t.Fatalf("third Create() = %+v, %v; want a concurrent run on acme/one", third, err)
	}
	if len(starter.starts) != 3 {
		t.Fatalf("workflow starts = %d, want 3", len(starter.starts))
	}

	_, err = svc.Create(ctx, Request{
		WorkspaceID: "ws", Agent: "coder", Repository: "acme/three",
	}, "k4", "h4")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 422 || !strings.Contains(failure.Error(), "allowed repositories") {
		t.Fatalf("unlisted repository error = %v, want a 422 allowlist refusal", err)
	}
}

func TestCreateRequiresRepositoryWhenWorkspaceAllowsSeveral(t *testing.T) {
	svc := newService(newFaultStore(), &fakeKeys{}, &fakeStarter{}, testSnapshot(factory.KindCoding))
	svc.deps.Repositories = map[string][]string{"ws": {"acme/one", "acme/two"}}
	_, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k1", "h1")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 422 ||
		!strings.Contains(failure.Error(), "allows multiple repositories") {
		t.Fatalf("Create() error = %v, want a 422 asking for the repository", err)
	}
}

func TestCreateAllowsConcurrentCodingRunsOnOneRepository(t *testing.T) {
	store := newFaultStore()
	ctx := context.Background()
	if _, err := store.MemoryStore.Create(ctx, runs.Run{
		ID: "run-active", WorkspaceID: "ws", Status: runs.StatusRunning,
		Definition: runs.AgentConfig{Name: "coder", Kind: factory.KindCoding},
	}, "seed", "hash", func(context.Context) (string, error) { return "sk-x", nil }); err != nil {
		t.Fatalf("seed active run: %v", err)
	}
	starter := &fakeStarter{}
	svc := newService(store, &fakeKeys{}, starter, testSnapshot(factory.KindCoding))

	if _, err := svc.Create(ctx, Request{
		WorkspaceID: "ws", Agent: "coder",
	}, "k2", "h2"); err != nil {
		t.Fatalf("Create() beside an active run error = %v, want it allowed", err)
	}
	if len(starter.starts) != 1 {
		t.Fatalf("workflow starts = %d, want 1", len(starter.starts))
	}
}
