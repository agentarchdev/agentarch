package httpapi

import (
	"context"
	"net/http"

	"github.com/agentarchdev/agentarch/internal/auth"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// principalApprover is implemented by workflows that can carry the verified
// approver identity into the approval signal. It is optional so the static
// dev verifier and existing fakes stay compatible.
type principalApprover interface {
	ApproveAs(ctx context.Context, runID string, decision runs.ApprovalDecision, reason string, approver principal.Principal) error
}

// requireAuth verifies the user-facing bearer token and, when the verifier
// knows an identity, attaches the authenticated principal to the request
// context. A nil verifier and every verification failure answer 401 without
// logging or echoing the credential.
func requireAuth(verifier auth.Verifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if verifier == nil {
			writeProblem(w, r, http.StatusUnauthorized, "authentication is not configured")
			return
		}
		if identityVerifier, ok := verifier.(auth.IdentityVerifier); ok {
			p, err := identityVerifier.VerifyIdentity(r)
			if err != nil {
				writeProblem(w, r, http.StatusUnauthorized, "missing or invalid bearer token")
				return
			}
			if !p.IsZero() {
				r = r.WithContext(principal.WithPrincipal(r.Context(), p))
			}
		} else if err := verifier.Verify(r); err != nil {
			writeProblem(w, r, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requestPrincipal returns the verified caller identity attached by
// requireAuth. A static dev token has no identity and returns the zero
// principal.
func requestPrincipal(r *http.Request) principal.Principal {
	p, ok := principal.FromContext(r.Context())
	if !ok {
		return principal.Principal{}
	}
	return p
}
