package factory

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DefaultImageRegistry is the registry an image reference names when its first
// component is not a host, matching Docker's own resolution.
const DefaultImageRegistry = "docker.io"

var (
	registryHostPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	repositoryPathPattern = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)
)

// runtimeFile is the strict on-disk shape of runtime.yaml: bundle name to
// digest-pinned image. The map key must name a bundle in catalog.yaml, so the
// platform still owns the model allowance, environment and skills contract.
type runtimeFile struct {
	Images  map[string]string `yaml:"images"`
	Compute *Compute          `yaml:"compute"`
}

// validateRuntimeCompute checks the optional compute block. An absent block
// keeps today's ephemeral behavior; a present one must name the only supported
// mode.
func validateRuntimeCompute(file string, compute *Compute) []error {
	if compute == nil {
		return nil
	}
	mode := strings.TrimSpace(compute.Mode)
	switch mode {
	case "":
		return []error{fieldError(file, "compute.mode",
			"is required when compute is declared; the only accepted mode is %q", ComputeModeEphemeral)}
	case ComputeModeEphemeral:
		return nil
	case ComputeModePersistent:
		return []error{fieldError(file, "compute.mode",
			"persistent compute is not supported in this slice; the only accepted mode is %q", ComputeModeEphemeral)}
	default:
		return []error{fieldError(file, "compute.mode",
			"unknown compute mode %q: the only supported mode is %q", mode, ComputeModeEphemeral)}
	}
}

// validateRuntimeImages checks every team-pinned image.
func validateRuntimeImages(file string, images map[string]string, catalog Catalog, runtimes RuntimeCatalog, allowed []string) []error {
	names := make([]string, 0, len(images))
	for name := range images {
		names = append(names, name)
	}
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		field := "images." + name
		bundle, known := catalog.Bundles[name]
		if !known {
			if _, runtimeFound, reason := runtimes.lookup(name); runtimeFound || reason != "" {
				if reason != "" {
					errs = append(errs, fieldError(file, field,
						"runtime bundle %q is not selectable: %s", name, reason))
				} else {
					errs = append(errs, fieldError(file, field,
						"runtime bundle %q is provided by a runtime recipe; its image is fixed by runtimes/pins/%s.yaml and cannot be overridden in runtime.yaml", name, name))
				}
			} else {
				errs = append(errs, fieldError(file, field,
					"unknown runtime bundle %q: bundles are defined in catalog.yaml", name))
			}
		}
		errs = append(errs, validateTeamImage(file, field, images[name], allowed)...)
		// A coding image is the platform's harness, not a team's runner. A
		// team pin may repeat the catalogue digest, but a different digest
		// would make the snapshot's kind and image disagree.
		if known && (bundleKind(bundle) == KindCoding || bundleKind(bundle) == KindVerify) &&
			images[name] != "" && images[name] != bundle.Image {
			errs = append(errs, fieldError(file, field,
				"digest %q does not match the catalogue's %q for %s bundle %q",
				images[name], bundle.Image, bundleKind(bundle), name))
		}
	}
	return errs
}

// validateTeamImage checks one image from runtime.yaml or a runtime pin. An
// image must be pinned by digest and its registry host or host/path prefix must
// be on the platform's allow-list.
//
// The allow-list fails closed: an empty ALLOWED_IMAGE_REGISTRIES refuses every
// team image instead of approving every registry. A deployment with no team
// images is unaffected; one that has a runtime.yaml cannot publish an image
// until the platform names the registries it trusts.
func validateTeamImage(file, field, reference string, allowedRegistries []string) []error {
	ref, err := ParseImageReference(reference)
	if err != nil {
		return []error{fieldError(file, field, "%v", err)}
	}
	if isPlaceholderDigest(ref.Digest) {
		return []error{fieldError(file, field,
			"uses a placeholder digest; a runtime image requires the published built image")}
	}
	if len(allowedRegistries) == 0 {
		return []error{fieldError(file, field,
			"registry %q is not allowed: the platform has not configured ALLOWED_IMAGE_REGISTRIES", ref.Registry)}
	}
	for _, allowed := range allowedRegistries {
		if err := ValidateRegistryEntry(allowed); err != nil {
			return []error{fieldError(file, field,
				"invalid registry allow-list entry %q: %v", allowed, err)}
		}
	}
	if registryEntryMatches(ref.Repository, ref.Registry, allowedRegistries) {
		return nil
	}
	return []error{fieldError(file, field, "registry %q is not allowed; allowed: %s",
		ref.Registry, strings.Join(allowedRegistries, ", "))}
}

// ImageReference is a parsed digest-pinned image reference.
type ImageReference struct {
	// Repository is the full repository name before @, lowercased. It keeps
	// an explicit registry host as the first component.
	Repository string
	// Registry is the resolved registry host (including an explicit :port),
	// defaulting to docker.io when the first component is not a host.
	Registry string
	// Digest is the sha256:<64 lowercase hex> digest.
	Digest string
}

// ParseImageReference parses and validates a digest-pinned image reference:
//
//	<registry>[:port]/<path>@sha256:<64 lowercase hex>
//
// with the registry defaulting to docker.io when the first component is not a
// host. A tag is rejected: two references with a moving tag would make the
// snapshot's digest lie about what runs.
func ParseImageReference(reference string) (ImageReference, error) {
	var out ImageReference
	digestError := fmt.Errorf("must be pinned by digest (name@sha256:<64 hex>), got %q", reference)
	if strings.ContainsAny(reference, " \t\r\n") {
		return out, fmt.Errorf("invalid image reference %q: must not contain whitespace", reference)
	}
	if strings.Count(reference, "@") != 1 {
		return out, digestError
	}
	parts := strings.SplitN(reference, "@", 2)
	name, digest := parts[0], parts[1]
	if name == "" || digest == "" {
		return out, digestError
	}
	if !strings.HasPrefix(digest, "sha256:") || !isHex64(strings.TrimPrefix(digest, "sha256:")) {
		return out, digestError
	}
	// A tag in the last path component, such as runner:latest, is a tag even
	// when a digest follows it. A host:port in the first component is not the
	// last path component when the repository has a path.
	if lastSlash := strings.LastIndex(name, "/"); strings.Contains(name[lastSlash+1:], ":") {
		return out, digestError
	}
	repository, registry, err := parseImageName(name)
	if err != nil {
		return out, fmt.Errorf("invalid image reference %q: %v", reference, err)
	}
	out.Repository = repository
	out.Registry = registry
	out.Digest = digest
	return out, nil
}

// parseImageName parses the repository part of an image reference (without a
// digest) using Docker's registry defaulting rule.
func parseImageName(name string) (repository, registry string, err error) {
	if strings.ContainsAny(name, " \t\r\n") {
		return "", "", fmt.Errorf("must not contain whitespace")
	}
	if strings.Contains(name, "://") {
		return "", "", fmt.Errorf("must be a registry repository, not a URL")
	}
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "/") || strings.HasSuffix(lower, "/") || strings.Contains(lower, "//") {
		return "", "", fmt.Errorf("repository must not contain empty path components")
	}
	slash := strings.Index(lower, "/")
	registry = DefaultImageRegistry
	if slash < 0 {
		if err := validateRepositoryPath(lower); err != nil {
			return "", "", err
		}
		return lower, registry, nil
	}
	first := lower[:slash]
	rest := lower[slash+1:]
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		if err := validateRegistryHost(first); err != nil {
			return "", "", err
		}
		if err := validateRepositoryPath(rest); err != nil {
			return "", "", err
		}
		return lower, first, nil
	}
	if err := validateRepositoryPath(lower); err != nil {
		return "", "", err
	}
	return lower, registry, nil
}

// ValidateRegistryEntry validates one ALLOWED_IMAGE_REGISTRIES /
// runtimeRegistries.allowedHosts entry: a bare host[:port] or a host[:port]/path
// prefix. Leading/trailing whitespace is trimmed; whitespace inside, schemes,
// empty components and trailing slashes are rejected.
func ValidateRegistryEntry(entry string) error {
	value := strings.ToLower(strings.TrimSpace(entry))
	if value == "" {
		return fmt.Errorf("entry must not be empty")
	}
	if strings.ContainsAny(value, " \t\r\n") {
		return fmt.Errorf("entry must not contain whitespace")
	}
	if strings.Contains(value, "://") {
		return fmt.Errorf("entry must be a registry host or host/path prefix, not a URL")
	}
	if strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") || strings.Contains(value, "//") {
		return fmt.Errorf("entry must not contain empty path components or a trailing slash")
	}
	slash := strings.Index(value, "/")
	if slash < 0 {
		return validateRegistryHost(value)
	}
	host, path := value[:slash], value[slash+1:]
	if err := validateRegistryHost(host); err != nil {
		return err
	}
	if err := validateRepositoryPath(path); err != nil {
		return err
	}
	return nil
}

// ValidateRegistryHost validates a bare registry host with optional :port.
func ValidateRegistryHost(value string) error {
	return validateRegistryHost(value)
}

// ValidateRegistryPathPrefix validates a repository path prefix (no leading or
// trailing slash, lowercase path grammar).
func ValidateRegistryPathPrefix(value string) error {
	return validateRepositoryPath(value)
}

// ValidateImageRepository validates a repository reference without a digest:
// <registry>[:port]/<path>. It rejects schemes, tags, whitespace, malformed
// hosts or ports, missing paths and placeholder repository names.
func ValidateImageRepository(repository string) error {
	value := strings.TrimSpace(repository)
	if value == "" {
		return fmt.Errorf("is required")
	}
	if value != repository || strings.ContainsAny(repository, " \t\r\n") {
		return fmt.Errorf("must not contain whitespace")
	}
	if strings.Contains(value, "@") {
		return fmt.Errorf("must be a repository without a digest")
	}
	if strings.Contains(value, "://") {
		return fmt.Errorf("must be a registry repository, not a URL")
	}
	lower := strings.ToLower(value)
	if strings.HasPrefix(lower, "/") || strings.HasSuffix(lower, "/") || strings.Contains(lower, "//") {
		return fmt.Errorf("must not contain empty path components")
	}
	slash := strings.Index(lower, "/")
	if slash < 0 {
		return fmt.Errorf("must be <registry>[:port]/<path>")
	}
	host, path := lower[:slash], lower[slash+1:]
	if !strings.ContainsAny(host, ".:") && host != "localhost" {
		return fmt.Errorf("must name a registry host as the first path component")
	}
	if err := validateRegistryHost(host); err != nil {
		return err
	}
	if err := validateRepositoryPath(path); err != nil {
		return err
	}
	if placeholderRepositoryName(lower) {
		return fmt.Errorf("must not be a placeholder repository name")
	}
	return nil
}

// placeholderRepositoryName reports an obviously placeholder repository path
// such as all-zero/all-f components or a literal "placeholder" segment.
func placeholderRepositoryName(repository string) bool {
	parts := strings.Split(strings.ToLower(repository), "/")
	for _, part := range parts[1:] {
		if part == "" || part == "placeholder" {
			return true
		}
		if strings.Trim(part, "0") == "" || strings.Trim(part, "f") == "" {
			return true
		}
	}
	return false
}

func validateRegistryHost(value string) error {
	if value == "" {
		return fmt.Errorf("registry host must not be empty")
	}
	if strings.ContainsAny(value, " \t\r\n") {
		return fmt.Errorf("registry host must not contain whitespace")
	}
	lower := strings.ToLower(value)
	if strings.Contains(lower, "://") {
		return fmt.Errorf("registry host must not contain a scheme")
	}
	host := lower
	if colon := strings.LastIndex(lower, ":"); colon >= 0 {
		host = lower[:colon]
		port := lower[colon+1:]
		if port == "" || strings.Contains(port, ":") || !regexp.MustCompile(`^[0-9]+$`).MatchString(port) {
			return fmt.Errorf("registry port must be an integer between 1 and 65535")
		}
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return fmt.Errorf("registry port must be an integer between 1 and 65535")
		}
	}
	if !registryHostPattern.MatchString(host) {
		return fmt.Errorf("invalid registry host %q", host)
	}
	return nil
}

func validateRepositoryPath(value string) error {
	if value == "" {
		return fmt.Errorf("repository path must not be empty")
	}
	if strings.ContainsAny(value, " \t\r\n") {
		return fmt.Errorf("repository path must not contain whitespace")
	}
	lower := strings.ToLower(value)
	if strings.HasPrefix(lower, "/") || strings.HasSuffix(lower, "/") || strings.Contains(lower, "//") {
		return fmt.Errorf("repository path must not contain empty components")
	}
	if !repositoryPathPattern.MatchString(lower) {
		return fmt.Errorf("repository path %q must match %s", value, repositoryPathPattern.String())
	}
	return nil
}

// RepositoryAllowed reports whether repository matches the shared allow-list
// contract: a bare entry matches the registry host exactly; a host/path entry
// matches the registry host and the full repository at a path boundary.
func RepositoryAllowed(repository string, allowed []string) bool {
	repo, registry, err := parseImageName(repository)
	if err != nil {
		return false
	}
	for _, raw := range allowed {
		clean := strings.TrimRight(strings.TrimSpace(raw), "/")
		if clean == "" {
			continue
		}
		if err := ValidateRegistryEntry(clean); err != nil {
			continue
		}
		if registryEntryMatches(repo, registry, []string{clean}) {
			return true
		}
	}
	return false
}

func registryEntryMatches(repository, registry string, allowed []string) bool {
	repository = strings.ToLower(strings.TrimSpace(repository))
	registry = strings.ToLower(strings.TrimSpace(registry))
	for _, raw := range allowed {
		entry := strings.ToLower(strings.TrimSpace(raw))
		entry = strings.TrimRight(entry, "/")
		if entry == "" {
			continue
		}
		if !strings.Contains(entry, "/") {
			if entry == registry {
				return true
			}
			continue
		}
		slash := strings.Index(entry, "/")
		entryHost := entry[:slash]
		if entryHost != registry {
			continue
		}
		if repository == entry || strings.HasPrefix(repository, entry+"/") {
			return true
		}
	}
	return false
}

// imageRegistry parses a digest-pinned image reference and returns its
// registry.
func imageRegistry(reference string) (string, error) {
	ref, err := ParseImageReference(reference)
	if err != nil {
		return "", err
	}
	return ref.Registry, nil
}

func isHex64(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}
