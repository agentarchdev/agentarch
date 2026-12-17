package runtimebuild

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Defaults for runtime builder configuration. Values mirror
// ledger/specs/runtime-builder.md §12 and the chart values.
const (
	DefaultPlatformRepository = "agentarchdev/agentarch"
	DefaultWorkflowRef        = "main"
	DefaultWorkflowFile       = "runtime-build.yml"
	DefaultRegistry           = "ghcr.io"
	DefaultImagePrefix        = "agentarchdev/agentarch/runtimes"
	DefaultConcurrency        = 1
	DefaultBuildTimeout       = 45 * time.Minute
	MaxBuildTimeout           = 60 * time.Minute
	DefaultPollInterval       = 10 * time.Second
	DefaultConfigRepository   = "agentarchdev/agentarch-config"
	DefaultAppSecret          = "agentarch-builder"
	MaxBuildsPageSize         = 100
	DefaultBuildsPageSize     = 50
	// ProviderNone means AgentArch does not dispatch, poll, propose pins or
	// sweep bases; prebuilt images are validated by factory loading only.
	ProviderNone = "none"
	// ProviderGitHub is the existing platform-hosted GitHub Actions builder.
	ProviderGitHub = "github"
)

// Config is the runtime builder's platform configuration. It is populated from
// the control-plane environment by internal/config and chart values by
// deploy/templates.
type Config struct {
	Enabled            bool
	Provider           string
	PlatformRepository string
	WorkflowRef        string
	WorkflowFile       string
	Registry           string
	ImagePrefix        string
	HarnessBase        string
	ConfigRepository   string
	ConfigRepositories []string
	AllowedRegistries  []string
	Concurrency        int
	BuildTimeout       time.Duration
	PollInterval       time.Duration
	AllowedPrincipals  []string
	AppSecret          string
	LogLimitBytes      int
}

// Normalize fills defaults and normalizes derived values.
func (c Config) Normalize() Config {
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	if c.Provider == "" {
		if c.Enabled {
			c.Provider = ProviderGitHub
		} else {
			c.Provider = ProviderNone
		}
	}
	if strings.TrimSpace(c.PlatformRepository) == "" {
		c.PlatformRepository = DefaultPlatformRepository
	}
	if strings.TrimSpace(c.WorkflowRef) == "" {
		c.WorkflowRef = DefaultWorkflowRef
	}
	if strings.TrimSpace(c.WorkflowFile) == "" {
		c.WorkflowFile = DefaultWorkflowFile
	}
	if strings.TrimSpace(c.Registry) == "" {
		c.Registry = DefaultRegistry
	}
	if strings.TrimSpace(c.ImagePrefix) == "" {
		c.ImagePrefix = DefaultImagePrefix
	}
	if strings.TrimSpace(c.ConfigRepository) == "" {
		c.ConfigRepository = DefaultConfigRepository
	}
	if strings.TrimSpace(c.AppSecret) == "" {
		c.AppSecret = DefaultAppSecret
	}
	if c.Concurrency <= 0 {
		c.Concurrency = DefaultConcurrency
	}
	if c.BuildTimeout <= 0 {
		c.BuildTimeout = DefaultBuildTimeout
	}
	if c.BuildTimeout > MaxBuildTimeout {
		c.BuildTimeout = MaxBuildTimeout
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.LogLimitBytes <= 0 {
		c.LogLimitBytes = MaxLogText
	}
	if c.LogLimitBytes > MaxLogText {
		c.LogLimitBytes = MaxLogText
	}
	c.Registry = strings.TrimSpace(c.Registry)
	c.Registry = strings.TrimSuffix(c.Registry, "/")
	c.ImagePrefix = strings.Trim(strings.TrimSpace(c.ImagePrefix), "/")
	c.PlatformRepository = strings.TrimSpace(c.PlatformRepository)
	c.ConfigRepository = strings.TrimSpace(c.ConfigRepository)
	c.HarnessBase = strings.TrimSpace(c.HarnessBase)
	c.WorkflowFile = strings.TrimPrefix(strings.TrimSpace(c.WorkflowFile), ".github/workflows/")
	c.WorkflowRef = strings.TrimSpace(c.WorkflowRef)
	return c
}

// Configured reports whether the builder has the minimum platform
// configuration to accept requests: a live harness base and an allowed image
// registry for the derived image path.
func (c Config) Configured() bool {
	if c.HarnessBase == "" {
		return false
	}
	if err := factory.ValidateConfiguredHarnessBase(c.HarnessBase); err != nil {
		return false
	}
	return c.PlatformRepository != "" && c.WorkflowRef != "" && c.WorkflowFile != ""
}

// ConfigRepositoriesList returns all platform-configured config repositories,
// default first, without duplicates.
func (c Config) ConfigRepositoriesList() []string {
	seen := map[string]bool{}
	var out []string
	add := func(repo string) {
		repo = strings.TrimSpace(repo)
		if repo == "" || seen[repo] {
			return
		}
		seen[repo] = true
		out = append(out, repo)
	}
	add(c.ConfigRepository)
	for _, repo := range c.ConfigRepositories {
		add(repo)
	}
	return out
}

// TimeoutMinutes converts a configured build timeout into the whole-minute
// workflow job timeout, bounded to [1, MaxBuildTimeout].
func TimeoutMinutes(d time.Duration) int {
	if d <= 0 {
		d = DefaultBuildTimeout
	}
	if d > MaxBuildTimeout {
		d = MaxBuildTimeout
	}
	minutes := int(d / time.Minute)
	if d%time.Minute != 0 {
		minutes++
	}
	if minutes < 1 {
		minutes = 1
	}
	if max := int(MaxBuildTimeout / time.Minute); minutes > max {
		minutes = max
	}
	return minutes
}

// ImageRepositoryFor derives the canonical image repository for a runtime:
// <registry>/<imagePrefix>/<runtime>.
func (c Config) ImageRepositoryFor(runtime string) string {
	c = c.Normalize()
	return c.Registry + "/" + c.ImagePrefix + "/" + runtime
}

// EffectiveEnabled reports whether the runtime builder is active in this
// deployment: explicitly enabled and backed by the GitHub provider. A disabled
// builder or provider=none fails closed for every build route and worker tick.
func (c Config) EffectiveEnabled() bool {
	c = c.Normalize()
	return c.Enabled && c.Provider == ProviderGitHub
}

// ImageRegistryAllowed checks the derived image repository against
// ALLOWED_IMAGE_REGISTRIES. Empty fails closed, matching the factory loader's
// snapshot validation.
func (c Config) ImageRegistryAllowed(imageRepository string) bool {
	return RegistryAllowed(c.Registry, imageRepository, c.AllowedRegistries)
}

// RegistryAllowed reports whether an image repository is in the allow-list
// under the shared factory §1.3 contract: a bare entry matches the registry
// host exactly, and a host/path entry matches the host plus repository path at
// a boundary. registry is retained for callers of the TASK-156 signature; the
// repository carries the authoritative host.
func RegistryAllowed(registry, imageRepository string, allowed []string) bool {
	if len(allowed) == 0 {
		return false
	}
	if factory.RepositoryAllowed(imageRepository, allowed) {
		return true
	}
	// Accept a repository passed without an explicit registry host, for
	// example "<prefix>/<runtime>" intended under registry.
	first := imageRepository
	if at := strings.Index(imageRepository, "/"); at >= 0 {
		first = imageRepository[:at]
	}
	hostless := !strings.ContainsAny(first, ".:") && !strings.EqualFold(first, "localhost")
	if hostless {
		if host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(registry)), "/"); host != "" {
			if at := strings.Index(host, "/"); at >= 0 {
				host = host[:at]
			}
			candidate := host + "/" + strings.TrimLeft(imageRepository, "/")
			return factory.RepositoryAllowed(candidate, allowed)
		}
	}
	return false
}

// PrincipalAllowed enforces RUNTIME_BUILD_ALLOWED_PRINCIPALS. An empty list
// fails closed except for the development dev bearer (zero principal). An
// explicit "*" entry allows any authenticated principal, including in
// production where the operator opted in explicitly.
func PrincipalAllowed(allowed []string, dev bool, subject, login string) bool {
	if len(allowed) == 0 {
		// Development deployments may allow the static dev bearer (zero
		// principal); production fails closed.
		return dev && subject == "" && login == ""
	}
	for _, entry := range allowed {
		entry = strings.TrimSpace(entry)
		if entry == "*" {
			return true
		}
		if entry == "" {
			continue
		}
		if subject != "" && (entry == subject || entry == "subject:"+subject) {
			return true
		}
		if login != "" && (entry == login || entry == "login:"+login || entry == "subject:"+login) {
			return true
		}
	}
	return false
}

// RecipeReadError is a typed config-repository read error mapped to the
// bounded recipe_fetch taxonomy.
type RecipeReadError struct {
	Kind   string // commit_not_found | recipe_not_found | fetch_unauthorized | fetch_failed
	Detail string
}

func (e *RecipeReadError) Error() string {
	if e.Detail == "" {
		return "recipe fetch failed: " + e.Kind
	}
	return e.Detail
}

// FetchFailure converts a reader error into the API's failure error.
func FetchFailure(err error) *FailureError {
	var readErr *RecipeReadError
	if errors.As(err, &readErr) {
		reason := readErr.Kind
		switch reason {
		case "commit_not_found", "recipe_not_found", "fetch_unauthorized", "fetch_failed":
		default:
			reason = "fetch_failed"
		}
		detail := readErr.Detail
		if detail == "" {
			detail = "recipe fetch failed"
		}
		return NewFetchError(reason, "%s", Scrub(detail))
	}
	return NewFetchError("fetch_failed", "%s", Scrub(err.Error()))
}

// ConfigRepositoryReader reads recipes and repository state from a configured
// configuration repository. Implementations use the agentarch-builder App's
// read-only config-repo token; tests use a fake.
type ConfigRepositoryReader interface {
	ReadRecipe(ctx context.Context, repository, commit, path string) ([]byte, error)
	DefaultBranch(ctx context.Context, repository string) (string, error)
	BranchHead(ctx context.Context, repository, branch string) (string, error)
	ListRecipes(ctx context.Context, repository, ref string) ([]string, error)
	PathExists(ctx context.Context, repository, ref, path string) (bool, error)
}

// RecipeReader is the narrow reader the API validation path needs.
type RecipeReader interface {
	ReadRecipe(ctx context.Context, repository, commit, path string) ([]byte, error)
}
