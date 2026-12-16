package runcreate

import (
	"context"
	"testing"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func TestCreatePropagatesResolvedPrincipal(t *testing.T) {
	member := principal.Principal{
		Kind: principal.KindMember, ID: "alice", Login: "alice",
		ActorType: "User", Resolution: principal.ResolutionMemberLogin,
	}
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{}
	decisions := &fakeDecisions{}
	snapshot := codingSnapshot()
	snapshot.Settings.Board = &factory.BoardSettings{Provider: "github", ProjectNumber: "7"}
	svc := newService(store, keys, starter, snapshot)
	svc.deps.Claims = claims
	svc.deps.Decisions = decisions
	rm := newFakeRunMeta()
	svc.deps.RunMeta = rm

	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", ExternalRef: externalRef(), RequestedBy: member,
	}, "k-member", "h-member")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	run := result.Creation.Run
	if run.RequestedBy != member {
		t.Fatalf("run.RequestedBy = %+v, want %+v", run.RequestedBy, member)
	}
	if len(keys.requests) != 1 || keys.requests[0].UserID != "alice" {
		t.Fatalf("key requests = %+v, want UserID alice", keys.requests)
	}
	if len(starter.starts) != 1 || starter.starts[0].Run.RequestedBy != member {
		t.Fatalf("start request = %+v, want member principal", starter.starts)
	}
	record, ok := rm.get(run.ID)
	if !ok || record.RequestedBy != member {
		t.Fatalf("runmeta record = %+v ok=%v, want RequestedBy %+v", record.RequestedBy, ok, member)
	}
	if len(claims.acquires) != 1 {
		t.Fatalf("acquire calls = %d, want one", len(claims.acquires))
	}
	acq := claims.acquires[0].Requester
	if acq.Kind != member.Kind {
		t.Fatalf("acquire requester = %+v", acq)
	}
	if acq.ID != "alice" || acq.Login != "alice" || acq.ActorType != "User" ||
		acq.Resolution != principal.ResolutionMemberLogin {
		t.Fatalf("acquire requester = %+v, want member alice", acq)
	}
	found := 0
	for _, entry := range decisions.entries {
		if entry.Kind != "run_started" && entry.Kind != "stage_started" {
			continue
		}
		found++
		if entry.ActorKind != member.Kind || entry.ActorID != "alice" ||
			entry.ActorLogin != "alice" || entry.ActorType != "User" ||
			entry.ActorResolution != principal.ResolutionMemberLogin {
			t.Fatalf("ledger entry actor = %+v, want member alice", entry)
		}
	}
	if found == 0 {
		t.Fatalf("ledger entries = %+v, want started decisions", decisions.entries)
	}
}

func TestCreateAttributesOIDCPrincipal(t *testing.T) {
	oidc := principal.Authenticated("subject-42", "alice", "alice@example.test", "Alice Example")
	store := runs.NewMemoryStore()
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	claims := &fakeClaims{}
	decisions := &fakeDecisions{}
	snapshot := codingSnapshot()
	snapshot.Settings.Board = &factory.BoardSettings{Provider: "github", ProjectNumber: "7"}
	svc := newService(store, keys, starter, snapshot)
	svc.deps.Claims = claims
	svc.deps.Decisions = decisions
	rm := newFakeRunMeta()
	svc.deps.RunMeta = rm

	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", ExternalRef: externalRef(), RequestedBy: oidc,
	}, "k-oidc", "h-oidc")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	run := result.Creation.Run
	if run.RequestedBy != oidc {
		t.Fatalf("run.RequestedBy = %+v, want %+v", run.RequestedBy, oidc)
	}
	if len(starter.starts) != 1 || starter.starts[0].Run.RequestedBy != oidc {
		t.Fatalf("start request = %+v, want OIDC principal", starter.starts)
	}
	record, ok := rm.get(run.ID)
	if !ok || record.RequestedBy != oidc {
		t.Fatalf("runmeta record = %+v ok=%v, want OIDC principal", record.RequestedBy, ok)
	}
	if err := record.Validate(); err != nil {
		t.Fatalf("runmeta OIDC record Validate() = %v", err)
	}
	found := 0
	for _, entry := range decisions.entries {
		if entry.Kind != "run_started" && entry.Kind != "stage_started" {
			continue
		}
		found++
		if entry.ActorKind != principal.KindUser || entry.ActorID != "subject-42" ||
			entry.ActorLogin != "alice" || entry.ActorType != principal.ActorUser ||
			entry.ActorResolution != principal.ResolutionOIDC {
			t.Fatalf("ledger entry actor = %+v, want OIDC principal", entry)
		}
	}
	if found == 0 {
		t.Fatalf("ledger entries = %+v, want started decisions", decisions.entries)
	}
}

func TestCreateAttributesOIDCDirectAPIRunInLedger(t *testing.T) {
	oidc := principal.Authenticated("subject-42", "alice", "alice@example.test", "Alice Example")
	keys := &fakeKeys{}
	starter := &fakeStarter{}
	decisions := &fakeDecisions{}
	svc := newService(runs.NewMemoryStore(), keys, starter, testSnapshot("shell"))
	svc.deps.Decisions = decisions

	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", RequestedBy: oidc,
	}, "k-oidc-direct", "h-oidc-direct")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if result.Creation.Run.RequestedBy != oidc {
		t.Fatalf("run.RequestedBy = %+v, want %+v", result.Creation.Run.RequestedBy, oidc)
	}
	var started *ledger.Entry
	for i := range decisions.entries {
		if decisions.entries[i].Kind == "run_started" {
			started = &decisions.entries[i]
			break
		}
	}
	if started == nil {
		t.Fatalf("decisions = %+v, want a run_started entry", decisions.entries)
	}
	if started.ActorKind != principal.KindUser || started.ActorID != "subject-42" ||
		started.ActorLogin != "alice" || started.ActorType != principal.ActorUser ||
		started.ActorResolution != principal.ResolutionOIDC {
		t.Fatalf("run_started actor = %+v, want the OIDC principal", started)
	}
}

func TestCreateDefaultsToAPIRequestAndLegacyRequester(t *testing.T) {
	t.Run("api request", func(t *testing.T) {
		keys := &fakeKeys{}
		svc := newService(runs.NewMemoryStore(), keys, &fakeStarter{}, testSnapshot("shell"))
		result, err := svc.Create(context.Background(), Request{WorkspaceID: "ws", Agent: "coder"}, "k-api", "h-api")
		if err != nil {
			t.Fatalf("Create() unexpected error: %v", err)
		}
		want := principal.APIRequest("ws")
		if result.Creation.Run.RequestedBy != want {
			t.Fatalf("RequestedBy = %+v, want %+v", result.Creation.Run.RequestedBy, want)
		}
		if len(keys.requests) != 1 || keys.requests[0].UserID != "ws" {
			t.Fatalf("key requests = %+v, want UserID ws", keys.requests)
		}
	})

	t.Run("legacy requester", func(t *testing.T) {
		keys := &fakeKeys{}
		starter := &fakeStarter{}
		svc := newService(runs.NewMemoryStore(), keys, starter, testSnapshot("shell"))
		result, err := svc.Create(context.Background(), Request{
			WorkspaceID: "ws", Agent: "coder",
			Requester: cardclaim.Requester{
				Kind: principal.KindMember, ID: "bob", Login: "bob",
				ActorType: "User", Resolution: principal.ResolutionMemberLogin,
			},
		}, "k-legacy", "h-legacy")
		if err != nil {
			t.Fatalf("Create() unexpected error: %v", err)
		}
		got := result.Creation.Run.RequestedBy
		if got.Kind != principal.KindMember || got.ID != "bob" || got.Login != "bob" ||
			got.Resolution != principal.ResolutionMemberLogin {
			t.Fatalf("RequestedBy = %+v, want legacy requester bob", got)
		}
		if len(keys.requests) != 1 || keys.requests[0].UserID != "bob" {
			t.Fatalf("key requests = %+v, want UserID bob", keys.requests)
		}
		if starter.starts[0].Run.RequestedBy != got {
			t.Fatalf("start request RequestedBy = %+v, want %+v", starter.starts[0].Run.RequestedBy, got)
		}
	})
}
