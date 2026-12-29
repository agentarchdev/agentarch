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

// WriteAuth names the OIDC scopes or roles that may call user-facing
// mutation routes. Both empty keeps the legacy behavior where any authenticated
// caller may mutate; when either is set, one matching grant is required.
type WriteAuth struct {
	Scopes []string
	Roles  []string
}

// Enforced reports whether a write scope or role requirement is configured.
func (a WriteAuth) Enforced() bool {
	return len(a.Scopes) > 0 || len(a.Roles) > 0
}

// requireWrite enforces WriteAuth after requireAuth has attached the verified
// OIDC principal. A missing grant answers 403 without echoing token material.
func requireWrite(cfg WriteAuth, next http.Handler) http.Handler {
	if !cfg.Enforced() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grants := principal.GrantsFromContext(r.Context())
		if !grants.AllowsWrite(cfg.Scopes, cfg.Roles) {
			writeProblem(w, r, http.StatusForbidden, "caller lacks a configured write scope or role")
			return
		}
		next.ServeHTTP(w, r)
	})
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
		if grantVerifier, ok := verifier.(auth.GrantIdentityVerifier); ok {
			p, grants, err := grantVerifier.VerifyIdentityWithGrants(r)
			if err != nil {
				writeProblem(w, r, http.StatusUnauthorized, "missing or invalid bearer token")
				return
			}
			if !p.IsZero() {
				ctx := principal.WithPrincipal(r.Context(), p)
				ctx = principal.WithGrants(ctx, grants)
				r = r.WithContext(ctx)
			}
		} else if identityVerifier, ok := verifier.(auth.IdentityVerifier); ok {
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
