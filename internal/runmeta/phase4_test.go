package runmeta

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/agentarchdev/agentarch/internal/principal"
)

func TestRecordRoundTripsRequestedBy(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	record := validRecord("run-p", now)
	record.RequestedBy = principal.Principal{
		Kind: principal.KindMember, ID: "alice", Login: "alice",
		ActorType: "User", Resolution: principal.ResolutionMemberLogin,
		Email: "alice@example.test", DisplayName: "Alice Example",
	}
	if _, err := recorder.Record(context.Background(), record); err != nil {
		t.Fatalf("Record(): %v", err)
	}
	got, err := recorder.Get(context.Background(), "run-p")
	if err != nil {
		t.Fatalf("Get(): %v", err)
	}
	if got.RequestedBy != record.RequestedBy {
		t.Fatalf("RequestedBy = %+v, want %+v", got.RequestedBy, record.RequestedBy)
	}
}

func TestRecordRejectsOverlongRequestedByFields(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name  string
		field string
	}{
		{name: "kind", field: "kind"},
		{name: "id", field: "id"},
		{name: "login", field: "login"},
		{name: "actor type", field: "actor_type"},
		{name: "resolution", field: "resolution"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record := validRecord("run-bad", now)
			record.RequestedBy = principal.Principal{
				Kind: "member", ID: "alice", Login: "alice", ActorType: "User",
				Resolution: principal.ResolutionMemberLogin,
			}
			switch tt.field {
			case "kind":
				record.RequestedBy.Kind = strings.Repeat("k", 65)
			case "id":
				record.RequestedBy.ID = strings.Repeat("i", 129)
			case "login":
				record.RequestedBy.Login = strings.Repeat("l", 129)
			case "actor_type":
				record.RequestedBy.ActorType = strings.Repeat("t", 65)
			case "resolution":
				record.RequestedBy.Resolution = strings.Repeat("r", 65)
			}
			if err := record.Validate(); err == nil {
				t.Fatalf("Validate() accepted an overlong %s", tt.field)
			}
		})
	}
}
