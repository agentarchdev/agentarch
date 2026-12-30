// Package config reads platform configuration from the environment.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

// DefaultControlPlanePort is the control-plane HTTP port when PORT is unset.
const DefaultControlPlanePort = 8080

// DefaultMetaAgentPort is the meta-agent HTTP port when PORT is unset.
const DefaultMetaAgentPort = 8081

// DefaultRunKeyTTL is the virtual-key lifetime when RUN_KEY_TTL is unset.
const DefaultRunKeyTTL = 24 * time.Hour

// DefaultRunStartupTimeout is how long a run may wait for its Sandbox to
// become ready when RUN_STARTUP_TIMEOUT is unset. It is separate from the
// run's own timeout_seconds, which measures execution from Ready.
const DefaultRunStartupTimeout = 15 * time.Minute

// Defaults for the run runtime and the claims token.
const (
	DefaultSandboxNamespace  = "control-plane"
	DefaultSandboxTemplate   = "agent-run"
	DefaultGatewayURL        = "http://agentgateway.agentgateway-system.svc/v1"
	DefaultLessonModel       = "deepseek-flash"
	DefaultAgentOTLPEndpoint = "http://agentarch-otel-collector.control-plane.svc:4318"
	DefaultClaimsIssuer      = "agentarch-control-plane"
	DefaultClaimsAudience    = "agentarch-agent"
	// DefaultEgressProxyURL is the in-cluster CONNECT proxy the run pod uses
	// for every internet request. The run NetworkPolicy admits this Service
	// and no public address.
	DefaultEgressProxyURL = "http://agentarch-egress-proxy.control-plane.svc:8080"
	// DefaultEgressNoProxy keeps the model gateway, the Collector and cluster
	// Services off the proxy. `.svc` and `.cluster.local` cover every in-cluster
	// name; the two explicit names document the endpoints the adapter injects.
	DefaultEgressNoProxy = "localhost,127.0.0.1,::1,.svc,.cluster.local,agentgateway.agentgateway-system.svc,agentarch-otel-collector.control-plane.svc"
)

// Defaults for the run workflow.
const (
	DefaultTemporalHostPort  = "localhost:7233"
	DefaultTemporalNamespace = "default"
	DefaultTemporalTaskQueue = "agentarch-runs"
)

// DefaultFactorySyncInterval is how often the control plane re-reads its
// factory source directory when FACTORY_SYNC_INTERVAL is unset.
const DefaultFactorySyncInterval = 30 * time.Second

// DefaultBoardPullerInterval is how often the optional backlog puller sweeps
// configured columns when BOARD_PULLER_INTERVAL is unset.
const DefaultBoardPullerInterval = 30 * time.Second

// Environments understood by Environment.
const (
	EnvDevelopment = "development"
	EnvStaging     = "staging"
	EnvProduction  = "production"
)

// Authentication modes understood by AUTH_MODE.
const (
	AuthModeDev  = "dev"
	AuthModeOIDC = "oidc"
)

// OIDCSettings is the OIDC/JWT verifier configuration.
type OIDCSettings struct {
	Issuer      string
	Audience    string
	JWKSURL     string
	RolesClaims []string
}

// AuthConfig is the resolved authentication configuration.
type AuthConfig struct {
	Mode string
	OIDC OIDCSettings
	// WriteScopes and WriteRoles grant user-facing mutation routes. Both
	// empty keeps the legacy any-authenticated-user behavior; when either is
	// set, a caller must carry one matching scope or role.
	WriteScopes []string
	WriteRoles  []string
}

// LoadAuthConfig resolves and validates the authentication configuration. In
// AGENTARCH_ENV=production it requires AUTH_MODE=oidc with a complete issuer
// and audience, refuses AUTH_MODE=dev, and refuses a configured dev bearer
// token. The dev bearer is available only in the dev profile, and a dev token
// configured alongside AUTH_MODE=oidc is also refused.
func LoadAuthConfig(environment string) (AuthConfig, error) {
	mode, err := AuthMode(environment)
	if err != nil {
		return AuthConfig{}, err
	}
	devToken, err := DevAuthToken()
	if err != nil {
		return AuthConfig{}, err
	}
	writeScopes, err := AuthWriteScopes()
	if err != nil {
		return AuthConfig{}, err
	}
	writeRoles, err := AuthWriteRoles()
	if err != nil {
		return AuthConfig{}, err
	}
	env := strings.ToLower(strings.TrimSpace(environment))
	if env == EnvProduction && devToken != "" {
		return AuthConfig{}, fmt.Errorf("CONTROL_PLANE_DEV_AUTH_TOKEN must not be set when AGENTARCH_ENV=%s", EnvProduction)
	}
	if mode != AuthModeOIDC {
		if len(writeScopes) > 0 || len(writeRoles) > 0 {
			return AuthConfig{}, fmt.Errorf("AUTH_WRITE_SCOPES and AUTH_WRITE_ROLES require AUTH_MODE=%s", AuthModeOIDC)
		}
		return AuthConfig{Mode: AuthModeDev}, nil
	}
	if devToken != "" {
		return AuthConfig{}, fmt.Errorf("CONTROL_PLANE_DEV_AUTH_TOKEN must not be set when AUTH_MODE=%s", AuthModeOIDC)
	}
	issuer, err := OIDCIssuer()
	if err != nil {
		return AuthConfig{}, err
	}
	if issuer == "" {
		return AuthConfig{}, fmt.Errorf("OIDC_ISSUER is required when AUTH_MODE=%s", AuthModeOIDC)
	}
	if err := requireHTTPSInProduction("OIDC_ISSUER", issuer, env); err != nil {
		return AuthConfig{}, err
	}
	audience, err := OIDCAudience()
	if err != nil {
		return AuthConfig{}, err
	}
	if audience == "" {
		return AuthConfig{}, fmt.Errorf("OIDC_AUDIENCE is required when AUTH_MODE=%s", AuthModeOIDC)
	}
	jwksURL, err := OIDCJWKSURL()
	if err != nil {
		return AuthConfig{}, err
	}
	if jwksURL != "" {
		if err := requireHTTPSInProduction("OIDC_JWKS_URL", jwksURL, env); err != nil {
			return AuthConfig{}, err
		}
	}
	rolesClaims, err := OIDCRolesClaims()
	if err != nil {
		return AuthConfig{}, err
	}
	return AuthConfig{
		Mode:        AuthModeOIDC,
		OIDC:        OIDCSettings{Issuer: issuer, Audience: audience, JWKSURL: jwksURL, RolesClaims: rolesClaims},
		WriteScopes: writeScopes,
		WriteRoles:  writeRoles,
	}, nil
}

// requireHTTPSInProduction rejects plain-HTTP OIDC endpoints in production.
// Errors name the variable and reason without echoing its value.
func requireHTTPSInProduction(name, raw, environment string) error {
	if strings.ToLower(strings.TrimSpace(environment)) != EnvProduction {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") {
		return fmt.Errorf("invalid %s: must use https when AGENTARCH_ENV=%s", name, EnvProduction)
	}
	return nil
}

// AuthMode returns AUTH_MODE, defaulting to dev outside production. In
// production it requires oidc and refuses dev.
func AuthMode(environment string) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("AUTH_MODE")))
	env := strings.ToLower(strings.TrimSpace(environment))
	if raw == "" {
		if env == EnvProduction {
			return "", fmt.Errorf("AUTH_MODE must be %q when AGENTARCH_ENV=%s", AuthModeOIDC, EnvProduction)
		}
		return AuthModeDev, nil
	}
	switch raw {
	case AuthModeDev, AuthModeOIDC:
	default:
		return "", fmt.Errorf("invalid AUTH_MODE %q: must be %q or %q", raw, AuthModeDev, AuthModeOIDC)
	}
	if env == EnvProduction && raw != AuthModeOIDC {
		return "", fmt.Errorf("AUTH_MODE=%q is not allowed when AGENTARCH_ENV=%s; use %q", raw, EnvProduction, AuthModeOIDC)
	}
	return raw, nil
}

// OIDCIssuer returns OIDC_ISSUER, normalized once by removing surrounding
// whitespace and trailing slashes. An empty value is returned as empty;
// LoadAuthConfig requires it when AUTH_MODE=oidc. Validation errors never
// echo the value.
func OIDCIssuer() (string, error) {
	raw := strings.TrimSpace(os.Getenv("OIDC_ISSUER"))
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid OIDC_ISSUER: must be an absolute http or https URL")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return "", fmt.Errorf("invalid OIDC_ISSUER: must not contain credentials, query, or fragment")
	}
	return strings.TrimRight(raw, "/"), nil
}

// OIDCAudience returns OIDC_AUDIENCE, trimmed. LoadAuthConfig requires a
// non-empty value when AUTH_MODE=oidc. Validation errors never echo the value.
func OIDCAudience() (string, error) {
	raw := strings.TrimSpace(os.Getenv("OIDC_AUDIENCE"))
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("invalid OIDC_AUDIENCE: must not contain whitespace")
	}
	return raw, nil
}

// OIDCJWKSURL returns OIDC_JWKS_URL, trimmed. Empty means discovery from the
// issuer. A configured value must be an absolute http or https URL. Validation
// errors never echo the value.
func OIDCJWKSURL() (string, error) {
	raw := strings.TrimSpace(os.Getenv("OIDC_JWKS_URL"))
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid OIDC_JWKS_URL: must be an absolute http or https URL")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("invalid OIDC_JWKS_URL: must not contain credentials")
	}
	return raw, nil
}

// OIDCRolesClaims returns OIDC_ROLES_CLAIMS as dotted claim paths. Empty
// leaves the verifier defaults in place. Validation errors never echo values.
func OIDCRolesClaims() ([]string, error) {
	raw := strings.TrimSpace(os.Getenv("OIDC_ROLES_CLAIMS"))
	if raw == "" {
		return nil, nil
	}
	items, err := splitConfigList("OIDC_ROLES_CLAIMS", raw)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		for _, segment := range strings.Split(item, ".") {
			if segment == "" || len(segment) > 64 {
				return nil, fmt.Errorf("invalid OIDC_ROLES_CLAIMS: claim path %q is malformed", item)
			}
			for _, r := range segment {
				if !(r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
					return nil, fmt.Errorf("invalid OIDC_ROLES_CLAIMS: claim path %q is malformed", item)
				}
			}
		}
	}
	return items, nil
}

// AuthWriteScopes returns AUTH_WRITE_SCOPES as a comma-separated list of
// scopes that may call user-facing mutation routes.
func AuthWriteScopes() ([]string, error) {
	raw := strings.TrimSpace(os.Getenv("AUTH_WRITE_SCOPES"))
	if raw == "" {
		return nil, nil
	}
	return splitConfigList("AUTH_WRITE_SCOPES", raw)
}

// AuthWriteRoles returns AUTH_WRITE_ROLES as a comma-separated list of OIDC
// roles that may call user-facing mutation routes.
func AuthWriteRoles() ([]string, error) {
	raw := strings.TrimSpace(os.Getenv("AUTH_WRITE_ROLES"))
	if raw == "" {
		return nil, nil
	}
	return splitConfigList("AUTH_WRITE_ROLES", raw)
}

func splitConfigList(name, raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	var out []string
	seen := make(map[string]bool)
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value == "" || len(value) > 128 || strings.ContainsAny(value, " \t\r\n") {
			return nil, fmt.Errorf("invalid %s: list entries must be non-empty tokens of at most 128 characters", name)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
		if len(out) > 32 {
			return nil, fmt.Errorf("invalid %s: too many entries", name)
		}
	}
	return out, nil
}

// Port returns the HTTP port from PORT, or def when PORT is unset or empty.
// It rejects values that are not a usable TCP port.
func Port(def int) (int, error) {
	raw := os.Getenv("PORT")
	if raw == "" {
		return def, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid PORT %q: must be an integer between 1 and 65535", raw)
	}
	return port, nil
}

// MetricsAddr returns METRICS_ADDR, the listen address for the Prometheus
// endpoint, for example ":9090". An empty value turns the endpoint off, so
// nothing listens on a second port unless it is asked for.
func MetricsAddr() (string, error) {
	raw := strings.TrimSpace(os.Getenv("METRICS_ADDR"))
	if raw == "" {
		return "", nil
	}
	_, port, err := net.SplitHostPort(raw)
	if err != nil || port == "" {
		return "", fmt.Errorf("invalid METRICS_ADDR %q: must be host:port such as :9090", raw)
	}
	if n, convErr := strconv.Atoi(port); convErr != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("invalid METRICS_ADDR %q: port must be an integer between 1 and 65535", raw)
	}
	return raw, nil
}

// Environment returns the deployment environment from AGENTARCH_ENV, or def when
// it is unset. Values are case-insensitive and limited to the known
// environments, so a typo cannot silently disable the production guards.
func Environment(def string) (string, error) {
	raw := os.Getenv("AGENTARCH_ENV")
	if raw == "" {
		return def, nil
	}
	environment := strings.ToLower(strings.TrimSpace(raw))
	switch environment {
	case EnvDevelopment, EnvStaging, EnvProduction:
		return environment, nil
	default:
		return "", fmt.Errorf(
			"invalid AGENTARCH_ENV %q: must be %q, %q, or %q",
			raw, EnvDevelopment, EnvStaging, EnvProduction,
		)
	}
}

// LiteLLMURL returns LITELLM_URL, the proxy base URL. An empty value leaves
// the key client stubbed.
func LiteLLMURL() (string, error) {
	raw := strings.TrimSpace(os.Getenv("LITELLM_URL"))
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid LITELLM_URL %q: must be an absolute http or https URL", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// LiteLLMMasterKey returns LITELLM_MASTER_KEY. The value is never echoed.
func LiteLLMMasterKey() (string, error) {
	return serviceToken("LITELLM_MASTER_KEY")
}

// RunKeyTTL returns RUN_KEY_TTL, or DefaultRunKeyTTL when it is unset. It
// rejects values that are not a positive duration.
func RunKeyTTL() (time.Duration, error) {
	raw := os.Getenv("RUN_KEY_TTL")
	if raw == "" {
		return DefaultRunKeyTTL, nil
	}
	ttl, err := time.ParseDuration(raw)
	if err != nil || ttl <= 0 {
		return 0, fmt.Errorf("invalid RUN_KEY_TTL %q: must be a positive duration such as 24h", raw)
	}
	return ttl, nil
}

// RunStartupTimeout returns RUN_STARTUP_TIMEOUT, or
// DefaultRunStartupTimeout when it is unset. It rejects values that are not a
// positive duration.
func RunStartupTimeout() (time.Duration, error) {
	raw := os.Getenv("RUN_STARTUP_TIMEOUT")
	if raw == "" {
		return DefaultRunStartupTimeout, nil
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil || timeout <= 0 {
		return 0, fmt.Errorf(
			"invalid RUN_STARTUP_TIMEOUT %q: must be a positive duration such as 15m", raw,
		)
	}
	return timeout, nil
}

// DevAuthToken returns CONTROL_PLANE_DEV_AUTH_TOKEN. An empty value disables
// the development verifier, so every user-facing request is rejected.
func DevAuthToken() (string, error) {
	return serviceToken("CONTROL_PLANE_DEV_AUTH_TOKEN")
}

// InternalServiceToken returns INTERNAL_SERVICE_TOKEN, the bearer token the
// workflow's revoke activity presents to the internal endpoint.
func InternalServiceToken() (string, error) {
	return serviceToken("INTERNAL_SERVICE_TOKEN")
}

// RuntimeMode returns RUNTIME_MODE, or "sandbox" when it is unset. The caller
// validates it with sandbox.Parse.
func RuntimeMode() (string, error) {
	raw := strings.TrimSpace(os.Getenv("RUNTIME_MODE"))
	if raw == "" {
		return "sandbox", nil
	}
	return raw, nil
}

// SandboxNamespace returns SANDBOX_NAMESPACE, where run Sandboxes and the
// SandboxTemplate live.
func SandboxNamespace() (string, error) {
	raw := strings.TrimSpace(os.Getenv("SANDBOX_NAMESPACE"))
	if raw == "" {
		return DefaultSandboxNamespace, nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("invalid SANDBOX_NAMESPACE %q: must not contain whitespace", raw)
	}
	return raw, nil
}

// DatabaseURL returns DATABASE_URL, the control-plane runtime database URL.
// Empty leaves durable stores unconfigured; the control-plane binary treats
// that as a startup error. The value is never echoed.
func DatabaseURL() (string, error) {
	return databaseURLEnv("DATABASE_URL")
}

// MigrationDatabaseURL returns MIGRATION_DATABASE_URL, the owner/admin URL
// used by migrations. The value is never echoed.
func MigrationDatabaseURL() (string, error) {
	return databaseURLEnv("MIGRATION_DATABASE_URL")
}

func databaseURLEnv(name string) (string, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		return "", fmt.Errorf("invalid %s: must be a postgres:// URL", name)
	}
	return raw, nil
}

// DatabaseRuntimeRole returns DATABASE_RUNTIME_ROLE, or agentarch_runtime when
// unset. It must be a safe SQL identifier because the migrator quotes it.
func DatabaseRuntimeRole() (string, error) {
	raw := strings.TrimSpace(os.Getenv("DATABASE_RUNTIME_ROLE"))
	if raw == "" {
		return "agentarch_runtime", nil
	}
	for i, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return "", fmt.Errorf("invalid DATABASE_RUNTIME_ROLE: must be a SQL identifier")
	}
	return raw, nil
}

// GitHubWebhookSecret returns GITHUB_WEBHOOK_SECRET, the shared secret the
// unified App route POST /v1/hooks/github verifies before dispatching board
// and pull-request events. Empty disables that route: an installation that
// has not registered a webhook should not accept one.
func GitHubWebhookSecret() (string, error) {
	return serviceToken("GITHUB_WEBHOOK_SECRET")
}

// IntakeSignalSecret returns INTAKE_SIGNAL_SECRET, the HMAC secret the signed
// generic intake endpoint POST /v1/intake/signal verifies. Empty disables the
// route.
func IntakeSignalSecret() (string, error) {
	return serviceToken("INTAKE_SIGNAL_SECRET")
}

// GitHubPullWebhookSecret returns GITHUB_PULL_WEBHOOK_SECRET, the HMAC secret
// the dedicated pull-request route POST /v1/hooks/github/pull verifies. It is
// separate from the unified App route's secret so rotating or disabling the
// dedicated route does not affect the unified route; the unified route does
// not read it. Empty leaves the dedicated route answering 503.
func GitHubPullWebhookSecret() (string, error) {
	return serviceToken("GITHUB_PULL_WEBHOOK_SECRET")
}

// GitHubBoardLogins returns GITHUB_BOARD_LOGINS, a comma-separated list of
// platform-owned GitHub logins (normally the board account) that must never be
// accepted as human reviewers, even when GitHub labels them type User. An
// empty value configures no exclusions; the pull hook then relies on actor
// type and the [bot]/-bot login suffix alone, so a token-board account typed
// User can be accepted. Values are trimmed, deduplicated case-insensitively
// and kept in first-seen order.
func GitHubBoardLogins() ([]string, error) {
	raw := strings.TrimSpace(os.Getenv("GITHUB_BOARD_LOGINS"))
	if raw == "" {
		return nil, nil
	}
	var logins []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		login := strings.TrimSpace(part)
		if login == "" {
			continue
		}
		if len(login) > 100 || strings.ContainsAny(login, " \t\r\n\x00") {
			return nil, fmt.Errorf("invalid GITHUB_BOARD_LOGINS: each login must be a single token up to 100 characters")
		}
		key := strings.ToLower(login)
		if seen[key] {
			continue
		}
		seen[key] = true
		logins = append(logins, login)
	}
	return logins, nil
}

// BoardProvider returns BOARD_PROVIDER. Empty means the deployment lands no
// handoffs, which is what a stack without a board runs.
func BoardProvider() (string, error) {
	raw := strings.TrimSpace(os.Getenv("BOARD_PROVIDER"))
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("invalid BOARD_PROVIDER %q: must not contain whitespace", raw)
	}
	return raw, nil
}

// BoardOutboxEnabled returns BOARD_OUTBOX_ENABLED. The durable outbox is on
// by default when a board is configured; false keeps writes inline.
func BoardOutboxEnabled() (bool, error) {
	raw := strings.TrimSpace(os.Getenv("BOARD_OUTBOX_ENABLED"))
	if raw == "" {
		return true, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid BOARD_OUTBOX_ENABLED %q: must be true or false", raw)
	}
	return value, nil
}

// BoardOutboxRatePerSecond returns BOARD_OUTBOX_RATE_PER_SECOND, the per
// workspace pacing the outbox worker applies to board writes. Zero uses 2.
func BoardOutboxRatePerSecond() (float64, error) {
	raw := strings.TrimSpace(os.Getenv("BOARD_OUTBOX_RATE_PER_SECOND"))
	if raw == "" {
		return 2, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value <= 0 || value > 100 {
		return 0, fmt.Errorf("invalid BOARD_OUTBOX_RATE_PER_SECOND %q: must be a number above 0 and at most 100", raw)
	}
	return value, nil
}

// BoardPullerEnabled returns BOARD_PULLER_ENABLED. The backlog puller is off
// by default; true starts the optional worker when a board is configured.
func BoardPullerEnabled() (bool, error) {
	raw := strings.TrimSpace(os.Getenv("BOARD_PULLER_ENABLED"))
	if raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid BOARD_PULLER_ENABLED %q: must be true or false", raw)
	}
	return value, nil
}

// BoardPullerInterval returns BOARD_PULLER_INTERVAL, or
// DefaultBoardPullerInterval when unset. Values below one second are refused
// so a typo cannot hammer the board API.
func BoardPullerInterval() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("BOARD_PULLER_INTERVAL"))
	if raw == "" {
		return DefaultBoardPullerInterval, nil
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval < time.Second {
		return 0, fmt.Errorf("invalid BOARD_PULLER_INTERVAL %q: must be a duration of at least 1s such as 30s", raw)
	}
	return interval, nil
}

// BoardAPIURL returns BOARD_API_URL, the base of the tracker's API. The GitHub
// adapter appends /graphql, and the App token source appends the installation
// path, so one base serves both. Empty means api.github.com.
func BoardAPIURL() (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(os.Getenv("BOARD_API_URL")), "/")
	if raw == "" {
		return "", nil
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return "", fmt.Errorf("invalid BOARD_API_URL %q: must be an http or https URL", raw)
	}
	return raw, nil
}

// GrafanaURL returns GRAFANA_URL, the web UI base the handoff links a run's
// trace from. Empty omits the link instead of guessing an address.
func GrafanaURL() (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(os.Getenv("GRAFANA_URL")), "/")
	if raw == "" {
		return "", nil
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return "", fmt.Errorf("invalid GRAFANA_URL %q: must be an http or https URL", raw)
	}
	return raw, nil
}

// SandboxTemplateName returns SANDBOX_TEMPLATE, the blueprint copied into
// each Sandbox.
func SandboxTemplateName() (string, error) {
	raw := strings.TrimSpace(os.Getenv("SANDBOX_TEMPLATE"))
	if raw == "" {
		return DefaultSandboxTemplate, nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("invalid SANDBOX_TEMPLATE %q: must not contain whitespace", raw)
	}
	return raw, nil
}

// GatewayURL returns GATEWAY_URL, the OpenAI-compatible endpoint the agent pod
// calls.
func GatewayURL() (string, error) {
	return httpURL("GATEWAY_URL", DefaultGatewayURL)
}

// LessonGatewayURL returns LESSON_GATEWAY_URL when set, otherwise GATEWAY_URL.
// The lesson turn may use a separate gateway endpoint without changing the
// agent pods' endpoint.
func LessonGatewayURL() (string, error) {
	if raw := strings.TrimSpace(os.Getenv("LESSON_GATEWAY_URL")); raw != "" {
		return httpURL("LESSON_GATEWAY_URL", "")
	}
	return GatewayURL()
}

// LessonModel returns LESSON_MODEL, the model the tool-free lesson turn calls,
// or DefaultLessonModel when unset.
func LessonModel() (string, error) {
	return nonEmptyDefault("LESSON_MODEL", DefaultLessonModel)
}

// RunGatewayURL returns RUN_GATEWAY_URL, the endpoint injected into the agent
// pod's environment, falling back to GATEWAY_URL. The two are separate because
// the address a pod uses and the address the control plane uses are not always
// the same: a control plane running outside the cluster reaches the gateway on
// a forwarded port while its pods reach it on the service name.
func RunGatewayURL() (string, error) {
	if raw := strings.TrimSpace(os.Getenv("RUN_GATEWAY_URL")); raw != "" {
		return httpURL("RUN_GATEWAY_URL", "")
	}
	return GatewayURL()
}

// TempoURL returns TEMPO_URL, the Tempo HTTP query endpoint used by the
// read-only trace MCP tool. Empty leaves trace queries disabled.
func TempoURL() (string, error) {
	return httpURL("TEMPO_URL", "")
}

// PrometheusURL returns PROMETHEUS_URL, the Prometheus HTTP API base used by
// the read-only metrics MCP tool. Empty leaves metric queries disabled.
func PrometheusURL() (string, error) {
	return httpURL("PROMETHEUS_URL", "")
}

// AgentOTLPEndpoint returns AGENT_OTEL_EXPORTER_OTLP_ENDPOINT, the Collector
// endpoint injected into the agent pod's environment.
func AgentOTLPEndpoint() (string, error) {
	return httpURL("AGENT_OTEL_EXPORTER_OTLP_ENDPOINT", DefaultAgentOTLPEndpoint)
}

// EgressProxyURL returns EGRESS_PROXY_URL, the CONNECT proxy the run pod uses
// for its internet path. Unset uses the platform default; explicitly empty
// disables injection for a deployment that does not install the proxy.
func EgressProxyURL() (string, error) {
	raw, set := os.LookupEnv("EGRESS_PROXY_URL")
	if !set {
		return DefaultEgressProxyURL, nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid EGRESS_PROXY_URL %q: must be an absolute http or https URL", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// EgressNoProxy returns EGRESS_NO_PROXY, the destinations that bypass the
// egress proxy. An unset or empty value uses the platform defaults, which keep
// the gateway, the Collector and in-cluster Services off the proxy.
func EgressNoProxy() string {
	raw, set := os.LookupEnv("EGRESS_NO_PROXY")
	if !set {
		return DefaultEgressNoProxy
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultEgressNoProxy
	}
	return raw
}

// TemporalHostPort returns TEMPORAL_HOSTPORT, the Temporal frontend address.
// An empty value uses the local development default.
func TemporalHostPort() (string, error) {
	raw := strings.TrimSpace(os.Getenv("TEMPORAL_HOSTPORT"))
	if raw == "" {
		raw = DefaultTemporalHostPort
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("invalid TEMPORAL_HOSTPORT %q: must be host:port such as localhost:7233", raw)
	}
	return raw, nil
}

// TemporalNamespace returns TEMPORAL_NAMESPACE, or "default".
func TemporalNamespace() (string, error) {
	return nonEmptyDefault("TEMPORAL_NAMESPACE", DefaultTemporalNamespace)
}

// TemporalTaskQueue returns TEMPORAL_TASK_QUEUE, or "agentarch-runs".
func TemporalTaskQueue() (string, error) {
	return nonEmptyDefault("TEMPORAL_TASK_QUEUE", DefaultTemporalTaskQueue)
}

// WorkflowWorker reports whether this process should run the Temporal worker.
// It defaults to false so a developer can run the HTTP server without a
// worker and tests never start one by accident.
func WorkflowWorker() (bool, error) {
	raw := strings.TrimSpace(os.Getenv("WORKFLOW_WORKER"))
	if raw == "" {
		return false, nil
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid WORKFLOW_WORKER %q: must be a boolean such as true", raw)
	}
	return enabled, nil
}

// FactorySourceDir returns FACTORY_SOURCE_DIR, the directory holding the
// team-owned factory definitions. Empty disables the in-process sync; a
// deployment mounts the directory and lets factoryctl publish it instead.
func FactorySourceDir() (string, error) {
	return strings.TrimSpace(os.Getenv("FACTORY_SOURCE_DIR")), nil
}

// FactorySyncInterval returns FACTORY_SYNC_INTERVAL, or
// DefaultFactorySyncInterval when it is unset. It rejects values that are not
// a positive duration.
func FactorySyncInterval() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("FACTORY_SYNC_INTERVAL"))
	if raw == "" {
		return DefaultFactorySyncInterval, nil
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		return 0, fmt.Errorf(
			"invalid FACTORY_SYNC_INTERVAL %q: must be a positive duration such as 30s", raw,
		)
	}
	return interval, nil
}

// FactoryWorkspaces returns FACTORY_WORKSPACES as the platform's publication
// allow-list. Empty means none: a workspace folder a team merged is not
// published, and its agents cannot run, until the platform names it here. A
// folder outside the list is skipped, not fatal, so a definition can land
// before the platform enables it.
func FactoryWorkspaces() ([]string, error) {
	raw := strings.TrimSpace(os.Getenv("FACTORY_WORKSPACES"))
	if raw == "" {
		// Non-nil so the caller can tell "publish none" from the factory
		// loader's "validate every folder" zero value.
		return []string{}, nil
	}
	parts := strings.Split(raw, ",")
	workspaces := make([]string, 0, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			return nil, fmt.Errorf("invalid FACTORY_WORKSPACES %q: contains an empty entry", raw)
		}
		if strings.ContainsAny(name, " \t\r\n") {
			return nil, fmt.Errorf("invalid FACTORY_WORKSPACES %q: workspace %q contains whitespace", raw, name)
		}
		workspaces = append(workspaces, name)
	}
	return workspaces, nil
}

// Defaults for the platform ceilings on a workspace's run policy. They match
// the factory loader's own defaults, which apply when no option is passed.
const (
	DefaultPolicyMaxTimeoutSeconds = 86400
	DefaultPolicyMaxBudgetUSD      = 50.0
)

// AllowedImageRegistries returns ALLOWED_IMAGE_REGISTRIES: the comma-separated
// registries a team-pinned runtime image may come from. Empty means the
// platform has not narrowed registries; the digest rule still applies.
func AllowedImageRegistries() ([]string, error) {
	values, err := listSetting("ALLOWED_IMAGE_REGISTRIES")
	if err != nil {
		return nil, err
	}
	for _, value := range values {
		if err := factory.ValidateRegistryEntry(value); err != nil {
			return nil, fmt.Errorf("invalid ALLOWED_IMAGE_REGISTRIES entry %q: %v", value, err)
		}
	}
	return values, nil
}

// RuntimeHarnessBase returns RUNTIME_HARNESS_BASE: the platform's current
// harness base reference, <repository>@sha256:<64 hex>. A runtime recipe must
// build from exactly this base digest; empty fails closed when a recipe is
// published. The factory loader validates the reference shape and repository;
// this function rejects the all-zero/all-f placeholder digest so it can never
// be configured as a live base.
func RuntimeHarnessBase() (string, error) {
	raw := strings.TrimSpace(os.Getenv("RUNTIME_HARNESS_BASE"))
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("invalid RUNTIME_HARNESS_BASE: must not contain whitespace")
	}
	if usesPlaceholderHarnessDigest(raw) {
		return "", fmt.Errorf("invalid RUNTIME_HARNESS_BASE: uses the placeholder harness base digest; set the published digest from runtimes/harness-base.yaml")
	}
	return raw, nil
}

// usesPlaceholderHarnessDigest reports whether an image reference ends in an
// all-zero or all-f sha256 placeholder digest.
func usesPlaceholderHarnessDigest(reference string) bool {
	at := strings.LastIndex(reference, "@sha256:")
	if at < 0 {
		return false
	}
	hex := strings.ToLower(reference[at+len("@sha256:"):])
	if len(hex) != 64 || strings.Trim(hex, "0123456789abcdef") != "" {
		return false
	}
	return strings.Trim(hex, "0") == "" || strings.Trim(hex, "f") == ""
}

// MCPAllowedHosts returns MCP_ALLOWED_HOSTS: the comma-separated hosts an
// mcp.yaml endpoint may name. Empty approves no host, so a declared server
// fails until the platform lists its host.
func MCPAllowedHosts() ([]string, error) {
	return listSetting("MCP_ALLOWED_HOSTS")
}

// GitRepositories returns GIT_REPOSITORIES: the platform-owned
// workspace-to-repository allowlist a coding or verify run may clone, in the
// form "workspace=owner/repo,workspace=owner/repo2,workspace2=owner/repo3".
// Repeating a workspace adds another repository to that workspace's list. It
// is platform configuration so a team file cannot aim a run at another
// repository. Empty disables repository runs; create refuses one with that
// workspace named.
func GitRepositories() (map[string][]string, error) {
	raw := strings.TrimSpace(os.Getenv("GIT_REPOSITORIES"))
	repositories := map[string][]string{}
	if raw == "" {
		return repositories, nil
	}
	seen := map[string]map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		name, repository, found := strings.Cut(strings.TrimSpace(part), "=")
		name = strings.TrimSpace(name)
		repository = strings.TrimSpace(repository)
		if !found || name == "" || repository == "" {
			return nil, fmt.Errorf(
				"invalid GIT_REPOSITORIES %q: entries must look like workspace=owner/repo", raw,
			)
		}
		parts := strings.Split(repository, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf(
				"invalid GIT_REPOSITORIES %q: repository %q is not owner/repo", raw, repository,
			)
		}
		key := strings.ToLower(repository)
		if seen[name] == nil {
			seen[name] = map[string]bool{}
		}
		if seen[name][key] {
			continue
		}
		seen[name][key] = true
		repositories[name] = append(repositories[name], repository)
	}
	return repositories, nil
}

// PolicyMaxTimeoutSeconds returns POLICY_MAX_TIMEOUT_SECONDS, or the platform
// default. A workspace policy above it is a publish error.
func PolicyMaxTimeoutSeconds() (int, error) {
	raw := strings.TrimSpace(os.Getenv("POLICY_MAX_TIMEOUT_SECONDS"))
	if raw == "" {
		return DefaultPolicyMaxTimeoutSeconds, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf(
			"invalid POLICY_MAX_TIMEOUT_SECONDS %q: must be a positive integer", raw,
		)
	}
	return value, nil
}

// PolicyMaxBudgetUSD returns POLICY_MAX_BUDGET_USD, or the platform default. A
// workspace policy above it is a publish error.
func PolicyMaxBudgetUSD() (float64, error) {
	raw := strings.TrimSpace(os.Getenv("POLICY_MAX_BUDGET_USD"))
	if raw == "" {
		return DefaultPolicyMaxBudgetUSD, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf(
			"invalid POLICY_MAX_BUDGET_USD %q: must be a positive amount such as 50", raw,
		)
	}
	return value, nil
}

func listSetting(name string) ([]string, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		// Non-nil so a caller can tell "configured empty" from "unset".
		return []string{}, nil
	}
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value == "" {
			return nil, fmt.Errorf("invalid %s %q: contains an empty entry", name, raw)
		}
		if strings.ContainsAny(value, " \t\r\n") {
			return nil, fmt.Errorf("invalid %s %q: entry %q contains whitespace", name, raw, value)
		}
		values = append(values, value)
	}
	return values, nil
}

// ClaimsIssuer returns AGENTARCH_CLAIMS_ISSUER, or the platform default.
func ClaimsIssuer() (string, error) {
	return nonEmptyDefault("AGENTARCH_CLAIMS_ISSUER", DefaultClaimsIssuer)
}

// ClaimsAudience returns AGENTARCH_CLAIMS_AUDIENCE, or the platform default.
func ClaimsAudience() (string, error) {
	return nonEmptyDefault("AGENTARCH_CLAIMS_AUDIENCE", DefaultClaimsAudience)
}

// ClaimsPrivateKey returns AGENTARCH_CLAIMS_PRIVATE_KEY, a PEM-encoded P-256
// key. The value is never echoed. An empty value lets the caller generate an
// ephemeral key in development.
func ClaimsPrivateKey() (string, error) {
	return strings.TrimSpace(os.Getenv("AGENTARCH_CLAIMS_PRIVATE_KEY")), nil
}

// ClaimsPrivateKeyFile returns AGENTARCH_CLAIMS_PRIVATE_KEY_FILE, a path to a
// PEM-encoded P-256 key. The caller reads the file.
func ClaimsPrivateKeyFile() (string, error) {
	raw := strings.TrimSpace(os.Getenv("AGENTARCH_CLAIMS_PRIVATE_KEY_FILE"))
	if raw == "" {
		return "", nil
	}
	return raw, nil
}

func httpURL(name, def string) (string, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid %s %q: must be an absolute http or https URL", name, raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

func nonEmptyDefault(name, def string) (string, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def, nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("invalid %s %q: must not contain whitespace", name, raw)
	}
	return raw, nil
}

// RuntimeBuilder returns the platform-hosted runtime builder configuration.
// Every value is non-secret; the agentarch-builder App credential is read from
// a Kubernetes Secret named by RUNTIME_BUILD_APP_SECRET, never from the
// environment or chart values.
func RuntimeBuilder() (runtimebuild.Config, error) {
	cfg := runtimebuild.Config{}
	rawEnabled := strings.TrimSpace(os.Getenv("RUNTIME_BUILDER_ENABLED"))
	if rawEnabled != "" {
		enabled, err := strconv.ParseBool(rawEnabled)
		if err != nil {
			return cfg, fmt.Errorf("invalid RUNTIME_BUILDER_ENABLED %q: must be true or false", rawEnabled)
		}
		cfg.Enabled = enabled
	}
	rawProvider := strings.ToLower(strings.TrimSpace(os.Getenv("RUNTIME_BUILD_PROVIDER")))
	switch rawProvider {
	case "", runtimebuild.ProviderNone, runtimebuild.ProviderGitHub:
	default:
		return cfg, fmt.Errorf("invalid RUNTIME_BUILD_PROVIDER %q: must be %q or %q",
			rawProvider, runtimebuild.ProviderNone, runtimebuild.ProviderGitHub)
	}
	if rawProvider == "" {
		if cfg.Enabled {
			rawProvider = runtimebuild.ProviderGitHub
		} else {
			rawProvider = runtimebuild.ProviderNone
		}
	}
	if cfg.Enabled && rawProvider == runtimebuild.ProviderNone {
		return cfg, fmt.Errorf("invalid RUNTIME_BUILD_PROVIDER %q: runtimeBuilder.enabled=true requires provider=%s",
			runtimebuild.ProviderNone, runtimebuild.ProviderGitHub)
	}
	cfg.Provider = rawProvider
	cfg.PlatformRepository = strings.TrimSpace(os.Getenv("RUNTIME_BUILD_PLATFORM_REPOSITORY"))
	cfg.WorkflowRef = strings.TrimSpace(os.Getenv("RUNTIME_BUILD_WORKFLOW_REF"))
	cfg.WorkflowFile = strings.TrimSpace(os.Getenv("RUNTIME_BUILD_WORKFLOW_FILE"))
	registry, err := envAliasPair("RUNTIME_IMAGE_REGISTRY", "RUNTIME_BUILD_REGISTRY")
	if err != nil {
		return cfg, err
	}
	cfg.Registry = registry
	imagePrefix, err := envAliasPair("RUNTIME_IMAGE_PREFIX", "RUNTIME_BUILD_IMAGE_PREFIX")
	if err != nil {
		return cfg, err
	}
	cfg.ImagePrefix = imagePrefix
	cfg.ConfigRepository = strings.TrimSpace(os.Getenv("RUNTIME_BUILD_CONFIG_REPOSITORY"))
	cfg.AppSecret = strings.TrimSpace(os.Getenv("RUNTIME_BUILD_APP_SECRET"))
	harnessBase, err := RuntimeHarnessBase()
	if err != nil {
		return cfg, err
	}
	if err := factory.ValidateConfiguredHarnessBase(harnessBase); err != nil {
		return cfg, fmt.Errorf("invalid RUNTIME_HARNESS_BASE: %v", err)
	}
	cfg.HarnessBase = harnessBase
	registries, err := AllowedImageRegistries()
	if err != nil {
		return cfg, err
	}
	cfg.AllowedRegistries = registries
	repositories, err := listSetting("RUNTIME_BUILD_CONFIG_REPOSITORIES")
	if err != nil {
		return cfg, err
	}
	cfg.ConfigRepositories = repositories
	principals, err := listSetting("RUNTIME_BUILD_ALLOWED_PRINCIPALS")
	if err != nil {
		return cfg, err
	}
	cfg.AllowedPrincipals = principals
	if raw := strings.TrimSpace(os.Getenv("RUNTIME_BUILD_CONCURRENCY")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 {
			return cfg, fmt.Errorf("invalid RUNTIME_BUILD_CONCURRENCY %q: must be a positive integer", raw)
		}
		cfg.Concurrency = value
	}
	if raw := strings.TrimSpace(os.Getenv("RUNTIME_BUILD_TIMEOUT")); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			return cfg, fmt.Errorf("invalid RUNTIME_BUILD_TIMEOUT %q: must be a positive duration such as 45m", raw)
		}
		if value > runtimebuild.MaxBuildTimeout {
			value = runtimebuild.MaxBuildTimeout
		}
		cfg.BuildTimeout = value
	}
	if raw := strings.TrimSpace(os.Getenv("RUNTIME_BUILD_POLL_INTERVAL")); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			return cfg, fmt.Errorf("invalid RUNTIME_BUILD_POLL_INTERVAL %q: must be a positive duration such as 10s", raw)
		}
		cfg.PollInterval = value
	}
	return cfg.Normalize(), nil
}

// envAliasPair resolves a canonical env name and its legacy alias. Both
// non-empty values must be equal; the canonical value wins (which equals the
// legacy value when both are set). Empty means the caller's default applies.
func envAliasPair(canonicalName, legacyName string) (string, error) {
	canonical := strings.TrimSpace(os.Getenv(canonicalName))
	legacy := strings.TrimSpace(os.Getenv(legacyName))
	if canonical != "" && legacy != "" && canonical != legacy {
		return "", fmt.Errorf("invalid runtime builder configuration: %s %q and %s %q are both set and differ; configure one",
			canonicalName, canonical, legacyName, legacy)
	}
	if canonical != "" {
		return canonical, nil
	}
	return legacy, nil
}

func serviceToken(name string) (string, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		// Never echo the value: it is a credential.
		return "", fmt.Errorf("invalid %s: must not contain whitespace", name)
	}
	return raw, nil
}
