package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

// runRuntimePin computes a runtime recipe's exact digest and renders or checks
// the reviewed external pin for a digest-pinned image built by company CI. It
// uses the same factory validation and bounds as the snapshot loader and never
// touches the control plane, commits, or opens a pull request.
func runRuntimePin(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("runtime-pin", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("source", ".", "configuration repository root")
	runtimeName := flags.String("runtime", "", "runtime name")
	recipeArg := flags.String("recipe", "", "recipe path relative to --source (default: runtimes/<runtime>.yaml)")
	image := flags.String("image", "", "digest-pinned image <repository>@sha256:<64 hex>")
	platformsFlag := flags.String("platforms", "", "comma-separated platforms (default: recipe effective platforms)")
	builtFrom := flags.String("built-from-commit", "", "optional 40-hex commit or 64-hex sha256 digest")
	builtAt := flags.String("built-at", "", "optional RFC 3339 build timestamp")
	provenance := flags.String("provenance", "", "optional provenance reference")
	sbom := flags.String("sbom", "", "optional SBOM reference")
	signature := flags.String("signature", factory.PinSignatureUnsigned, "signature metadata: signed, unsigned or failed")
	harnessBase := flags.String("harness-base", os.Getenv("RUNTIME_HARNESS_BASE"),
		"configured harness base <repository>@sha256:<64 hex> (default: $RUNTIME_HARNESS_BASE)")
	allowedRegistries := flags.String("allowed-registries", os.Getenv("ALLOWED_IMAGE_REGISTRIES"),
		"comma-separated registry allow-list (default: $ALLOWED_IMAGE_REGISTRIES)")
	check := flags.Bool("check", false, "print a diff and exit non-zero when the existing pin differs")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	name := strings.TrimSpace(*runtimeName)
	if name == "" {
		fmt.Fprintln(stderr, "factoryctl runtime-pin: --runtime is required")
		return 2
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		fmt.Fprintln(stderr, "factoryctl runtime-pin: --runtime must be a runtime name, not a path")
		return 2
	}
	if strings.TrimSpace(*image) == "" {
		fmt.Fprintln(stderr, "factoryctl runtime-pin: --image is required")
		return 2
	}

	allowed, err := parseListFlag("--allowed-registries", *allowedRegistries)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-pin: %v\n", err)
		return 2
	}
	for _, entry := range allowed {
		if err := factory.ValidateRegistryEntry(entry); err != nil {
			fmt.Fprintf(stderr, "factoryctl runtime-pin: invalid --allowed-registries entry %q: %v\n", entry, err)
			return 2
		}
	}
	base, err := factory.ResolveHarnessBase(*harnessBase, "")
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-pin: %v\n", err)
		return 2
	}

	canonicalRecipe := runtimebuild.RecipeFileName(name)
	recipeFile := filepath.Join(*source, filepath.FromSlash(canonicalRecipe))
	if strings.TrimSpace(*recipeArg) != "" {
		if filepath.IsAbs(*recipeArg) {
			recipeFile = *recipeArg
		} else {
			cleaned := filepath.ToSlash(filepath.Clean(*recipeArg))
			if cleaned != canonicalRecipe {
				fmt.Fprintf(stderr, "factoryctl runtime-pin: --recipe must be %s\n", canonicalRecipe)
				return 2
			}
			recipeFile = filepath.Join(*source, filepath.FromSlash(cleaned))
		}
	}
	raw, err := os.ReadFile(recipeFile)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-pin: %v\n", err)
		return 1
	}
	recipe, recipeErrs := factory.ValidateRecipe(canonicalRecipe, raw, factory.RecipeValidationOptions{
		HarnessBase:  base,
		ExpectedName: name,
	})
	if len(recipeErrs) > 0 {
		for _, item := range recipeErrs {
			fmt.Fprintln(stderr, item)
		}
		return 1
	}

	pinRel := runtimebuild.PinFileName(name)
	if imageErrs := factory.ValidatePinImage(pinRel, *image, allowed); len(imageErrs) > 0 {
		for _, item := range imageErrs {
			fmt.Fprintln(stderr, item)
		}
		return 1
	}

	recipePlatforms, err := factory.NormalizeRuntimePlatforms(recipe.RecipePlatforms())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	platforms := recipePlatforms
	if strings.TrimSpace(*platformsFlag) != "" {
		requested, parseErr := parseListFlag("--platforms", *platformsFlag)
		if parseErr != nil {
			fmt.Fprintf(stderr, "factoryctl runtime-pin: %v\n", parseErr)
			return 2
		}
		platforms, err = factory.NormalizeRuntimePlatforms(requested)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if !equalStrings(platforms, recipePlatforms) {
			fmt.Fprintf(stderr, "factoryctl runtime-pin: --platforms %s must match the recipe platforms %s\n",
				strings.Join(platforms, ", "), strings.Join(recipePlatforms, ", "))
			return 1
		}
	}

	pinBytes, err := factory.RenderExternalPin(factory.ExternalPinInput{
		Runtime:      recipe.Name,
		RecipePath:   canonicalRecipe,
		RecipeDigest: factory.RecipeDigest(raw),
		Base:         recipe.Base,
		Image:        strings.TrimSpace(*image),
		Platforms:    platforms,
		BuiltFrom:    *builtFrom,
		BuiltAt:      *builtAt,
		Provenance:   *provenance,
		SBOM:         *sbom,
		Signature:    *signature,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if _, pinErrs := factory.ValidatePin(pinRel, pinBytes, name, recipe,
		factory.RecipeDigest(raw), allowed, base); len(pinErrs) > 0 {
		for _, item := range pinErrs {
			fmt.Fprintln(stderr, item)
		}
		return 1
	}

	target := filepath.Join(*source, filepath.FromSlash(pinRel))
	existing, readErr := os.ReadFile(target)
	if readErr != nil && !os.IsNotExist(readErr) {
		fmt.Fprintf(stderr, "factoryctl runtime-pin: %v\n", readErr)
		return 1
	}
	if *check {
		if readErr == nil && bytes.Equal(existing, pinBytes) {
			return 0
		}
		fmt.Fprint(stdout, unifiedDiff(pinRel, existing, pinBytes))
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-pin: %v\n", err)
		return 1
	}
	if err := os.WriteFile(target, pinBytes, 0o644); err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-pin: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s\n", pinRel)
	return 0
}

// runRuntimeContext renders the platform-controlled Dockerfile and setup.sh
// for external CI using the same generator as the platform builder.
func runRuntimeContext(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("runtime-context", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("file", "", "runtime recipe file (for example runtimes/workbench.yaml)")
	harnessBase := flags.String("harness-base", os.Getenv("RUNTIME_HARNESS_BASE"),
		"configured harness base <repository>@sha256:<64 hex> (default: $RUNTIME_HARNESS_BASE)")
	outDir := flags.String("out", "", "output directory for Dockerfile and setup.sh")
	commit := flags.String("commit", "", "optional revision label for the Dockerfile")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*file) == "" {
		fmt.Fprintln(stderr, "factoryctl runtime-context: --file is required")
		return 2
	}
	if strings.TrimSpace(*outDir) == "" {
		fmt.Fprintln(stderr, "factoryctl runtime-context: --out is required")
		return 2
	}
	base, err := factory.ResolveHarnessBase(*harnessBase, "")
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-context: %v\n", err)
		return 2
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-context: %v\n", err)
		return 1
	}
	name := strings.TrimSuffix(filepath.Base(*file), filepath.Ext(*file))
	recipe, recipeErrs := factory.ValidateRecipe(*file, raw, factory.RecipeValidationOptions{
		HarnessBase:  base,
		ExpectedName: name,
	})
	if len(recipeErrs) > 0 {
		for _, item := range recipeErrs {
			fmt.Fprintln(stderr, item)
		}
		return 1
	}
	ref, err := factory.ParseImageReference(base)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-context: %v\n", err)
		return 1
	}
	digest := factory.RecipeDigest(raw)
	dockerfile := runtimebuild.GenerateDockerfile(recipe, runtimebuild.BaseRef{
		Image: ref.Repository, Digest: ref.Digest,
	}, digest, *commit)
	setup := runtimebuild.GenerateSetupScript(recipe)
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-context: %v\n", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(*outDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-context: %v\n", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(*outDir, "setup.sh"), []byte(setup), 0o644); err != nil {
		fmt.Fprintf(stderr, "factoryctl runtime-context: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s and %s\n",
		filepath.Join(*outDir, "Dockerfile"), filepath.Join(*outDir, "setup.sh"))
	return 0
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// unifiedDiff renders a small deterministic unified-style diff for pin drift.
func unifiedDiff(name string, oldData, newData []byte) string {
	oldLines := splitDiffLines(oldData)
	newLines := splitDiffLines(newData)
	n, m := len(oldLines), len(newLines)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var b strings.Builder
	oldLabel := name + " (existing)"
	if len(oldLines) == 0 {
		oldLabel = "/dev/null"
	}
	fmt.Fprintf(&b, "--- %s\n+++ %s (desired)\n", oldLabel, name)
	oldCount := n
	if oldCount > 0 {
		fmt.Fprintf(&b, "@@ -1,%d +1,%d @@\n", oldCount, m)
	} else {
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", m)
	}
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && oldLines[i] == newLines[j]:
			b.WriteString(" " + oldLines[i] + "\n")
			i++
			j++
		case i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]):
			b.WriteString("-" + oldLines[i] + "\n")
			i++
		default:
			b.WriteString("+" + newLines[j] + "\n")
			j++
		}
	}
	return b.String()
}

func splitDiffLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	text := strings.TrimSuffix(string(data), "\n")
	return strings.Split(text, "\n")
}
