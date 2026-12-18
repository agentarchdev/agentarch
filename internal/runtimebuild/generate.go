package runtimebuild

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
	yaml "go.yaml.in/yaml/v3"
)

// GenerateDockerfile renders the temporary build Dockerfile for a validated
// recipe. The recipe can influence only ENV, OCI labels, setup commands and
// the build context's setup.sh; FROM, USER, the base entrypoint/cmd and the
// push target are platform-controlled.
func GenerateDockerfile(recipe factory.Recipe, base BaseRef, recipeDigest, commit string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "FROM %s\n", base.Reference())
	b.WriteString("USER 0\n")
	fmt.Fprintf(&b, "LABEL org.opencontainers.image.title=%s\n", dockerfileQuote("agentarch runtime "+recipe.Name))
	fmt.Fprintf(&b, "LABEL org.opencontainers.image.base.name=%s\n", dockerfileQuote(base.Image))
	fmt.Fprintf(&b, "LABEL org.opencontainers.image.base.digest=%s\n", dockerfileQuote(base.Digest))
	fmt.Fprintf(&b, "LABEL org.opencontainers.image.revision=%s\n", dockerfileQuote(commit))
	fmt.Fprintf(&b, "LABEL dev.agentarch.runtime.name=%s\n", dockerfileQuote(recipe.Name))
	fmt.Fprintf(&b, "LABEL dev.agentarch.runtime.recipe.digest=%s\n", dockerfileQuote(recipeDigest))
	keys := sortedKeys(recipe.Env)
	for _, key := range keys {
		fmt.Fprintf(&b, "ENV %s=%s\n", key, dockerfileQuote(recipe.Env[key]))
	}
	b.WriteString("COPY setup.sh /tmp/agentarch-setup.sh\n")
	b.WriteString("RUN sh /tmp/agentarch-setup.sh\n")
	b.WriteString("RUN rm -f /tmp/agentarch-setup.sh\n")
	b.WriteString("USER 65534\n")
	return b.String()
}

// GenerateSetupScript renders the recipe's ordered setup commands as a
// portable POSIX shell script. Each command is preceded by a platform-tagged
// step marker and the script emits a completion marker after the last command,
// so the build script can distinguish a failed setup layer from a later stage
// failure that still contains setup markers in the log.
func GenerateSetupScript(recipe factory.Recipe) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -eu\n")
	b.WriteString("case \"$(uname -m)\" in aarch64|arm64) agentarch_platform=linux/arm64 ;; *) agentarch_platform=linux/amd64 ;; esac\n")
	for i, command := range recipe.Setup {
		fmt.Fprintf(&b, "echo \"agentarch-setup-step ${agentarch_platform} %d\"\n", i+1)
		b.WriteString(command)
		if !strings.HasSuffix(command, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("echo \"agentarch-setup-complete ${agentarch_platform}\"\n")
	return b.String()
}

// SetupStepMarker is the prefix the generated setup script echoes before each
// command so build logs map failures to a step index.
const SetupStepMarker = "agentarch-setup-step "

// SetupCompleteMarker is emitted by the setup script after all commands
// succeed, once per built platform.
const SetupCompleteMarker = "agentarch-setup-complete "

// dockerfileQuote renders a single-line double-quoted Dockerfile value. It
// escapes the Dockerfile parser's special characters so no recipe value can
// inject an instruction or newline.
func dockerfileQuote(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '$':
			b.WriteString(`\$`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	// Insertion-free deterministic order.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// PinFileName is the pin path relative to the configuration repository.
func PinFileName(runtime string) string { return "runtimes/pins/" + runtime + ".yaml" }

// RecipeFileName is the recipe path relative to the configuration repository.
func RecipeFileName(runtime string) string { return "runtimes/" + runtime + ".yaml" }

// PinInput is the platform-written pin content for a successful build.
type PinInput struct {
	Runtime      string
	RecipePath   string
	RecipeDigest string
	Base         string // repository@sha256:<digest>
	Image        string // repository@sha256:<digest>
	Platforms    []string
	BuildID      string
	BuiltFrom    string
	BuiltAt      string
	Provenance   string
	SBOM         string
	Signature    string
}

// RenderPin renders the strict YAML pin document with its platform header.
// Field order is fixed so repeat proposals produce byte-identical content.
func RenderPin(in PinInput) ([]byte, error) {
	if in.Provenance == "" {
		in.Provenance = "inline in image"
	}
	if in.SBOM == "" {
		in.SBOM = "inline in image"
	}
	if in.Signature == "" {
		in.Signature = SignatureUnsigned
	}
	if in.BuiltAt == "" {
		in.BuiltAt = "1970-01-01T00:00:00Z"
	}
	platforms := in.Platforms
	if platforms == nil {
		platforms = []string{}
	}
	pin := factory.Pin{
		Runtime:      in.Runtime,
		Recipe:       in.RecipePath,
		RecipeDigest: in.RecipeDigest,
		Base:         in.Base,
		Image:        in.Image,
		Platforms:    platforms,
		BuildID:      in.BuildID,
		BuiltFrom:    in.BuiltFrom,
		BuiltAt:      in.BuiltAt,
		Provenance:   in.Provenance,
		SBOM:         in.SBOM,
		Signature:    in.Signature,
	}
	if errs := factory.ValidatePinMetadata(PinFileName(in.Runtime), pin); len(errs) > 0 {
		return nil, errors.Join(errs...)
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
	add("runtime", in.Runtime)
	add("recipe", in.RecipePath)
	add("recipe_digest", in.RecipeDigest)
	add("base", in.Base)
	add("image", in.Image)
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: "platforms"}, seq(platforms))
	add("build_id", in.BuildID)
	add("built_from_commit", in.BuiltFrom)
	add("built_at", in.BuiltAt)
	add("provenance", in.Provenance)
	add("sbom", in.SBOM)
	add("signature", in.Signature)
	doc.Content = append(doc.Content, mapping)
	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	_ = enc.Close()
	var out bytes.Buffer
	out.WriteString("# Platform-written runtime pin. Do not edit by hand.\n")
	out.WriteString("# Generated by the AgentArch runtime builder.\n")
	out.Write(body.Bytes())
	if out.Len() > factory.MaxPinBytes {
		return nil, fmt.Errorf("%s: must be at most %d bytes, got %d",
			PinFileName(in.Runtime), factory.MaxPinBytes, out.Len())
	}
	return out.Bytes(), nil
}

// ParseRecipeForBuild decodes the recipe bytes into a factory.Recipe only
// after validation, for generation.
func ParseRecipeForBuild(raw []byte, expectedName, harnessBase string) (factory.Recipe, *FailureError) {
	if len(raw) > factory.MaxRecipeBytes {
		return factory.Recipe{}, NewValidationError("recipe_too_large",
			"recipe is %d bytes; the maximum is %d", len(raw), factory.MaxRecipeBytes)
	}
	recipe, errs := factory.ValidateRecipe(RecipeFileName(expectedName), raw, factory.RecipeValidationOptions{
		HarnessBase:  harnessBase,
		ExpectedName: expectedName,
	})
	if len(errs) > 0 {
		joined := joinFieldErrors(errs)
		reason := "recipe_invalid"
		for _, err := range errs {
			text := err.Error()
			switch {
			case strings.Contains(text, "must build from the platform harness base"):
				reason = "base_not_harness"
			case strings.Contains(text, "must match the platform's current harness base"),
				strings.Contains(text, "harness base digest"):
				reason = "base_digest_mismatch"
			case strings.Contains(text, "secret"),
				strings.Contains(text, "credential"):
				reason = "secret_like_literal"
			}
			if reason != "recipe_invalid" {
				break
			}
		}
		return factory.Recipe{}, NewValidationError(reason, "%s", joined)
	}
	return recipe, nil
}

func joinFieldErrors(errs []error) string {
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		parts = append(parts, err.Error())
	}
	return strings.Join(parts, "; ")
}
