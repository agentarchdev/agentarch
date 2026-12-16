package k8s

import (
	"fmt"
	"regexp"
	"strings"
)

// DefaultEgressSettleImage is the egress-settle init container image used when
// SANDBOX_INIT_IMAGE is unset. It preserves the original busybox pin.
const DefaultEgressSettleImage = "busybox:1.36"

var (
	imageNameComponent = `[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*`
	imageNamePattern   = regexp.MustCompile(`^` + imageNameComponent + `(?:/` + imageNameComponent + `)*$`)
	imageRegistryHost  = regexp.MustCompile(`^(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9])(?:\.(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9]))*(?::[0-9]+)?$`)
	imageTagPattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	imageDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// ValidateInitImage checks an egress-settle init container image. The image
// must be digest-pinned (name@sha256:<64 hex>) or tagged (name:tag), and may
// carry both. A bare name, a non-sha256 digest, or malformed reference is
// rejected.
func ValidateInitImage(image string) error {
	if image == "" {
		return fmt.Errorf("image is empty: must be digest-pinned or tagged")
	}
	if strings.TrimSpace(image) != image || strings.ContainsAny(image, " \t\r\n") {
		return fmt.Errorf("image must not contain whitespace")
	}

	reference := image
	var digest string
	if before, after, found := strings.Cut(reference, "@"); found {
		if before == "" || after == "" || strings.Contains(after, "@") {
			return fmt.Errorf("malformed digest reference")
		}
		if !imageDigestPattern.MatchString(after) {
			return fmt.Errorf("digest must be sha256 followed by 64 lowercase hex characters")
		}
		reference = before
		digest = after
	}

	name, tag, hasTag := splitImageNameTag(reference)
	if name == "" {
		return fmt.Errorf("image name is empty")
	}
	if hasTag && !imageTagPattern.MatchString(tag) {
		return fmt.Errorf("tag %q is not a valid tag", tag)
	}
	if digest == "" && !hasTag {
		return fmt.Errorf("image must be digest-pinned or tagged")
	}

	repository := name
	if first, rest, cut := strings.Cut(name, "/"); cut {
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			if !imageRegistryHost.MatchString(first) {
				return fmt.Errorf("registry %q is not valid", first)
			}
			repository = rest
		}
	}
	if repository == "" || !imageNamePattern.MatchString(repository) {
		return fmt.Errorf("repository %q is not a valid image name", repository)
	}
	return nil
}

func splitImageNameTag(reference string) (name, tag string, hasTag bool) {
	lastSlash := strings.LastIndexByte(reference, '/')
	lastColon := strings.LastIndexByte(reference, ':')
	if lastColon > lastSlash {
		return reference[:lastColon], reference[lastColon+1:], true
	}
	return reference, "", false
}
