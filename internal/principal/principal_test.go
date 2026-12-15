package principal

import (
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
)

func testMembers() factory.MemberDirectory {
	return factory.MemberDirectory{Members: []factory.Member{{
		ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"Alice", "alice-old"},
	}}}
}

func TestResolveCoversEveryCaseCaseInsensitively(t *testing.T) {
	members := testMembers()
	tests := []struct {
		name       string
		login      string
		actorType  string
		wantKind   string
		wantID     string
		wantLogin  string
		wantType   string
		resolution string
	}{
		{name: "member login", login: "ALICE-OLD", actorType: "user", wantKind: KindMember, wantID: "alice", wantLogin: "ALICE-OLD", wantType: "User", resolution: ResolutionMemberLogin},
		{name: "unknown user", login: "carol", actorType: "USER", wantKind: KindWorkspace, wantID: "ws-1", wantLogin: "carol", wantType: "User", resolution: ResolutionUnknownUser},
		{name: "bot", login: "deploy[bot]", actorType: "BOT", wantKind: KindService, wantID: "bot:deploy[bot]", wantLogin: "deploy[bot]", wantType: "Bot", resolution: ResolutionNonUserActor},
		{name: "organization", login: "Acme", actorType: "Organization", wantKind: KindService, wantID: "organization:acme", wantLogin: "Acme", wantType: "Organization", resolution: ResolutionNonUserActor},
		{name: "mannequin", login: "ghost", actorType: "Mannequin", wantKind: KindService, wantID: "mannequin:ghost", wantLogin: "ghost", wantType: "Mannequin", resolution: ResolutionNonUserActor},
		{name: "missing sender", login: "", actorType: "User", wantKind: KindWorkspace, wantID: "ws-1", wantType: "User", resolution: ResolutionMissingActor},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Resolve("ws-1", tt.login, tt.actorType, members)
			if got.Kind != tt.wantKind || got.ID != tt.wantID || got.Login != tt.wantLogin ||
				got.ActorType != tt.wantType || got.Resolution != tt.resolution {
				t.Fatalf("Resolve() = %+v, want kind=%s id=%s login=%s type=%s resolution=%s",
					got, tt.wantKind, tt.wantID, tt.wantLogin, tt.wantType, tt.resolution)
			}
		})
	}
}

func TestUserIDAndAPIRequest(t *testing.T) {
	member := Resolve("ws-1", "alice", "User", testMembers())
	if got := member.UserID("ws-1"); got != "alice" {
		t.Fatalf("member UserID = %q, want alice", got)
	}
	unknown := Resolve("ws-1", "carol", "User", testMembers())
	if got := unknown.UserID("ws-1"); got != "ws-1" {
		t.Fatalf("unknown UserID = %q, want workspace", got)
	}
	api := APIRequest("ws-1")
	if api.Kind != KindWorkspace || api.ID != "ws-1" || api.Resolution != ResolutionAPIRequest {
		t.Fatalf("APIRequest() = %+v", api)
	}
	if api.UserID("ws-1") != "ws-1" {
		t.Fatalf("APIRequest UserID = %q, want workspace", api.UserID("ws-1"))
	}
}

func TestConstructorsFillKindAndResolution(t *testing.T) {
	user := Workspace("u-1", "alice")
	if user.Kind != KindUser || user.ID != "u-1" || user.Login != "alice" ||
		user.ActorType != ActorUser || user.Resolution != ResolutionWorkspaceMember {
		t.Fatalf("Workspace() = %+v", user)
	}
	svc := Service("worker")
	if svc.Kind != KindService || svc.Resolution != ResolutionServiceToken {
		t.Fatalf("Service() = %+v", svc)
	}
	sys := System("platform")
	if sys.Kind != KindSystem || sys.Resolution != ResolutionSystem {
		t.Fatalf("System() = %+v", sys)
	}
	if !(Principal{}).IsZero() {
		t.Fatal("zero principal reported non-zero")
	}
}
