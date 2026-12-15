package claims_test

import (
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/claims"
)

func TestTokenCarriesRequesterFieldsWithoutChangingSubject(t *testing.T) {
	signer := newSigner(t)
	want := claims.Claims{
		RunID:               "run-requester",
		WorkspaceID:         "ws-1",
		ProjectID:           "proj-1",
		SpecID:              "spec-1",
		Agent:               "coder",
		RequesterKind:       "member",
		RequesterID:         "alice",
		RequesterLogin:      "alice",
		RequesterActorType:  "User",
		RequesterResolution: "member_login",
		ExpiresAt:           time.Now().UTC().Add(time.Hour),
	}
	token, err := signer.Sign(want)
	if err != nil {
		t.Fatalf("Sign(): %v", err)
	}
	got, err := signer.JWKS().Verify(token)
	if err != nil {
		t.Fatalf("Verify(): %v", err)
	}
	if got.RequesterKind != want.RequesterKind || got.RequesterID != want.RequesterID ||
		got.RequesterLogin != want.RequesterLogin || got.RequesterActorType != want.RequesterActorType ||
		got.RequesterResolution != want.RequesterResolution {
		t.Fatalf("requester claims = %+v, want %+v", got, want)
	}
	if got.Subject != want.RunID || got.RunID != want.RunID {
		t.Fatalf("subject/run = %q/%q, want %q", got.Subject, got.RunID, want.RunID)
	}
}
