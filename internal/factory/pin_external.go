package factory

import (
	"bytes"
	"fmt"
	"regexp"
	"time"
	"unicode"

	yaml "go.yaml.in/yaml/v3"
)

// Pin schema bounds and enums shared by the loader validator and the pin
// renderer, so an external pin accepted by the helper is always accepted by
// the loader (and vice versa).
const (
	// MaxPinBytes bounds one whole pin file, including comments and metadata.
	MaxPinBytes = 4096
	// Optional metadata value bounds, in bytes.
	MaxPinBuildIDBytes         = 128
	MaxPinBuiltFromCommitBytes = 64
	MaxPinBuiltAtBytes         = 64
	MaxPinProvenanceBytes      = 512
	MaxPinSBOMBytes            = 512
	PinSignatureSigned         = "signed"
	PinSignatureUnsigned       = "unsigned"
	PinSignatureFailed         = "failed"
	PinBuilderAgentArch        = "agentarch"
	PinBuilderExternal         = "external"
)

var pinCommitPattern = regexp.MustCompile(`^([0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)

func singleLineWithoutControl(value string) bool {
	for _, r := range value {
		if r == '\n' || r == '\r' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validatePinMetadataValue(file, field, value string, maxBytes int) []error {
	if value == "" {
		return nil
	}
	var errs []error
	if len(value) > maxBytes {
		errs = append(errs, fieldError(file, field, "must be at most %d bytes", maxBytes))
	}
	if !singleLineWithoutControl(value) {
		errs = append(errs, fieldError(file, field,
			"must be a single line without control characters"))
	}
	if reason := secretLikeReason(value); reason != "" {
		errs = append(errs, fieldError(file, field, "%s", reason))
	}
	return errs
}

// ValidatePinMetadata validates the optional pin metadata, signature and
// builder enums. Empty values are omitted metadata and valid. Findings name
// the field and never echo the violating value.
func ValidatePinMetadata(file string, pin Pin) []error {
	var errs []error
	for _, field := range []struct {
		name     string
		value    string
		maxBytes int
	}{
		{"build_id", pin.BuildID, MaxPinBuildIDBytes},
		{"built_from_commit", pin.BuiltFrom, MaxPinBuiltFromCommitBytes},
		{"built_at", pin.BuiltAt, MaxPinBuiltAtBytes},
		{"provenance", pin.Provenance, MaxPinProvenanceBytes},
		{"sbom", pin.SBOM, MaxPinSBOMBytes},
	} {
		errs = append(errs, validatePinMetadataValue(file, field.name, field.value, field.maxBytes)...)
	}
	if pin.BuiltFrom != "" && !pinCommitPattern.MatchString(pin.BuiltFrom) {
		errs = append(errs, fieldError(file, "built_from_commit",
			"must be a 40-hex commit or 64-hex sha256 digest"))
	}
	if pin.BuiltAt != "" {
		if _, err := time.Parse(time.RFC3339, pin.BuiltAt); err != nil {
			errs = append(errs, fieldError(file, "built_at",
				"must be an RFC 3339 timestamp"))
		}
	}
	switch pin.Signature {
	case "", PinSignatureSigned, PinSignatureUnsigned, PinSignatureFailed:
	default:
		errs = append(errs, fieldError(file, "signature",
			"must be signed, unsigned or failed"))
	}
	switch pin.Builder {
	case "", PinBuilderAgentArch, PinBuilderExternal:
	default:
		errs = append(errs, fieldError(file, "builder",
			"must be agentarch or external"))
	}
	return errs
}

// ValidatePinImage validates a runtime pin image with the same digest-only and
// allow-list checks used by runtime.yaml images and pin loading.
func ValidatePinImage(file, reference string, allowedRegistries []string) []error {
	return validateTeamImage(file, "image", reference, allowedRegistries)
}

// NormalizeRuntimePlatforms validates a requested platform set and returns it
// in deterministic canonical order. Every set must include linux/amd64.
func NormalizeRuntimePlatforms(platforms []string) ([]string, error) {
	if len(platforms) == 0 {
		return nil, fmt.Errorf("at least one platform is required")
	}
	if err := joinErrors(validateRecipePlatforms("platforms", platforms)); err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(platforms))
	for _, platform := range platforms {
		present[platform] = true
	}
	normalized := make([]string, 0, len(platforms))
	for _, candidate := range SupportedRuntimePlatforms {
		if present[candidate] {
			normalized = append(normalized, candidate)
		}
	}
	return normalized, nil
}

// ExternalPinInput is the content factoryctl runtime-pin renders for an image
// built outside AgentArch. External pins never carry a build_id.
type ExternalPinInput struct {
	Runtime      string
	RecipePath   string
	RecipeDigest string
	Base         string
	Image        string
	Platforms    []string
	BuiltFrom    string
	BuiltAt      string
	Provenance   string
	SBOM         string
	Signature    string
}

// RenderExternalPin renders a deterministic external pin. It omits build_id
// entirely, emits builder: external and signature (default unsigned), and
// includes only non-empty optional metadata. Validation uses the same shared
// bounds and screening as factory.ValidatePin.
func RenderExternalPin(in ExternalPinInput) ([]byte, error) {
	platforms, err := NormalizeRuntimePlatforms(in.Platforms)
	if err != nil {
		return nil, err
	}
	pin := Pin{
		Runtime:      in.Runtime,
		Recipe:       in.RecipePath,
		RecipeDigest: in.RecipeDigest,
		Base:         in.Base,
		Image:        in.Image,
		Platforms:    platforms,
		BuiltFrom:    in.BuiltFrom,
		BuiltAt:      in.BuiltAt,
		Provenance:   in.Provenance,
		SBOM:         in.SBOM,
		Signature:    in.Signature,
		Builder:      PinBuilderExternal,
	}
	if pin.Signature == "" {
		pin.Signature = PinSignatureUnsigned
	}
	if err := joinErrors(ValidatePinMetadata(pinPath(in.Runtime), pin)); err != nil {
		return nil, err
	}

	seq := func(values []string) *yaml.Node {
		node := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
		for _, value := range values {
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: value})
		}
		return node
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode}
	mapping := &yaml.Node{Kind: yaml.MappingNode}
	add := func(key, value string) {
		mapping.Content = append(mapping.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: key},
			&yaml.Node{Kind: yaml.ScalarNode, Value: value})
	}
	add("runtime", pin.Runtime)
	add("recipe", pin.Recipe)
	add("recipe_digest", pin.RecipeDigest)
	add("base", pin.Base)
	add("image", pin.Image)
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: "platforms"}, seq(pin.Platforms))
	if pin.BuiltFrom != "" {
		add("built_from_commit", pin.BuiltFrom)
	}
	if pin.BuiltAt != "" {
		add("built_at", pin.BuiltAt)
	}
	if pin.Provenance != "" {
		add("provenance", pin.Provenance)
	}
	if pin.SBOM != "" {
		add("sbom", pin.SBOM)
	}
	add("signature", pin.Signature)
	add("builder", PinBuilderExternal)
	doc.Content = append(doc.Content, mapping)

	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	_ = enc.Close()
	var out bytes.Buffer
	out.WriteString("# External runtime pin generated by factoryctl runtime-pin.\n")
	out.WriteString("# Do not edit by hand; rebuild the image and rerun the helper instead.\n")
	out.Write(body.Bytes())
	if out.Len() > MaxPinBytes {
		return nil, fmt.Errorf("%s: must be at most %d bytes, got %d",
			pinPath(in.Runtime), MaxPinBytes, out.Len())
	}
	return out.Bytes(), nil
}
