package runtimebuild

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

var runtimeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// PreparedBuild is a validated build request ready to persist. Field values
// are all platform-controlled or validated before creation.
type PreparedBuild struct {
	Repository         string
	RecipeCommit       string
	RecipePath         string
	Runtime            string
	RecipeDigest       string
	RecipeYAML         string
	Recipe             factory.Recipe
	BaseImage          string
	BaseDigest         string
	Platforms          []string
	Trigger            string
	PreviousBaseDigest string
	ImageRepository    string
	RequestedBy        RequestedBy
	RequestHash        string
}

// ContentKey is the identical-build key: a duplicate returns the existing
// build instead of spending a second build.
func (p PreparedBuild) ContentKey() string {
	return NewRequestHash(p.Repository, p.RecipeCommit, p.RecipeDigest, p.BaseDigest,
		strings.Join(p.Platforms, ","), p.Trigger)
}

// ContentKeyForBuild derives the content key from a stored build record.
func ContentKeyForBuild(b Build) string {
	platforms := append([]string(nil), b.Platforms.Requested...)
	sort.Strings(platforms)
	return NewRequestHash(b.Recipe.Repository, b.Recipe.Commit, b.Recipe.Digest,
		b.Base.Digest, strings.Join(platforms, ","), b.Trigger)
}

// RequestHashFor derives the idempotency request hash from the public body
// fields, normalizing omitted optional values to their defaults.
func RequestHashFor(req CreateRequest, cfg Config) string {
	cfg = cfg.Normalize()
	repository := strings.TrimSpace(req.Repository)
	if repository == "" {
		repository = cfg.ConfigRepository
	}
	recipePath := strings.TrimSpace(req.RecipePath)
	if recipePath == "" && strings.TrimSpace(req.Runtime) != "" {
		recipePath = RecipeFileName(strings.TrimSpace(req.Runtime))
	}
	platforms := append([]string(nil), req.Platforms...)
	if len(platforms) == 0 {
		platforms = append(platforms, factory.DefaultRuntimePlatforms...)
	}
	platforms = normalizePlatforms(platforms)
	return NewRequestHash(repository, strings.ToLower(strings.TrimSpace(req.Commit)),
		strings.TrimSpace(req.Runtime), recipePath, strings.Join(platforms, ","))
}

// ValidateCreate performs the synchronous request validation before any
// GitHub call or write, fetches and validates the recipe, and returns the
// prepared build.
func ValidateCreate(ctx context.Context, cfg Config, reader RecipeReader, req CreateRequest, requestedBy RequestedBy) (PreparedBuild, *FailureError) {
	cfg = cfg.Normalize()
	var prepared PreparedBuild

	runtime := strings.TrimSpace(req.Runtime)
	if runtime == "" {
		return prepared, NewValidationError("bad_request", "runtime is required")
	}
	if !runtimeNamePattern.MatchString(runtime) {
		return prepared, NewValidationError("bad_request",
			"runtime %q must match %s", runtime, runtimeNamePattern.String())
	}

	commit := strings.ToLower(strings.TrimSpace(req.Commit))
	if len(commit) != 40 {
		return prepared, NewValidationError("bad_request", "commit must be a full 40-character hexadecimal commit SHA")
	}
	if _, err := hex.DecodeString(commit); err != nil {
		return prepared, NewValidationError("bad_request", "commit must be a full 40-character hexadecimal commit SHA")
	}

	repository := strings.TrimSpace(req.Repository)
	if repository == "" {
		repository = cfg.ConfigRepository
	}
	if repository == "" {
		return prepared, NewValidationError("bad_request", "repository is required: no default config repository is configured")
	}
	if !configuredRepository(cfg, repository) {
		return prepared, NewValidationError("bad_request",
			"repository %q is not a platform-configured config repository", repository)
	}

	recipePath := strings.TrimSpace(req.RecipePath)
	if recipePath == "" {
		recipePath = RecipeFileName(runtime)
	}
	if err := validateRecipePath(recipePath, runtime); err != nil {
		return prepared, NewValidationError("bad_request", "%v", err)
	}

	if len(req.Platforms) > 0 {
		if err := validateRequestedPlatforms(req.Platforms); err != nil {
			return prepared, NewValidationError("platforms_invalid", "%v", err)
		}
	}

	if strings.TrimSpace(cfg.HarnessBase) == "" {
		return prepared, &FailureError{Status: 503, Stage: StageValidation, Reason: "bad_request",
			Message: "runtime builder is not configured: the platform harness base is unset"}
	}

	raw, err := reader.ReadRecipe(ctx, repository, commit, recipePath)
	if err != nil {
		if errors.Is(err, ErrRecipeTooLarge) {
			return prepared, NewValidationError("recipe_too_large",
				"recipe exceeds the %d byte maximum", factory.MaxRecipeBytes)
		}
		return prepared, FetchFailure(err)
	}
	if len(raw) > factory.MaxRecipeBytes {
		return prepared, NewValidationError("recipe_too_large",
			"recipe is %d bytes; the maximum is %d", len(raw), factory.MaxRecipeBytes)
	}

	recipe, failure := ValidateRecipeBytes(recipePath, runtime, raw, cfg.HarnessBase)
	if failure != nil {
		return prepared, failure
	}

	// Effective platforms: explicit request, else recipe, else default.
	platforms := append([]string(nil), req.Platforms...)
	if len(platforms) == 0 {
		platforms = recipe.RecipePlatforms()
	}
	if len(platforms) == 0 {
		platforms = append([]string(nil), factory.DefaultRuntimePlatforms...)
	}
	platforms = normalizePlatforms(platforms)
	if err := validateRequestedPlatforms(platforms); err != nil {
		return prepared, NewValidationError("platforms_invalid", "%v", err)
	}

	baseImage, baseDigest := splitReference(recipe.Base)

	imageRepository := cfg.ImageRepositoryFor(runtime)
	if !cfg.ImageRegistryAllowed(imageRepository) {
		return prepared, NewValidationError("registry_not_allowed",
			"image registry %q is not allowed by ALLOWED_IMAGE_REGISTRIES", cfg.Registry)
	}

	prepared = PreparedBuild{
		Repository:      repository,
		RecipeCommit:    commit,
		RecipePath:      recipePath,
		Runtime:         runtime,
		RecipeDigest:    factory.RecipeDigest(raw),
		RecipeYAML:      string(raw),
		Recipe:          recipe,
		BaseImage:       baseImage,
		BaseDigest:      baseDigest,
		Platforms:       platforms,
		Trigger:         TriggerRequest,
		ImageRepository: imageRepository,
		RequestedBy:     requestedBy,
	}
	prepared.RequestHash = NewRequestHash(prepared.Repository, prepared.RecipeCommit,
		prepared.Runtime, prepared.RecipePath, strings.Join(platforms, ","))
	return prepared, nil
}

// ValidateRecipeBytes validates recipe bytes with the shared Phase 2a
// validator and maps findings to the bounded validation reasons.
func ValidateRecipeBytes(path, expectedName string, raw []byte, harnessBase string) (factory.Recipe, *FailureError) {
	if len(raw) > factory.MaxRecipeBytes {
		return factory.Recipe{}, NewValidationError("recipe_too_large",
			"recipe is %d bytes; the maximum is %d", len(raw), factory.MaxRecipeBytes)
	}
	recipe, errs := factory.ValidateRecipe(path, raw, factory.RecipeValidationOptions{
		HarnessBase:  harnessBase,
		ExpectedName: expectedName,
	})
	if len(errs) == 0 {
		return recipe, nil
	}
	reason := "recipe_invalid"
	for _, err := range errs {
		text := err.Error()
		switch {
		case strings.Contains(text, "must match the file name"):
			reason = "recipe_name_mismatch"
		case strings.Contains(text, "must be the platform harness base"),
			strings.Contains(text, "platform harness base") && strings.Contains(text, "must be"):
			reason = "base_not_harness"
		case strings.Contains(text, "digest does not match the current platform harness base"),
			strings.Contains(text, "placeholder harness base digest"),
			strings.Contains(text, "configured platform harness base"):
			reason = "base_digest_mismatch"
		case strings.Contains(text, "secret"), strings.Contains(text, "credential"),
			strings.Contains(text, "API key"), strings.Contains(text, "token"):
			reason = "secret_like_literal"
		}
		if reason != "recipe_invalid" {
			break
		}
	}
	return factory.Recipe{}, NewValidationError(reason, "%s", joinFieldErrors(errs))
}

func configuredRepository(cfg Config, repository string) bool {
	for _, candidate := range cfg.ConfigRepositoriesList() {
		if strings.EqualFold(candidate, repository) {
			return true
		}
	}
	return false
}

// validateRecipePath requires the canonical relative recipe path
// runtimes/<runtime>.yaml. The Phase 2a loader only activates a pin whose
// recipe path matches the recipe name, so accepting a nested path here would
// produce a pin that can never become selectable.
func validateRecipePath(path, runtime string) error {
	if path != strings.TrimSpace(path) {
		return errors.New("recipe_path must not have leading or trailing whitespace")
	}
	if strings.HasPrefix(path, "/") || strings.Contains(path, "\\") {
		return errors.New("recipe_path must be a relative POSIX path under runtimes/")
	}
	if !strings.HasPrefix(path, "runtimes/") || !strings.HasSuffix(path, ".yaml") {
		return errors.New("recipe_path must be under runtimes/ and end with .yaml")
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return errors.New("recipe_path must not contain empty or dot path segments")
		}
	}
	if len(path) > 256 {
		return errors.New("recipe_path is too long")
	}
	if want := RecipeFileName(runtime); path != want {
		return fmt.Errorf("recipe_path must be %q for runtime %q", want, runtime)
	}
	return nil
}

func validateRequestedPlatforms(platforms []string) error {
	if len(platforms) == 0 {
		return errors.New("platforms must not be empty")
	}
	seen := map[string]bool{}
	hasAMD64 := false
	for _, platform := range platforms {
		if !supportedPlatform(platform) {
			return errors.New("unsupported platform " + platform + "; supported: " +
				strings.Join(factory.SupportedRuntimePlatforms, ", "))
		}
		if seen[platform] {
			return errors.New("duplicate platform " + platform)
		}
		seen[platform] = true
		if platform == "linux/amd64" {
			hasAMD64 = true
		}
	}
	if !hasAMD64 {
		return errors.New("platforms must include linux/amd64")
	}
	return nil
}

func supportedPlatform(platform string) bool {
	for _, candidate := range factory.SupportedRuntimePlatforms {
		if platform == candidate {
			return true
		}
	}
	return false
}

// normalizePlatforms returns a canonical-order copy of platforms.
func normalizePlatforms(platforms []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(platforms))
	for _, platform := range factory.SupportedRuntimePlatforms {
		for _, requested := range platforms {
			if requested == platform && !seen[platform] {
				seen[platform] = true
				out = append(out, platform)
			}
		}
	}
	// Preserve any unknown platform so validation reports it rather than
	// silently dropping it.
	for _, requested := range platforms {
		if !seen[requested] {
			seen[requested] = true
			out = append(out, requested)
		}
	}
	return out
}

func splitReference(reference string) (image, digest string) {
	at := strings.LastIndex(reference, "@")
	if at < 0 {
		return reference, ""
	}
	return reference[:at], reference[at+1:]
}

// ReplaceRecipeBase replaces the top-level base: line of a recipe document
// with base: <newBase>, preserving the rest of the file byte for byte.
func ReplaceRecipeBase(raw []byte, newBase string) ([]byte, bool) {
	text := string(raw)
	lines := strings.SplitAfter(text, "\n")
	replaced := false
	for i, line := range lines {
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trimmed, "base:") || strings.HasPrefix(trimmed, "base :") {
			ending := line[len(trimmed):]
			if ending == "" && i < len(lines)-1 {
				ending = ""
			}
			lines[i] = "base: " + newBase + ending
			replaced = true
			break
		}
	}
	if !replaced {
		return nil, false
	}
	return []byte(strings.Join(lines, "")), true
}

// PrepareBaseUpdate validates a recipe at the config default branch and
// produces the proposed recipe content with base replaced by newBase.
func PrepareBaseUpdate(cfg Config, repository, commit, runtime, recipePath, oldDigest, newBase string, raw []byte, requestedBy RequestedBy) (PreparedBuild, *FailureError) {
	cfg = cfg.Normalize()
	var prepared PreparedBuild
	if !runtimeNamePattern.MatchString(runtime) {
		return prepared, NewValidationError("bad_request", "runtime %q is not a valid runtime name", runtime)
	}
	if err := validateRecipePath(recipePath, runtime); err != nil {
		return prepared, NewValidationError("bad_request", "%v", err)
	}
	if len(raw) > factory.MaxRecipeBytes {
		return prepared, NewValidationError("recipe_too_large",
			"recipe is %d bytes; the maximum is %d", len(raw), factory.MaxRecipeBytes)
	}
	proposed, ok := ReplaceRecipeBase(raw, newBase)
	if !ok {
		return prepared, NewValidationError("recipe_invalid", "recipe has no top-level base field to update")
	}
	recipe, failure := ValidateRecipeBytes(recipePath, runtime, proposed, newBase)
	if failure != nil {
		return prepared, failure
	}
	baseImage, baseDigest := splitReference(recipe.Base)
	platforms := normalizePlatforms(recipe.RecipePlatforms())
	if len(platforms) == 0 {
		platforms = append([]string(nil), factory.DefaultRuntimePlatforms...)
	}
	if err := validateRequestedPlatforms(platforms); err != nil {
		return prepared, NewValidationError("platforms_invalid", "%v", err)
	}
	imageRepository := cfg.ImageRepositoryFor(runtime)
	if !cfg.ImageRegistryAllowed(imageRepository) {
		return prepared, NewValidationError("registry_not_allowed",
			"image registry %q is not allowed by ALLOWED_IMAGE_REGISTRIES", cfg.Registry)
	}
	prepared = PreparedBuild{
		Repository:         repository,
		RecipeCommit:       commit,
		RecipePath:         recipePath,
		Runtime:            runtime,
		RecipeDigest:       factory.RecipeDigest(proposed),
		RecipeYAML:         string(proposed),
		Recipe:             recipe,
		BaseImage:          baseImage,
		BaseDigest:         baseDigest,
		Platforms:          platforms,
		Trigger:            TriggerBaseUpdate,
		PreviousBaseDigest: oldDigest,
		ImageRepository:    imageRepository,
		RequestedBy:        requestedBy,
	}
	prepared.RequestHash = NewRequestHash(prepared.Repository, prepared.RecipeCommit,
		prepared.Runtime, prepared.RecipePath, strings.Join(platforms, ","), prepared.PreviousBaseDigest)
	return prepared, nil
}

// nowUTC is a seam for deterministic tests.
var nowUTC = func() time.Time { return time.Now().UTC() }
