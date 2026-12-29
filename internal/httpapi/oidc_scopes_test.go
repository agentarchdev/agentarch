package httpapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/auth"
	"github.com/agentarchdev/agentarch/internal/httpapi"
)

func oidcVerifierWithRoles(t *testing.T, issuer *oidcTestIssuer, rolesClaims []string) *auth.OIDCVerifier {
	t.Helper()
	verifier, err := auth.NewOIDC(auth.OIDCConfig{
		Issuer:      issuer.issuer,
		Audience:    issuer.audience,
		HTTPClient:  issuer.server.Client(),
		RolesClaims: rolesClaims,
	})
	if err != nil {
		t.Fatalf("auth.NewOIDC() unexpected error: %v", err)
	}
	return verifier
}

func TestOIDCWriteScopeRequiredOnlyForMutationRoutes(t *testing.T) {
	issuer := newOIDCTestIssuer(t)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.UserAuth = issuer.verifier(t)
		d.WriteAuth = httpapi.WriteAuth{Scopes: []string{"agentarch:write"}}
	})
	noScope := issuer.claims()
	noScopeToken := issuer.sign(t, issuer.kid, issuer.key, noScope)

	// Reads still work with a valid token that has no write scope.
	if rec := h.do(t, "GET", "/v1/runs", noScopeToken, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/runs without write scope = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// Every user-facing mutation route requires the scope.
	if rec := h.do(t, "POST", "/v1/runs", noScopeToken, validBody, "idem-scope-denied"); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /v1/runs without write scope = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(h.logs.String(), noScopeToken) {
		t.Fatal("logs contain the bearer token")
	}
	if rec := h.do(t, "POST", "/v1/runtime-builds", noScopeToken, `{}`, "idem-build-denied"); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /v1/runtime-builds without write scope = %d, want 403: %s", rec.Code, rec.Body.String())
	}

	withScope := issuer.claims()
	withScope["scope"] = "openid profile agentarch:write"
	scopeToken := issuer.sign(t, issuer.kid, issuer.key, withScope)
	if rec := h.do(t, "POST", "/v1/runs", scopeToken, validBody, "idem-scope-allowed"); rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/runs with scope = %d, want 201: %s", rec.Code, rec.Body.String())
	}
}

func TestOIDCWriteGrantsAcceptKeycloakAndOktaClaims(t *testing.T) {
	t.Run("Okta scp array", func(t *testing.T) {
		issuer := newOIDCTestIssuer(t)
		h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
			d.UserAuth = issuer.verifier(t)
			d.WriteAuth = httpapi.WriteAuth{Scopes: []string{"agentarch:write"}}
		})
		claims := issuer.claims()
		claims["scp"] = []any{"openid", "agentarch:write"}
		token := issuer.sign(t, issuer.kid, issuer.key, claims)
		if rec := h.do(t, "POST", "/v1/runs", token, validBody, "idem-okta-scp"); rec.Code != http.StatusCreated {
			t.Fatalf("Okta scp write = %d, want 201: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Keycloak realm role", func(t *testing.T) {
		issuer := newOIDCTestIssuer(t)
		h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
			d.UserAuth = issuer.verifier(t)
			d.WriteAuth = httpapi.WriteAuth{Roles: []string{"agentarch-writer"}}
		})
		denied := issuer.claims()
		if rec := h.do(t, "POST", "/v1/runs", issuer.sign(t, issuer.kid, issuer.key, denied), validBody, "idem-kc-denied"); rec.Code != http.StatusForbidden {
			t.Fatalf("Keycloak write without role = %d, want 403", rec.Code)
		}
		claims := issuer.claims()
		claims["realm_access"] = map[string]any{"roles": []any{"agentarch-writer", "offline_access"}}
		token := issuer.sign(t, issuer.kid, issuer.key, claims)
		if rec := h.do(t, "POST", "/v1/runs", token, validBody, "idem-kc-realm"); rec.Code != http.StatusCreated {
			t.Fatalf("Keycloak realm role write = %d, want 201: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Keycloak client role custom claim", func(t *testing.T) {
		issuer := newOIDCTestIssuer(t)
		verifier := oidcVerifierWithRoles(t, issuer, []string{"resource_access.agentarch-api.roles"})
		h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
			d.UserAuth = verifier
			d.WriteAuth = httpapi.WriteAuth{Roles: []string{"agentarch-writer"}}
		})
		claims := issuer.claims()
		claims["resource_access"] = map[string]any{
			"agentarch-api": map[string]any{"roles": []any{"agentarch-writer"}},
		}
		token := issuer.sign(t, issuer.kid, issuer.key, claims)
		if rec := h.do(t, "POST", "/v1/runs", token, validBody, "idem-kc-client"); rec.Code != http.StatusCreated {
			t.Fatalf("Keycloak client role write = %d, want 201: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Okta groups role and any-of grants", func(t *testing.T) {
		issuer := newOIDCTestIssuer(t)
		h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
			d.UserAuth = issuer.verifier(t)
			d.WriteAuth = httpapi.WriteAuth{
				Scopes: []string{"agentarch:write"},
				Roles:  []string{"agentarch-writer"},
			}
		})
		roleOnly := issuer.claims()
		roleOnly["groups"] = []any{"agentarch-writer"}
		if rec := h.do(t, "POST", "/v1/runs", issuer.sign(t, issuer.kid, issuer.key, roleOnly), validBody, "idem-okta-group"); rec.Code != http.StatusCreated {
			t.Fatalf("Okta group write = %d, want 201: %s", rec.Code, rec.Body.String())
		}
		none := issuer.claims()
		none["groups"] = []any{"everyone"}
		if rec := h.do(t, "POST", "/v1/runs", issuer.sign(t, issuer.kid, issuer.key, none), validBody, "idem-no-grant"); rec.Code != http.StatusForbidden {
			t.Fatalf("token with no configured grant = %d, want 403", rec.Code)
		}
	})
}
