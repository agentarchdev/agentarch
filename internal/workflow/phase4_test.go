package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func TestInputFromRequestCarriesRequestedBy(t *testing.T) {
	member := principal.Principal{
		Kind: principal.KindMember, ID: "alice", Login: "alice",
		ActorType: "User", Resolution: principal.ResolutionMemberLogin,
	}
	in := InputFromRequest(runs.StartRequest{
		Run: runs.Run{
			ID: "run-1", WorkspaceID: "ws-1", Agent: "coder", Model: "m",
			RequestedBy: member,
		},
		Namespace: "control-plane",
		Timeout:   time.Minute,
	})
	if in.RequestedBy != member {
		t.Fatalf("input RequestedBy = %+v, want %+v", in.RequestedBy, member)
	}
	if in.run().RequestedBy != member {
		t.Fatalf("state run RequestedBy = %+v, want %+v", in.run().RequestedBy, member)
	}
}

func TestCreateRunSignsRequesterClaims(t *testing.T) {
	env := newTestEnv(t)
	in := testInput()
	in.RequestedBy = principal.Principal{
		Kind: principal.KindMember, ID: "alice", Login: "alice",
		ActorType: "User", Resolution: principal.ResolutionMemberLogin,
	}
	if _, err := env.activities.CreateRun(context.Background(), in); err != nil {
		t.Fatalf("CreateRun() unexpected error: %v", err)
	}
	requests := env.claims.requests()
	if len(requests) != 1 {
		t.Fatalf("signed claims = %d, want 1", len(requests))
	}
	got := requests[0]
	if got.RequesterKind != principal.KindMember || got.RequesterID != "alice" ||
		got.RequesterLogin != "alice" || got.RequesterActorType != "User" ||
		got.RequesterResolution != principal.ResolutionMemberLogin {
		t.Fatalf("requester claims = %+v", got)
	}
	if got.RunID != testRunID {
		t.Fatalf("subject claims changed: run_id=%q", got.RunID)
	}
}
