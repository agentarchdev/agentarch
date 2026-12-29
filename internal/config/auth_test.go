package config

import (
	"reflect"
	"strings"
	"testing"
)

func clearAuthEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AUTH_MODE", "")
	t.Setenv("OIDC_ISSUER", "")
	t.Setenv("OIDC_AUDIENCE", "")
	t.Setenv("OIDC_JWKS_URL", "")
	t.Setenv("OIDC_ROLES_CLAIMS", "")
	t.Setenv("AUTH_WRITE_SCOPES", "")
	t.Setenv("AUTH_WRITE_ROLES", "")
	t.Setenv("CONTROL_PLANE_DEV_AUTH_TOKEN", "")
}

func TestAuthMode(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		env     string
		want    string
		wantErr bool
	}{
		{name: "unset defaults to dev outside production", mode: "", env: EnvDevelopment, want: AuthModeDev},
		{name: "unset defaults to dev in staging", mode: "", env: EnvStaging, want: AuthModeDev},
		{name: "unset is refused in production", mode: "", env: EnvProduction, wantErr: true},
		{name: "explicit oidc", mode: "OIDC", env: EnvDevelopment, want: AuthModeOIDC},
		{name: "explicit dev outside production", mode: "dev", env: EnvStaging, want: AuthModeDev},
		{name: "dev is refused in production", mode: "dev", env: EnvProduction, wantErr: true},
		{name: "oidc in production", mode: "oidc", env: EnvProduction, want: AuthModeOIDC},
		{name: "unknown mode", mode: "static", env: EnvDevelopment, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearAuthEnv(t)
			t.Setenv("AUTH_MODE", tt.mode)
			got, err := AuthMode(tt.env)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("AuthMode() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("AuthMode() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("AuthMode() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLoadAuthConfig(t *testing.T) {
	t.Run("dev profile defaults", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("CONTROL_PLANE_DEV_AUTH_TOKEN", "dev-token")
		cfg, err := LoadAuthConfig(EnvDevelopment)
		if err != nil {
			t.Fatalf("LoadAuthConfig() unexpected error: %v", err)
		}
		if cfg.Mode != AuthModeDev || !reflect.DeepEqual(cfg.OIDC, OIDCSettings{}) {
			t.Fatalf("LoadAuthConfig() = %+v, want dev with no OIDC settings", cfg)
		}
	})

	t.Run("production requires oidc", func(t *testing.T) {
		clearAuthEnv(t)
		_, err := LoadAuthConfig(EnvProduction)
		if err == nil || !strings.Contains(err.Error(), "AUTH_MODE") {
			t.Fatalf("LoadAuthConfig() error = %v, want AUTH_MODE requirement", err)
		}
	})

	t.Run("production refuses dev mode", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "dev")
		_, err := LoadAuthConfig(EnvProduction)
		if err == nil {
			t.Fatal("LoadAuthConfig() succeeded, want error")
		}
	})

	t.Run("production refuses dev bearer token", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		t.Setenv("OIDC_ISSUER", "https://idp.example.test")
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		t.Setenv("CONTROL_PLANE_DEV_AUTH_TOKEN", "secret-do-not-echo")
		_, err := LoadAuthConfig(EnvProduction)
		if err == nil {
			t.Fatal("LoadAuthConfig() succeeded, want error")
		}
		if !strings.Contains(err.Error(), "CONTROL_PLANE_DEV_AUTH_TOKEN") {
			t.Fatalf("error does not name the field: %v", err)
		}
		if strings.Contains(err.Error(), "secret-do-not-echo") {
			t.Fatalf("error echoed the credential: %v", err)
		}
	})

	t.Run("oidc requires issuer and audience", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		if _, err := LoadAuthConfig(EnvDevelopment); err == nil || !strings.Contains(err.Error(), "OIDC_ISSUER") {
			t.Fatalf("missing issuer error = %v", err)
		}
		t.Setenv("OIDC_ISSUER", "https://idp.example.test/")
		if _, err := LoadAuthConfig(EnvDevelopment); err == nil || !strings.Contains(err.Error(), "OIDC_AUDIENCE") {
			t.Fatalf("missing audience error = %v", err)
		}
	})

	t.Run("oidc profile resolves settings", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		t.Setenv("OIDC_ISSUER", "https://idp.example.test/")
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		t.Setenv("OIDC_JWKS_URL", "https://idp.example.test/custom/jwks")
		cfg, err := LoadAuthConfig(EnvProduction)
		if err != nil {
			t.Fatalf("LoadAuthConfig() unexpected error: %v", err)
		}
		want := OIDCSettings{
			Issuer:   "https://idp.example.test",
			Audience: "agentarch-api",
			JWKSURL:  "https://idp.example.test/custom/jwks",
		}
		if cfg.Mode != AuthModeOIDC || !reflect.DeepEqual(cfg.OIDC, want) {
			t.Fatalf("LoadAuthConfig() = %+v, want %+v", cfg, want)
		}
	})

	t.Run("oidc refuses dev token in any environment", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		t.Setenv("OIDC_ISSUER", "https://idp.example.test")
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		t.Setenv("CONTROL_PLANE_DEV_AUTH_TOKEN", "dev-token")
		if _, err := LoadAuthConfig(EnvDevelopment); err == nil {
			t.Fatal("LoadAuthConfig() succeeded, want error")
		}
	})

	t.Run("invalid oidc settings fail", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		for _, issuer := range []string{"not-a-url", "ftp://idp.test", "https://idp.test/path?q=1", "https://user:pass@idp.test"} {
			t.Setenv("OIDC_ISSUER", issuer)
			if _, err := LoadAuthConfig(EnvDevelopment); err == nil {
				t.Fatalf("issuer %q accepted, want error", issuer)
			}
		}
		t.Setenv("OIDC_ISSUER", "https://idp.test")
		t.Setenv("OIDC_AUDIENCE", "has space")
		if _, err := LoadAuthConfig(EnvDevelopment); err == nil {
			t.Fatal("audience with whitespace accepted, want error")
		}
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		t.Setenv("OIDC_JWKS_URL", "not-a-url")
		if _, err := LoadAuthConfig(EnvDevelopment); err == nil {
			t.Fatal("invalid JWKS URL accepted, want error")
		}
	})

	t.Run("production requires https oidc endpoints", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		t.Setenv("OIDC_ISSUER", "http://idp.example.test")
		_, err := LoadAuthConfig(EnvProduction)
		if err == nil || !strings.Contains(err.Error(), "OIDC_ISSUER") || !strings.Contains(err.Error(), "https") {
			t.Fatalf("production http issuer error = %v, want https requirement naming OIDC_ISSUER", err)
		}
		t.Setenv("OIDC_ISSUER", "https://idp.example.test")
		t.Setenv("OIDC_JWKS_URL", "http://idp.example.test/jwks")
		_, err = LoadAuthConfig(EnvProduction)
		if err == nil || !strings.Contains(err.Error(), "OIDC_JWKS_URL") || !strings.Contains(err.Error(), "https") {
			t.Fatalf("production http JWKS error = %v, want https requirement naming OIDC_JWKS_URL", err)
		}
		t.Setenv("OIDC_JWKS_URL", "https://idp.example.test/jwks")
		if _, err := LoadAuthConfig(EnvProduction); err != nil {
			t.Fatalf("production https settings rejected: %v", err)
		}
	})

	t.Run("development still allows http oidc endpoints", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		t.Setenv("OIDC_ISSUER", "http://localhost:9999")
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		t.Setenv("OIDC_JWKS_URL", "http://localhost:9999/jwks")
		if _, err := LoadAuthConfig(EnvDevelopment); err != nil {
			t.Fatalf("development http settings rejected: %v", err)
		}
	})

	t.Run("validation errors do not echo OIDC values", func(t *testing.T) {
		tests := []struct {
			name      string
			env       string
			issuer    string
			audience  string
			jwksURL   string
			secret    string
			wantField string
		}{
			{
				name:      "issuer credentials",
				env:       EnvDevelopment,
				issuer:    "https://user:issuer-secret@idp.example.test",
				audience:  "agentarch-api",
				secret:    "issuer-secret",
				wantField: "OIDC_ISSUER",
			},
			{
				name:      "issuer query",
				env:       EnvDevelopment,
				issuer:    "https://idp.example.test?token=issuer-query-secret",
				audience:  "agentarch-api",
				secret:    "issuer-query-secret",
				wantField: "OIDC_ISSUER",
			},
			{
				name:      "production plain http issuer",
				env:       EnvProduction,
				issuer:    "http://idp.example.test/issuer-secret",
				audience:  "agentarch-api",
				secret:    "issuer-secret",
				wantField: "OIDC_ISSUER",
			},
			{
				name:      "audience whitespace",
				env:       EnvDevelopment,
				issuer:    "https://idp.example.test",
				audience:  "bad audience-secret",
				secret:    "audience-secret",
				wantField: "OIDC_AUDIENCE",
			},
			{
				name:      "jwks credentials",
				env:       EnvDevelopment,
				issuer:    "https://idp.example.test",
				audience:  "agentarch-api",
				jwksURL:   "https://user:jwks-secret@idp.example.test/jwks",
				secret:    "jwks-secret",
				wantField: "OIDC_JWKS_URL",
			},
			{
				name:      "production plain http jwks",
				env:       EnvProduction,
				issuer:    "https://idp.example.test",
				audience:  "agentarch-api",
				jwksURL:   "http://idp.example.test/jwks-secret",
				secret:    "jwks-secret",
				wantField: "OIDC_JWKS_URL",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				clearAuthEnv(t)
				t.Setenv("AUTH_MODE", "oidc")
				t.Setenv("OIDC_ISSUER", tt.issuer)
				t.Setenv("OIDC_AUDIENCE", tt.audience)
				t.Setenv("OIDC_JWKS_URL", tt.jwksURL)
				_, err := LoadAuthConfig(tt.env)
				if err == nil {
					t.Fatal("LoadAuthConfig() succeeded, want error")
				}
				if !strings.Contains(err.Error(), tt.wantField) {
					t.Fatalf("error %v does not name %s", err, tt.wantField)
				}
				if strings.Contains(err.Error(), tt.secret) {
					t.Fatalf("error echoed the raw OIDC value: %v", err)
				}
			})
		}
	})
}

func TestLoadAuthConfigWriteGrantsAndRolesClaims(t *testing.T) {
	t.Run("dev refuses write grants", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_WRITE_SCOPES", "agentarch:write")
		if _, err := LoadAuthConfig(EnvDevelopment); err == nil || !strings.Contains(err.Error(), "AUTH_MODE=oidc") {
			t.Fatalf("LoadAuthConfig() error = %v, want OIDC requirement", err)
		}
	})
	t.Run("oidc parses grants and claims", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("AUTH_MODE", "oidc")
		t.Setenv("OIDC_ISSUER", "https://keycloak.example.test/realms/acme")
		t.Setenv("OIDC_AUDIENCE", "agentarch-api")
		t.Setenv("OIDC_ROLES_CLAIMS", "realm_access.roles, resource_access.agentarch-api.roles")
		t.Setenv("AUTH_WRITE_SCOPES", "agentarch:mcp:read, agentarch:write, agentarch:write")
		t.Setenv("AUTH_WRITE_ROLES", "agentarch-writer, platform-operator")
		cfg, err := LoadAuthConfig(EnvProduction)
		if err != nil {
			t.Fatalf("LoadAuthConfig() unexpected error: %v", err)
		}
		if strings.Join(cfg.OIDC.RolesClaims, ",") != "realm_access.roles,resource_access.agentarch-api.roles" {
			t.Fatalf("RolesClaims = %v", cfg.OIDC.RolesClaims)
		}
		if strings.Join(cfg.WriteScopes, ",") != "agentarch:mcp:read,agentarch:write" {
			t.Fatalf("WriteScopes = %v", cfg.WriteScopes)
		}
		if strings.Join(cfg.WriteRoles, ",") != "agentarch-writer,platform-operator" {
			t.Fatalf("WriteRoles = %v", cfg.WriteRoles)
		}
	})
	t.Run("invalid lists and claim paths are refused", func(t *testing.T) {
		cases := []struct {
			name string
			key  string
			val  string
		}{
			{"empty scope entry", "AUTH_WRITE_SCOPES", "a,,b"},
			{"scope with space", "AUTH_WRITE_ROLES", "a b"},
			{"bad roles claim path", "OIDC_ROLES_CLAIMS", "realm_access..roles"},
			{"roles claim with slash", "OIDC_ROLES_CLAIMS", "realm/access.roles"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearAuthEnv(t)
				t.Setenv("AUTH_MODE", "oidc")
				t.Setenv("OIDC_ISSUER", "https://idp.example.test")
				t.Setenv("OIDC_AUDIENCE", "agentarch-api")
				t.Setenv(tc.key, tc.val)
				if _, err := LoadAuthConfig(EnvDevelopment); err == nil || !strings.Contains(err.Error(), tc.key) {
					t.Fatalf("LoadAuthConfig() error = %v, want %s error", err, tc.key)
				}
			})
		}
	})
}
