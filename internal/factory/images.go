package factory

import (
	"fmt"
	"sort"
	"strings"
)

// DefaultImageRegistry is the registry an image reference names when its first
// component is not a host, matching Docker's own resolution.
const DefaultImageRegistry = "docker.io"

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

// validateTeamImage checks one image from runtime.yaml. A team image must be
// pinned by digest, and its registry must be on the platform's allow-list.
//
// The allow-list fails closed: an empty ALLOWED_IMAGE_REGISTRIES refuses every
// team image instead of approving every registry. A deployment with no team
// images is unaffected; one that has a runtime.yaml cannot publish an image
// until the platform names the registries it trusts.
func validateTeamImage(file, field, reference string, allowedRegistries []string) []error {
	registry, err := imageRegistry(reference)
	if err != nil {
		return []error{fieldError(file, field, "%v", err)}
	}
	if len(allowedRegistries) == 0 {
		return []error{fieldError(file, field,
			"registry %q is not allowed: the platform has not configured ALLOWED_IMAGE_REGISTRIES", registry)}
	}
	for _, allowed := range allowedRegistries {
		if strings.EqualFold(strings.TrimSpace(allowed), registry) {
			return nil
		}
	}
	return []error{fieldError(file, field, "registry %q is not allowed; allowed: %s",
		registry, strings.Join(allowedRegistries, ", "))}
}

// imageRegistry parses a digest-pinned image reference and returns its
// registry. The reference grammar is the subset the platform accepts:
//
//	<registry>/<path>@sha256:<64 hex>
//
// with the registry defaulting to docker.io when the first component is not a
// host. A tag is rejected: two references with a moving tag would make the
// snapshot's digest lie about what runs.
func imageRegistry(reference string) (string, error) {
	digestError := fmt.Errorf("must be pinned by digest (name@sha256:<64 hex>), got %q", reference)
	at := strings.Index(reference, "@")
	if at < 0 {
		return "", digestError
	}
	name := reference[:at]
	digest := reference[at+1:]
	if name == "" || digest == "" {
		return "", digestError
	}
	if !strings.HasPrefix(digest, "sha256:") || !isHex64(strings.TrimPrefix(digest, "sha256:")) {
		return "", digestError
	}
	// A tag in the last path component, such as runner:latest, is a tag even
	// when a digest follows it.
	if lastSlash := strings.LastIndex(name, "/"); strings.Contains(name[lastSlash+1:], ":") {
		return "", digestError
	}

	first := name
	registry := DefaultImageRegistry
	if slash := strings.Index(name, "/"); slash >= 0 {
		first = name[:slash]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			registry = first
		}
	} else {
		// A reference with no path is a docker.io library image.
		return DefaultImageRegistry, nil
	}
	if first == "" {
		return "", digestError
	}
	return registry, nil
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
