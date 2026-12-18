package factory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func externalTestPin(name, recipe, image, builder, signature string) string {
	digest := RecipeDigest([]byte(recipe))
	return `runtime: ` + name + `
recipe: runtimes/` + name + `.yaml
recipe_digest: ` + digest + `
base: ` + testHarnessBase() + `
image: ` + image + `
platforms:
  - linux/amd64
  - linux/arm64
builder: ` + builder + `
signature: ` + signature + `
`
}

func validateExternalPin(t *testing.T, pin string, allowed []string, base string) (Pin, []error) {
	t.Helper()
	recipeRaw := []byte(validRecipe("workbench"))
	recipe, errs := ValidateRecipe("runtimes/workbench.yaml", recipeRaw, RecipeValidationOptions{
		HarnessBase: base, ExpectedName: "workbench",
	})
	if len(errs) > 0 {
		t.Fatalf("recipe invalid: %v", errs)
	}
	return ValidatePin("runtimes/pins/workbench.yaml", []byte(pin), "workbench", recipe,
		RecipeDigest(recipeRaw), allowed, base)
}

func TestLoadExternalPinSelectsInternalRegistryWithoutBuildID(t *testing.T) {
	internalBase := "registry.internal.example.com:5000/team/harness-base@sha256:" + testHarnessDigest
	internalImage := "registry.internal.example.com:5000/team/runtimes/workbench@sha256:" + testRuntimeDigest
	recipe := strings.Replace(validRecipe("workbench"), testHarnessBase(), internalBase, 1)
	pin := externalTestPin("workbench", recipe, internalImage, PinBuilderExternal, PinSignatureSigned)
	pin = strings.Replace(pin, testHarnessBase(), internalBase, 1)
	pin = strings.Replace(pin, "builder: external\n",
		"built_from_commit: "+strings.Repeat("a", 40)+"\n"+
			"built_at: 2026-12-17T12:00:00Z\n"+
			"provenance: registry/repo#build\n"+
			"sbom: registry/repo:sbom\n"+
			"builder: external\n", 1)
	root := writeTree(t, runtimeFiles(recipe, pin))
	tree, err := Load(root, LoadOptions{
		AllowedRegistries: []string{"registry.internal.example.com:5000/team"},
		HarnessBase:       internalBase,
	})
	if err != nil {
		t.Fatalf("Load() external pin error: %v", err)
	}
	bundle, ok := tree.Runtimes.Bundles["workbench"]
	if !ok {
		t.Fatalf("external pin runtime missing: %+v", tree.Runtimes)
	}
	if bundle.Image != internalImage || bundle.Base != internalBase || bundle.BuildID != "" {
		t.Fatalf("bundle = %+v", bundle)
	}
	if _, err := os.Stat(filepath.Join(root, "runtimes", "pins", "workbench.yaml")); err != nil {
		t.Fatalf("pin file missing: %v", err)
	}
}

func TestValidateExternalPinMetadataAndEnums(t *testing.T) {
	recipe := validRecipe("workbench")
	image := "registry.internal.example.com:5000/team/runtimes/workbench@sha256:" + testRuntimeDigest
	valid := externalTestPin("workbench", recipe, image, PinBuilderExternal, PinSignatureUnsigned)
	allowed := []string{"registry.internal.example.com:5000/team"}
	pin, errs := validateExternalPin(t, valid, allowed, testHarnessBase())
	if len(errs) > 0 {
		t.Fatalf("ValidatePin() valid external pin errors: %v", errs)
	}
	if pin.Builder != PinBuilderExternal || pin.BuildID != "" {
		t.Fatalf("pin = %+v", pin)
	}

	// Explicit empty optional metadata and builder are normalized as omitted.
	empty := strings.Replace(valid, "builder: external\nsignature: unsigned\n",
		"build_id: \"\"\nbuilt_from_commit: \"\"\nbuilt_at: \"\"\nprovenance: \"\"\nsbom: \"\"\nsignature: \"\"\nbuilder: \"\"\n", 1)
	if _, errs := validateExternalPin(t, empty, allowed, testHarnessBase()); len(errs) > 0 {
		t.Fatalf("explicit empty metadata rejected: %v", errs)
	}

	// A 64-hex commit digest and builder: agentarch are accepted too.
	withMetadata := strings.Replace(valid, "builder: external\n",
		"built_from_commit: "+strings.Repeat("b", 64)+"\n"+
			"built_at: 2026-12-17T12:00:00+02:00\n"+
			"builder: agentarch\n", 1)
	if _, errs := validateExternalPin(t, withMetadata, allowed, testHarnessBase()); len(errs) > 0 {
		t.Fatalf("valid metadata rejected: %v", errs)
	}

	// Existing builder-shaped pins without builder remain valid.
	existing := strings.Replace(valid, "builder: external\n", "build_id: rb_test\n", 1)
	if _, errs := validateExternalPin(t, existing, allowed, testHarnessBase()); len(errs) > 0 {
		t.Fatalf("existing pin rejected: %v", errs)
	}
}

func TestValidateExternalPinRejectsInvalidContent(t *testing.T) {
	recipe := validRecipe("workbench")
	image := "registry.internal.example.com:5000/team/runtimes/workbench@sha256:" + testRuntimeDigest
	basePin := externalTestPin("workbench", recipe, image, PinBuilderExternal, PinSignatureUnsigned)
	// Give every secret/metadata case a line to replace.
	basePin = strings.Replace(basePin, "builder: external\n",
		"provenance: inline in image\nsbom: inline in image\nbuilder: external\n", 1)
	allowed := []string{"registry.internal.example.com:5000/team"}
	secret := "ghp_abcdefghijklmnopqrstuvwxyz0123"

	cases := []struct {
		name       string
		pin        string
		allowed    []string
		field      string
		want       string
		notContain string
	}{
		{
			name:  "wrong recipe digest",
			pin:   strings.Replace(basePin, RecipeDigest([]byte(recipe)), "sha256:"+strings.Repeat("9", 64), 1),
			field: "recipe_digest", want: "does not match the recipe",
		},
		{
			name:  "stale mismatched base",
			pin:   strings.Replace(basePin, testHarnessBase(), testHarnessRepository+"@sha256:"+strings.Repeat("4", 64), 1),
			field: "base", want: "must equal the recipe base",
		},
		{
			name:  "disallowed host",
			pin:   strings.Replace(basePin, image, "ghcr.io/evil/runtimes/workbench@sha256:"+testRuntimeDigest, 1),
			field: "image", want: "not allowed",
		},
		{
			name:  "tag image",
			pin:   strings.Replace(basePin, image, "registry.internal.example.com:5000/team/runtimes/workbench:latest", 1),
			field: "image", want: "must be pinned by digest",
		},
		{
			name:  "digest without repository",
			pin:   strings.Replace(basePin, image, `"@sha256:`+testRuntimeDigest+`"`, 1),
			field: "image", want: "must be pinned by digest",
		},
		{
			name:  "placeholder digest",
			pin:   strings.Replace(basePin, image, "registry.internal.example.com:5000/team/runtimes/workbench@sha256:"+strings.Repeat("f", 64), 1),
			field: "image", want: "placeholder digest",
		},
		{
			name:  "secret-like provenance",
			pin:   strings.Replace(basePin, "provenance: inline in image", "provenance: "+secret, 1),
			field: "provenance", want: "secret-like literal", notContain: secret,
		},
		{
			name:  "invalid signature enum",
			pin:   strings.Replace(basePin, "signature: unsigned", "signature: verified-by-tool", 1),
			field: "signature", want: "must be signed, unsigned or failed", notContain: "verified-by-tool",
		},
		{
			name:  "invalid builder enum",
			pin:   strings.Replace(basePin, "builder: external", "builder: mystery-builder", 1),
			field: "builder", want: "must be agentarch or external", notContain: "mystery-builder",
		},
		{
			name:  "oversized build_id",
			pin:   strings.Replace(basePin, "builder: external\n", "build_id: "+strings.Repeat("x", MaxPinBuildIDBytes+1)+"\nbuilder: external\n", 1),
			field: "build_id", want: "must be at most 128 bytes", notContain: strings.Repeat("x", 20),
		},
		{
			name:  "oversized commit metadata",
			pin:   strings.Replace(basePin, "builder: external\n", "built_from_commit: "+strings.Repeat("a", MaxPinBuiltFromCommitBytes+1)+"\nbuilder: external\n", 1),
			field: "built_from_commit", want: "must be at most 64 bytes",
		},
		{
			name:  "invalid commit format",
			pin:   strings.Replace(basePin, "builder: external\n", "built_from_commit: not-a-commit\nbuilder: external\n", 1),
			field: "built_from_commit", want: "40-hex commit or 64-hex sha256 digest",
		},
		{
			name:  "invalid built_at format",
			pin:   strings.Replace(basePin, "builder: external\n", "built_at: 2026-12-17 12:00:00\nbuilder: external\n", 1),
			field: "built_at", want: "RFC 3339",
		},
		{
			name:  "oversized provenance",
			pin:   strings.Replace(basePin, "provenance: inline in image", "provenance: "+strings.Repeat("p", MaxPinProvenanceBytes+1), 1),
			field: "provenance", want: "must be at most 512 bytes",
		},
		{
			name:  "oversized sbom",
			pin:   strings.Replace(basePin, "sbom: inline in image", "sbom: "+strings.Repeat("s", MaxPinSBOMBytes+1), 1),
			field: "sbom", want: "must be at most 512 bytes",
		},
		{
			name: "control character metadata",
			pin: strings.Replace(basePin, "provenance: inline in image",
				`provenance: "line one\nline two"`, 1),
			field: "provenance", want: "single line without control characters",
		},
		{
			name:  "pin file too large",
			pin:   basePin + strings.Repeat("# padding "+strings.Repeat("z", 80)+"\n", 50),
			field: "", want: "must be at most 4096 bytes",
		},
		{
			name:    "host:port sibling rejected",
			pin:     strings.Replace(basePin, image, "registry.internal.example.com:5000/team-evil/runtimes/workbench@sha256:"+testRuntimeDigest, 1),
			allowed: []string{"registry.internal.example.com:5000/team"},
			field:   "image", want: "not allowed",
		},
		{
			name:    "host without port rejected",
			pin:     strings.Replace(basePin, image, "registry.internal.example.com/team/runtimes/workbench@sha256:"+testRuntimeDigest, 1),
			allowed: []string{"registry.internal.example.com:5000/team"},
			field:   "image", want: "not allowed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allow := allowed
			if tc.allowed != nil {
				allow = tc.allowed
			}
			_, errs := validateExternalPin(t, tc.pin, allow, testHarnessBase())
			if len(errs) == 0 {
				t.Fatal("ValidatePin() succeeded, want an error")
			}
			joined := joinFieldErrors(t, errs)
			if tc.field != "" && !strings.Contains(joined, tc.field) {
				t.Fatalf("errors = %q, want field %q", joined, tc.field)
			}
			if tc.want != "" && !strings.Contains(joined, tc.want) {
				t.Fatalf("errors = %q, want %q", joined, tc.want)
			}
			if tc.notContain != "" && strings.Contains(joined, tc.notContain) {
				t.Fatalf("errors = %q, must not echo %q", joined, tc.notContain)
			}
		})
	}
}

func TestRenderExternalPinValidatesSharedBoundsAndOmitsBuildID(t *testing.T) {
	raw := []byte(validRecipe("workbench"))
	recipe, errs := ValidateRecipe("runtimes/workbench.yaml", raw, RecipeValidationOptions{
		HarnessBase: testHarnessBase(), ExpectedName: "workbench",
	})
	if len(errs) > 0 {
		t.Fatalf("recipe invalid: %v", errs)
	}
	in := ExternalPinInput{
		Runtime:      "workbench",
		RecipePath:   "runtimes/workbench.yaml",
		RecipeDigest: RecipeDigest(raw),
		Base:         testHarnessBase(),
		Image:        "registry.internal.example.com:5000/team/runtimes/workbench@sha256:" + testRuntimeDigest,
		Platforms:    []string{"linux/arm64", "linux/amd64"},
		BuiltFrom:    strings.Repeat("a", 40),
		BuiltAt:      "2026-12-17T12:00:00Z",
		Provenance:   "registry/repo#build",
		SBOM:         "registry/repo:sbom",
	}
	out, err := RenderExternalPin(in)
	if err != nil {
		t.Fatalf("RenderExternalPin() error: %v", err)
	}
	text := string(out)
	for _, want := range []string{
		"platforms: [linux/amd64, linux/arm64]",
		"signature: unsigned",
		"builder: external",
		"built_from_commit: " + strings.Repeat("a", 40),
		"built_at: 2026-12-17T12:00:00Z",
		"provenance: registry/repo#build",
		"sbom: registry/repo:sbom",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("pin = %s, want %q", text, want)
		}
	}
	if strings.Contains(text, "build_id") {
		t.Fatalf("external pin must omit build_id:\n%s", text)
	}
	if _, errs := ValidatePin("runtimes/pins/workbench.yaml", out, "workbench", recipe,
		RecipeDigest(raw), []string{"registry.internal.example.com:5000/team"}, testHarnessBase()); len(errs) > 0 {
		t.Fatalf("factory rejected rendered external pin: %v\n%s", errs, out)
	}

	in.Provenance = "ghp_abcdefghijklmnopqrstuvwxyz0123"
	if _, err := RenderExternalPin(in); err == nil || !strings.Contains(err.Error(), "provenance") {
		t.Fatalf("RenderExternalPin(secret) = %v, want provenance error", err)
	}
	in.Provenance = strings.Repeat("p", MaxPinProvenanceBytes+1)
	if _, err := RenderExternalPin(in); err == nil || !strings.Contains(err.Error(), "at most 512 bytes") {
		t.Fatalf("RenderExternalPin(oversized) = %v, want bound error", err)
	}
}
