package factory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// Runtime recipe bounds. A recipe is public, reviewed configuration that the
// platform builder consumes; the bounds keep it small enough to travel in a
// workflow dispatch input and a pod environment, and refuse secret material.
const (
	// MaxRecipeBytes bounds one recipe file. The builder passes recipe content
	// to a workflow_dispatch input, whose own limit is 65,535 characters.
	MaxRecipeBytes = 32 * 1024
	// MaxRecipeSetupCommands and MaxRecipeSetupCommandBytes bound the ordered
	// setup command list.
	MaxRecipeSetupCommands     = 64
	MaxRecipeSetupCommandBytes = 4096
	// MaxRecipeEnvEntries bounds the recipe's environment map.
	MaxRecipeEnvEntries    = 64
	MaxRecipeEnvKeyBytes   = 128
	MaxRecipeEnvValueBytes = 4096
	// MaxRecipeEgressHosts bounds the egress metadata list.
	MaxRecipeEgressHosts = 64
	// MaxRecipeHostBytes bounds one hostname.
	MaxRecipeHostBytes = 253
)

// SupportedRuntimePlatforms are the platforms a recipe may request. Every
// recipe must include linux/amd64; arm64 is opt-out, not opt-in.
var SupportedRuntimePlatforms = []string{"linux/amd64", "linux/arm64"}

// DefaultRuntimePlatforms is the platform set when a recipe omits platforms.
var DefaultRuntimePlatforms = []string{"linux/amd64", "linux/arm64"}

// Recipe is one validated runtime recipe, as declared in a configuration
// repository at runtimes/<name>.yaml.
type Recipe struct {
	// Name is the runtime and recipe name. It matches the file stem.
	Name string `yaml:"name"`
	// Base is the digest-pinned platform harness base the recipe builds from.
	Base string `yaml:"base"`
	// Setup is the ordered shell command list that installs languages, tools
	// and software into the image at build time.
	Setup []string `yaml:"setup"`
	// Env is the image environment the recipe declares. It is injected into
	// the run pod and cannot shadow an adapter-owned variable.
	Env map[string]string `yaml:"env"`
	// Defaults are optional command defaults a workspace inherits when it
	// declares no checks override.
	Defaults *RecipeDefaults `yaml:"defaults"`
	// EgressHosts is metadata naming the hosts the build and runtime need.
	// The deployment's egress allow-list remains the operator control; this
	// list is recorded and displayed, never enforced per runtime.
	EgressHosts []string `yaml:"egress_hosts"`
	// Platforms is the requested OCI platform set. Empty means the default
	// linux/amd64,linux/arm64; linux/amd64 is always required.
	Platforms []string `yaml:"platforms"`
}

// RecipeDefaults are the optional defaults a runtime recipe supplies to
// workspaces that do not override its commands.
type RecipeDefaults struct {
	// GateCommands are the coding gate commands a coding agent inherits.
	GateCommands []string `yaml:"gate_commands"`
	// VerifyCommands are the verification commands a verifier inherits and a
	// coding agent renders as acceptance criteria.
	VerifyCommands []string `yaml:"verify_commands"`
}

// RecipeValidationOptions supplies the platform's current harness base and
// the expected recipe name. The base digest is enforced: a recipe is valid
// only when it builds from the exact configured platform harness base.
type RecipeValidationOptions struct {
	// HarnessBase is the platform's current harness base reference,
	// <repository>@sha256:<64 hex>. Empty fails closed: a recipe cannot be
	// validated without knowing the current base digest. An all-zero or all-f
	// placeholder digest is rejected unless AllowPlaceholderHarnessBase is set
	// for pre-publication manifest validation.
	HarnessBase string
	// ExpectedName, when set, must equal the recipe's name (the file stem).
	ExpectedName string
	// AllowPlaceholderHarnessBase permits the all-zero/all-f placeholder digest
	// from a platform manifest for pre-publication recipe validation. It must
	// never be set for a configuration-repository load or live deployment base.
	AllowPlaceholderHarnessBase bool
}

// RecipeDigest returns the canonical digest of a recipe file: sha256 over the
// exact bytes the build was requested from. It is the value a pin records and
// compares against.
func RecipeDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ValidateRecipe decodes and validates one recipe file. Unknown fields are
// rejected, every finding is returned at once, and the base must equal the
// platform's configured harness base with a digest pin.
func ValidateRecipe(file string, raw []byte, opts RecipeValidationOptions) (Recipe, []error) {
	var recipe Recipe
	if len(raw) == 0 {
		return recipe, []error{fieldError(file, "", "is empty")}
	}
	if len(raw) > MaxRecipeBytes {
		return recipe, []error{fieldError(file, "",
			"must be at most %d bytes, got %d", MaxRecipeBytes, len(raw))}
	}
	if err := decodeStrictBytes(file, raw, &recipe); err != nil {
		var fieldErr *FieldError
		if errors.As(err, &fieldErr) {
			return recipe, []error{err}
		}
		var joined interface{ Unwrap() []error }
		if errors.As(err, &joined) {
			return recipe, joined.Unwrap()
		}
		return recipe, []error{err}
	}
	return recipe, validateRecipe(file, raw, recipe, opts)
}

// LoadRecipe reads and validates one recipe file from disk.
func LoadRecipe(path string, opts RecipeValidationOptions) (Recipe, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Recipe{}, "", fieldError(path, "", "%v", err)
	}
	recipe, errs := ValidateRecipe(path, raw, opts)
	if err := joinErrors(errs); err != nil {
		return Recipe{}, "", err
	}
	return recipe, RecipeDigest(raw), nil
}

func validateRecipe(file string, raw []byte, recipe Recipe, opts RecipeValidationOptions) []error {
	var errs []error

	if err := validateName(file, "name", recipe.Name); err != nil {
		errs = append(errs, err)
	}
	if opts.ExpectedName != "" && recipe.Name != "" && recipe.Name != opts.ExpectedName {
		errs = append(errs, fieldError(file, "name",
			"must match the file name %q, got %q", opts.ExpectedName, recipe.Name))
	}

	errs = append(errs, validateRecipeBase(file, recipe.Base, opts.HarnessBase, opts.AllowPlaceholderHarnessBase)...)

	if len(recipe.Setup) > MaxRecipeSetupCommands {
		errs = append(errs, fieldError(file, "setup",
			"must have at most %d commands, got %d", MaxRecipeSetupCommands, len(recipe.Setup)))
	}
	for i, command := range recipe.Setup {
		commandField := fmt.Sprintf("setup[%d]", i)
		if strings.TrimSpace(command) == "" {
			errs = append(errs, fieldError(file, commandField, "must not be empty"))
			continue
		}
		if len(command) > MaxRecipeSetupCommandBytes {
			errs = append(errs, fieldError(file, commandField,
				"must be at most %d bytes, got %d", MaxRecipeSetupCommandBytes, len(command)))
		}
		errs = append(errs, checkSecretLike(file, commandField, command)...)
	}

	errs = append(errs, validateRecipeEnv(file, recipe.Env)...)

	if recipe.Defaults != nil {
		errs = append(errs, validateCommandList(file, "defaults.gate_commands", recipe.Defaults.GateCommands, false)...)
		errs = append(errs, validateCommandList(file, "defaults.verify_commands", recipe.Defaults.VerifyCommands, false)...)
		for i, command := range recipe.Defaults.GateCommands {
			errs = append(errs, checkSecretLike(file, fmt.Sprintf("defaults.gate_commands[%d]", i), command)...)
		}
		for i, command := range recipe.Defaults.VerifyCommands {
			errs = append(errs, checkSecretLike(file, fmt.Sprintf("defaults.verify_commands[%d]", i), command)...)
		}
	}

	errs = append(errs, validateEgressHosts(file, recipe.EgressHosts)...)
	errs = append(errs, validateRecipePlatforms(file, recipe.Platforms)...)

	// Secret-like literals can appear anywhere; the field-specific checks above
	// name the common places, and this catches the rest (name, base, hosts).
	for _, text := range []string{recipe.Name, recipe.Base} {
		if reason := secretLikeReason(text); reason != "" {
			errs = append(errs, fieldError(file, "", "%s", reason))
		}
	}
	_ = raw
	return errs
}

// validateRecipeBase enforces the digest-pinned platform harness base. The
// configured base is required: without it the current digest is unknown and
// the recipe fails closed rather than accepting an arbitrary digest-pinned
// image. The all-zero/all-f placeholder is only accepted when validating
// against the pre-publication manifest.
func validateRecipeBase(file, base, harnessBase string, allowPlaceholder bool) []error {
	if strings.TrimSpace(base) == "" {
		return []error{fieldError(file, "base", "is required: pin the platform harness base by digest")}
	}
	if _, err := ParseImageReference(base); err != nil {
		return []error{fieldError(file, "base", "%v", err)}
	}
	if err := ValidateImageRepository(imageRepository(base)); err != nil {
		return []error{fieldError(file, "base", "must be a digest-pinned repository reference <registry>[:port]/<path>@sha256:<64 hex>: %v", err)}
	}
	if !allowPlaceholder {
		if digest, ok := digestFromReference(base); ok && isPlaceholderDigest(digest) {
			return []error{fieldError(file, "base",
				"uses the placeholder harness base digest; pin the published digest from runtimes/harness-base.yaml")}
		}
	}
	harnessBase = strings.TrimSpace(harnessBase)
	if harnessBase == "" {
		return []error{fieldError(file, "base",
			"cannot be validated: the platform harness base is not configured (set RUNTIME_HARNESS_BASE or pass --harness-base)")}
	}
	if _, err := ParseImageReference(harnessBase); err != nil {
		return []error{fieldError(file, "base",
			"invalid platform harness base %q: %v", harnessBase, err)}
	}
	if err := ValidateImageRepository(imageRepository(harnessBase)); err != nil {
		return []error{fieldError(file, "base",
			"invalid platform harness base %q: %v", harnessBase, err)}
	}
	if !allowPlaceholder {
		if digest, ok := digestFromReference(harnessBase); ok && isPlaceholderDigest(digest) {
			return []error{fieldError(file, "base",
				"the configured platform harness base %s uses a placeholder digest; set RUNTIME_HARNESS_BASE to the published digest from runtimes/harness-base.yaml", harnessBase)}
		}
	}
	if base == harnessBase {
		return nil
	}
	baseRepository := imageRepository(base)
	wantRepository := imageRepository(harnessBase)
	if baseRepository != wantRepository {
		return []error{fieldError(file, "base",
			"must be the platform harness base %s, got %s", wantRepository, baseRepository)}
	}
	return []error{fieldError(file, "base",
		"digest does not match the current platform harness base %s", harnessBase)}
}

// digestFromReference returns the sha256:<hex> suffix of an image reference.
func digestFromReference(reference string) (string, bool) {
	at := strings.LastIndex(reference, "@")
	if at < 0 {
		return "", false
	}
	digest := reference[at+1:]
	if !strings.HasPrefix(digest, "sha256:") {
		return "", false
	}
	return digest, true
}

// isPlaceholderDigest reports whether a digest is an all-zero or all-f
// placeholder. Real image digests are effectively never one repeated nibble.
func isPlaceholderDigest(digest string) bool {
	hex := strings.ToLower(strings.TrimPrefix(digest, "sha256:"))
	if len(hex) != 64 {
		return false
	}
	return strings.Trim(hex, "0") == "" || strings.Trim(hex, "f") == ""
}

// IsPlaceholderHarnessBase reports whether a harness base reference carries an
// all-zero or all-f placeholder digest.
func IsPlaceholderHarnessBase(reference string) bool {
	digest, ok := digestFromReference(strings.TrimSpace(reference))
	return ok && isPlaceholderDigest(digest)
}

// ValidateConfiguredHarnessBase validates a live harness base reference from
// RUNTIME_HARNESS_BASE or --harness-base: it must be a syntactically valid
// digest-pinned repository reference <registry>[:port]/<path>@sha256:<64 hex>
// and must not use a placeholder digest. Any registry/repository is accepted:
// the configured value plus the platform manifest are the trust root.
func ValidateConfiguredHarnessBase(reference string) error {
	value := strings.TrimSpace(reference)
	if value == "" {
		return nil
	}
	if IsPlaceholderHarnessBase(value) {
		return fmt.Errorf("platform harness base %q uses a placeholder digest; set RUNTIME_HARNESS_BASE to the published digest from runtimes/harness-base.yaml", value)
	}
	if err := ValidateImageRepository(imageRepository(value)); err != nil {
		return fmt.Errorf("invalid platform harness base %q: %v", value, err)
	}
	if _, err := ParseImageReference(value); err != nil {
		return fmt.Errorf("invalid platform harness base %q: %v", value, err)
	}
	return nil
}

// imageRepository returns the reference without its @sha256 digest.
func imageRepository(reference string) string {
	if at := strings.Index(reference, "@"); at >= 0 {
		return reference[:at]
	}
	return reference
}

func validateRecipeEnv(file string, env map[string]string) []error {
	var errs []error
	if len(env) > MaxRecipeEnvEntries {
		errs = append(errs, fieldError(file, "env",
			"must have at most %d entries, got %d", MaxRecipeEnvEntries, len(env)))
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		field := "env." + key
		switch {
		case key == "":
			errs = append(errs, fieldError(file, "env", "environment variable names must not be empty"))
			continue
		case len(key) > MaxRecipeEnvKeyBytes:
			errs = append(errs, fieldError(file, field,
				"environment variable name must be at most %d bytes, got %d", MaxRecipeEnvKeyBytes, len(key)))
		case !envNamePattern.MatchString(key):
			errs = append(errs, fieldError(file, field,
				"environment variable name must match %s", envNamePattern.String()))
		case reservedRecipeEnv(key):
			errs = append(errs, fieldError(file, field,
				"is reserved for the platform adapter and may not be set by a recipe"))
		}
		value := env[key]
		if len(value) > MaxRecipeEnvValueBytes {
			errs = append(errs, fieldError(file, field,
				"value must be at most %d bytes, got %d", MaxRecipeEnvValueBytes, len(value)))
		}
		errs = append(errs, checkSecretLike(file, field, value)...)
	}
	return errs
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedRecipeEnv names the entries the adapter owns. A recipe may not set
// one: the adapter drops it silently, and a silent drop is a confusing lie.
func reservedRecipeEnv(name string) bool {
	if strings.HasPrefix(name, "AGENTARCH_") || strings.HasPrefix(name, "OPENAI_") {
		return true
	}
	switch name {
	case "GIT_TOKEN", "HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy":
		return true
	}
	return false
}

func validateEgressHosts(file string, hosts []string) []error {
	var errs []error
	if len(hosts) > MaxRecipeEgressHosts {
		errs = append(errs, fieldError(file, "egress_hosts",
			"must have at most %d hosts, got %d", MaxRecipeEgressHosts, len(hosts)))
	}
	seen := make(map[string]bool, len(hosts))
	for i, host := range hosts {
		field := fmt.Sprintf("egress_hosts[%d]", i)
		if len(host) > MaxRecipeHostBytes {
			errs = append(errs, fieldError(file, field,
				"must be at most %d bytes, got %d", MaxRecipeHostBytes, len(host)))
			continue
		}
		if !hostPattern.MatchString(host) {
			errs = append(errs, fieldError(file, field,
				"must be a bare hostname such as registry.npmjs.org, got %q", host))
			continue
		}
		if seen[host] {
			errs = append(errs, fieldError(file, field, "duplicate host %q", host))
		}
		seen[host] = true
	}
	return errs
}

var hostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func validateRecipePlatforms(file string, platforms []string) []error {
	if len(platforms) == 0 {
		return nil
	}
	var errs []error
	seen := make(map[string]bool, len(platforms))
	hasAMD64 := false
	for i, platform := range platforms {
		field := fmt.Sprintf("platforms[%d]", i)
		if !supportedPlatform(platform) {
			errs = append(errs, fieldError(file, field,
				"unsupported platform %q; supported: %s", platform, strings.Join(SupportedRuntimePlatforms, ", ")))
			continue
		}
		if seen[platform] {
			errs = append(errs, fieldError(file, field, "duplicate platform %q", platform))
		}
		seen[platform] = true
		if platform == "linux/amd64" {
			hasAMD64 = true
		}
	}
	if !hasAMD64 {
		errs = append(errs, fieldError(file, "platforms", "must include linux/amd64"))
	}
	return errs
}

func supportedPlatform(platform string) bool {
	for _, candidate := range SupportedRuntimePlatforms {
		if platform == candidate {
			return true
		}
	}
	return false
}

// RecipePlatforms returns the recipe's effective platform list: its declared
// platforms, or the default set when it declares none.
func (r Recipe) RecipePlatforms() []string {
	if len(r.Platforms) == 0 {
		return append([]string(nil), DefaultRuntimePlatforms...)
	}
	return append([]string(nil), r.Platforms...)
}

var (
	secretKeyPattern     = regexp.MustCompile(`(^|[^A-Za-z0-9])sk[-_][A-Za-z0-9_-]{8,}`)
	secretGitHubPattern  = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`)
	secretPrivateKey     = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	secretBearerPattern  = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}`)
	secretAWSKeyPattern  = regexp.MustCompile(`AKIA[0-9A-Z]{16}`)
	secretGooglePattern  = regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`)
	secretLiteralPattern = []*regexp.Regexp{
		secretKeyPattern, secretGitHubPattern, secretPrivateKey,
		secretBearerPattern, secretAWSKeyPattern, secretGooglePattern,
	}
)

// secretLikeReason returns a bounded reason when value looks like a literal
// credential. Recipes are public and reviewed; the validator never echoes the
// matched value.
func secretLikeReason(value string) string {
	for _, pattern := range secretLiteralPattern {
		if pattern.MatchString(value) {
			return "contains a secret-like literal (API key, token or private key); recipes are public and reviewed"
		}
	}
	return ""
}

func checkSecretLike(file, field, value string) []error {
	if reason := secretLikeReason(value); reason != "" {
		return []error{fieldError(file, field, "%s", reason)}
	}
	return nil
}

// decodeStrictBytes decodes exactly one YAML document into into, rejecting
// unknown fields. It reuses decodeError so findings name the file and field.
func decodeStrictBytes(path string, raw []byte, into any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(into); err != nil {
		if errors.Is(err, io.EOF) {
			return fieldError(path, "", "is empty")
		}
		return decodeError(path, raw, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return fieldError(path, "", "must contain exactly one YAML document")
	} else if !errors.Is(err, io.EOF) {
		return decodeError(path, raw, err)
	}
	return nil
}

// HarnessBaseManifest is the platform repository's runtimes/harness-base.yaml
// pin record: the published base repository, version, platforms, commit and
// digest recipes must match.
type HarnessBaseManifest struct {
	Repository      string   `yaml:"repository"`
	Digest          string   `yaml:"digest"`
	Version         string   `yaml:"version"`
	Platforms       []string `yaml:"platforms"`
	PublishedCommit string   `yaml:"published_commit"`
	// Mirrors lists equivalent repositories serving the same digest. The
	// builder workflow accepts the repository or a listed mirror at the exact
	// manifest digest.
	Mirrors []string `yaml:"mirrors"`
}

// HarnessBaseManifestOptions controls manifest validation. The zero value is
// the live default: placeholder digests are rejected. Only the pre-publication
// validate-recipe path sets AllowPlaceholderHarnessBase.
type HarnessBaseManifestOptions struct {
	AllowPlaceholderHarnessBase bool
}

// Reference returns repository@digest.
func (m HarnessBaseManifest) Reference() string {
	return m.Repository + "@" + m.Digest
}

// LoadHarnessBaseManifest reads and validates the platform harness base pin.
// Placeholder digests are rejected by default; use
// LoadHarnessBaseManifestWithOptions only for pre-publication validation.
func LoadHarnessBaseManifest(path string) (HarnessBaseManifest, error) {
	return LoadHarnessBaseManifestWithOptions(path, HarnessBaseManifestOptions{})
}

// LoadHarnessBaseManifestWithOptions reads and validates the platform harness
// base pin with explicit validation options.
func LoadHarnessBaseManifestWithOptions(path string, opts HarnessBaseManifestOptions) (HarnessBaseManifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return HarnessBaseManifest{}, fieldError(path, "", "%v", err)
	}
	var manifest HarnessBaseManifest
	if err := decodeStrictBytes(path, raw, &manifest); err != nil {
		return HarnessBaseManifest{}, err
	}
	var errs []error
	if strings.TrimSpace(manifest.Repository) == "" {
		errs = append(errs, fieldError(path, "repository", "is required"))
	} else if err := ValidateImageRepository(manifest.Repository); err != nil {
		errs = append(errs, fieldError(path, "repository", "%v", err))
	}
	if !strings.HasPrefix(manifest.Digest, "sha256:") || !isHex64(strings.TrimPrefix(manifest.Digest, "sha256:")) {
		errs = append(errs, fieldError(path, "digest",
			"must be a sha256 digest (sha256:<64 hex>), got %q", manifest.Digest))
	} else if !opts.AllowPlaceholderHarnessBase && isPlaceholderDigest(manifest.Digest) {
		errs = append(errs, fieldError(path, "digest",
			"uses the placeholder harness base digest; pin the published digest from the platform build"))
	}
	if strings.TrimSpace(manifest.Version) == "" {
		errs = append(errs, fieldError(path, "version", "is required"))
	}
	errs = append(errs, validateRecipePlatforms(path, manifest.Platforms)...)
	seen := map[string]bool{}
	if strings.TrimSpace(manifest.Repository) != "" {
		seen[strings.ToLower(strings.TrimSpace(manifest.Repository))] = true
	}
	for i, mirror := range manifest.Mirrors {
		field := fmt.Sprintf("mirrors[%d]", i)
		if err := ValidateImageRepository(mirror); err != nil {
			errs = append(errs, fieldError(path, field, "%v", err))
			continue
		}
		key := strings.ToLower(strings.TrimSpace(mirror))
		if seen[key] {
			errs = append(errs, fieldError(path, field, "duplicate harness base repository %q", mirror))
			continue
		}
		seen[key] = true
	}
	if err := joinErrors(errs); err != nil {
		return HarnessBaseManifest{}, err
	}
	return manifest, nil
}

// ResolveHarnessBase returns the configured harness base, or the reference in
// a manifest file when the explicit value is empty. Both live paths reject a
// placeholder digest.
func ResolveHarnessBase(explicit, manifestPath string) (string, error) {
	return ResolveHarnessBaseWithOptions(explicit, manifestPath, HarnessBaseManifestOptions{})
}

// ResolveHarnessBaseWithOptions is ResolveHarnessBase with explicit manifest
// options for the pre-publication validate-recipe path. An explicit configured
// base is always validated as live, regardless of options.
func ResolveHarnessBaseWithOptions(explicit, manifestPath string, opts HarnessBaseManifestOptions) (string, error) {
	if value := strings.TrimSpace(explicit); value != "" {
		if err := ValidateConfiguredHarnessBase(value); err != nil {
			return "", err
		}
		return value, nil
	}
	if strings.TrimSpace(manifestPath) == "" {
		return "", nil
	}
	manifest, err := LoadHarnessBaseManifestWithOptions(manifestPath, opts)
	if err != nil {
		return "", err
	}
	return manifest.Reference(), nil
}

// recipePath is the configuration-repository path a recipe must live at.
func recipePath(name string) string {
	return filepath.ToSlash(filepath.Join("runtimes", name+".yaml"))
}

// pinPath is the configuration-repository path a pin must live at.
func pinPath(name string) string {
	return filepath.ToSlash(filepath.Join("runtimes", "pins", name+".yaml"))
}

// normalizeRecipeDigest validates a sha256:<64 hex> recipe digest.
func normalizeRecipeDigest(value string) (string, bool) {
	if !strings.HasPrefix(value, "sha256:") {
		return "", false
	}
	return value, isHex64(strings.TrimPrefix(value, "sha256:"))
}

// trimRecipePath normalises a path written in a pin so an absolute or
// dot-prefixed path cannot masquerade as the recipe location.
func trimRecipePath(value string) string {
	return strings.TrimPrefix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(value))), "./")
}
