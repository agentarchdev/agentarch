package factory

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Pin is a validated runtimes/pins/<name>.yaml record. It is platform-written
// (Phase 2b builder) and is the activation switch for a config-repo runtime:
// a recipe is selectable only when a matching pin exists and validates against
// it. The fields needed to activate a runtime are required; build metadata is
// optional so a hand-crafted fixture and the builder share one shape.
type Pin struct {
	Runtime      string   `yaml:"runtime"`
	Recipe       string   `yaml:"recipe"`
	RecipeDigest string   `yaml:"recipe_digest"`
	Base         string   `yaml:"base"`
	Image        string   `yaml:"image"`
	Platforms    []string `yaml:"platforms"`
	BuildID      string   `yaml:"build_id"`
	BuiltFrom    string   `yaml:"built_from_commit"`
	BuiltAt      string   `yaml:"built_at"`
	Provenance   string   `yaml:"provenance"`
	SBOM         string   `yaml:"sbom"`
	Signature    string   `yaml:"signature"`
}

// RuntimeBundle is one selectable config-repository runtime resolved from a
// valid recipe and its matching pin. It behaves like a catalogue bundle but is
// owned by the configuration repository: one pinned image serves both coding
// and verification, with the agent declaring its role.
type RuntimeBundle struct {
	Name           string
	Image          string
	RecipeDigest   string
	Base           string
	Platforms      []string
	Env            []EnvVar
	GateCommands   []string
	VerifyCommands []string
	EgressHosts    []string
	BuildID        string
}

// RuntimeCatalog is the configuration repository's runtime recipe state.
// Bundles are selectable; Unavailable maps a recipe name to why it is not
// selectable (for example no pin yet), so a workspace reference fails with a
// clear reason instead of silently falling back.
type RuntimeCatalog struct {
	Bundles     map[string]RuntimeBundle
	Unavailable map[string]string
}

// lookup returns a selectable bundle or an unavailability reason.
func (c RuntimeCatalog) lookup(name string) (RuntimeBundle, bool, string) {
	if bundle, ok := c.Bundles[name]; ok {
		return bundle, true, ""
	}
	if reason, ok := c.Unavailable[name]; ok {
		return RuntimeBundle{}, false, reason
	}
	return RuntimeBundle{}, false, ""
}

// loadRuntimeCatalog reads runtimes/<name>.yaml and runtimes/pins/<name>.yaml
// from the configuration source root and resolves the selectable bundles. Any
// invalid recipe or pin is a validation error; a recipe with no pin is simply
// not selectable and is recorded as unavailable.
func loadRuntimeCatalog(source string, catalog Catalog, opts LoadOptions) (RuntimeCatalog, []error) {
	result := RuntimeCatalog{
		Bundles:     make(map[string]RuntimeBundle),
		Unavailable: make(map[string]string),
	}
	root := filepath.Join(source, "runtimes")
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return result, []error{fieldError(root, "", "%v", err)}
	}
	if !info.IsDir() {
		return result, []error{fieldError(root, "", "must be a directory holding <name>.yaml recipes and pins/")}
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return result, []error{fieldError(root, "", "%v", err)}
	}
	var errs []error
	type loadedRecipe struct {
		recipe Recipe
		digest string
		file   string
	}
	recipes := make(map[string]loadedRecipe)

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			if name == "pins" {
				continue
			}
			errs = append(errs, fieldError(filepath.Join(root, name), "",
				"is not a runtime file; runtimes/ holds <name>.yaml recipes and pins/"))
			continue
		}
		if !strings.HasSuffix(name, ".yaml") {
			errs = append(errs, fieldError(filepath.Join(root, name), "",
				"must be a runtime recipe named <name>.yaml"))
			continue
		}
		recipeName := strings.TrimSuffix(name, ".yaml")
		path := filepath.Join(root, name)
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			errs = append(errs, fieldError(path, "", "%v", readErr))
			continue
		}
		recipe, recipeErrs := ValidateRecipe(path, raw, RecipeValidationOptions{
			HarnessBase:  opts.HarnessBase,
			ExpectedName: recipeName,
		})
		if len(recipeErrs) > 0 {
			errs = append(errs, recipeErrs...)
			continue
		}
		if _, clash := catalog.Bundles[recipeName]; clash {
			errs = append(errs, fieldError(path, "name",
				"runtime recipe %q conflicts with a catalogue bundle of the same name", recipeName))
			continue
		}
		recipes[recipeName] = loadedRecipe{recipe: recipe, digest: RecipeDigest(raw), file: path}
	}

	pinsRoot := filepath.Join(root, "pins")
	pinEntries, pinErr := os.ReadDir(pinsRoot)
	if pinErr != nil && !os.IsNotExist(pinErr) {
		errs = append(errs, fieldError(pinsRoot, "", "%v", pinErr))
	}
	pinned := make(map[string]bool)
	if pinErr == nil {
		for _, entry := range pinEntries {
			name := entry.Name()
			path := filepath.Join(pinsRoot, name)
			if entry.IsDir() || !strings.HasSuffix(name, ".yaml") {
				errs = append(errs, fieldError(path, "",
					"must be a runtime pin named <name>.yaml"))
				continue
			}
			pinName := strings.TrimSuffix(name, ".yaml")
			recipeInfo, known := recipes[pinName]
			if !known {
				errs = append(errs, fieldError(path, "runtime",
					"names runtime %q, which has no recipe at %s", pinName, recipePath(pinName)))
				continue
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				errs = append(errs, fieldError(path, "", "%v", readErr))
				continue
			}
			pin, pinErrs := ValidatePin(path, raw, pinName, recipeInfo.recipe, recipeInfo.digest,
				opts.AllowedRegistries, opts.HarnessBase)
			if len(pinErrs) > 0 {
				errs = append(errs, pinErrs...)
				result.Unavailable[pinName] = "its pin is invalid; fix the reported pin finding before selecting it"
				continue
			}
			pinned[pinName] = true
			result.Bundles[pinName] = bundleFromPin(pinName, pin, recipeInfo.recipe)
		}
	}
	for name := range recipes {
		if pinned[name] {
			continue
		}
		if _, already := result.Unavailable[name]; !already {
			result.Unavailable[name] = "runtime recipe " + recipePath(name) +
				" has no matching pin " + pinPath(name) +
				"; it is not selectable until a pinned build is merged"
		}
	}
	return result, errs
}

// ValidatePin decodes and validates one pin file against its recipe. It
// enforces the spec §4.2 activation contract: matching name and path, exact
// recipe bytes digest, matching base digest, digest-pinned image from an
// allowed registry, and the recipe's platform set.
func ValidatePin(file string, raw []byte, expectedName string, recipe Recipe, recipeDigest string,
	allowedRegistries []string, harnessBase string) (Pin, []error) {
	var pin Pin
	if len(raw) == 0 {
		return pin, []error{fieldError(file, "", "is empty")}
	}
	if err := decodeStrictBytes(file, raw, &pin); err != nil {
		var fieldErr *FieldError
		if errors.As(err, &fieldErr) {
			return pin, []error{err}
		}
		var joined interface{ Unwrap() []error }
		if errors.As(err, &joined) {
			return pin, joined.Unwrap()
		}
		return pin, []error{err}
	}
	errs := validatePin(file, pin, expectedName, recipe, recipeDigest, allowedRegistries, harnessBase)
	return pin, errs
}

func validatePin(file string, pin Pin, expectedName string, recipe Recipe, recipeDigest string,
	allowedRegistries []string, harnessBase string) []error {
	var errs []error

	if strings.TrimSpace(pin.Runtime) == "" {
		errs = append(errs, fieldError(file, "runtime", "is required"))
	} else {
		if err := validateName(file, "runtime", pin.Runtime); err != nil {
			errs = append(errs, err)
		}
		if expectedName != "" && pin.Runtime != expectedName {
			errs = append(errs, fieldError(file, "runtime",
				"must match the pin file name %q, got %q", expectedName, pin.Runtime))
		}
		if pin.Runtime != recipe.Name {
			errs = append(errs, fieldError(file, "runtime",
				"must match the recipe name %q, got %q", recipe.Name, pin.Runtime))
		}
	}

	wantRecipePath := recipePath(recipe.Name)
	if strings.TrimSpace(pin.Recipe) == "" {
		errs = append(errs, fieldError(file, "recipe", "is required"))
	} else if got := trimRecipePath(pin.Recipe); got != wantRecipePath {
		errs = append(errs, fieldError(file, "recipe",
			"must be %q, got %q", wantRecipePath, got))
	}

	if _, ok := normalizeRecipeDigest(pin.RecipeDigest); !ok {
		errs = append(errs, fieldError(file, "recipe_digest",
			"must be sha256:<64 hex>, got %q", pin.RecipeDigest))
	} else if recipeDigest != "" && pin.RecipeDigest != recipeDigest {
		errs = append(errs, fieldError(file, "recipe_digest",
			"does not match the recipe at %s (recipe digest %s); the recipe changed after its pin",
			wantRecipePath, recipeDigest))
	}

	if strings.TrimSpace(pin.Base) == "" {
		errs = append(errs, fieldError(file, "base", "is required"))
	} else {
		if _, err := imageRegistry(pin.Base); err != nil {
			errs = append(errs, fieldError(file, "base", "%v", err))
		} else if digest, ok := digestFromReference(pin.Base); ok && isPlaceholderDigest(digest) {
			errs = append(errs, fieldError(file, "base",
				"uses the placeholder harness base digest; a pin requires the published platform harness base"))
		} else if pin.Base != recipe.Base {
			errs = append(errs, fieldError(file, "base",
				"must equal the recipe base %s, got %s", recipe.Base, pin.Base))
		} else if strings.TrimSpace(harnessBase) != "" && pin.Base != strings.TrimSpace(harnessBase) {
			errs = append(errs, fieldError(file, "base",
				"is not the current platform harness base %s", strings.TrimSpace(harnessBase)))
		}
	}

	if strings.TrimSpace(pin.Image) == "" {
		errs = append(errs, fieldError(file, "image", "is required"))
	} else {
		if digest, ok := digestFromReference(pin.Image); ok && isPlaceholderDigest(digest) {
			errs = append(errs, fieldError(file, "image",
				"uses a placeholder digest; a pin requires the published built image"))
		}
		errs = append(errs, validateTeamImage(file, "image", pin.Image, allowedRegistries)...)
	}

	pinPlatforms := pin.Platforms
	if len(pinPlatforms) == 0 {
		errs = append(errs, fieldError(file, "platforms", "at least one platform is required"))
	} else {
		platformErrs := validateRecipePlatforms(file, pinPlatforms)
		errs = append(errs, platformErrs...)
		if len(platformErrs) == 0 && !sameStringSet(pinPlatforms, recipe.RecipePlatforms()) {
			errs = append(errs, fieldError(file, "platforms",
				"must match the recipe platforms %s, got %s",
				strings.Join(recipe.RecipePlatforms(), ", "), strings.Join(pinPlatforms, ", ")))
		}
	}

	switch pin.Signature {
	case "", "signed", "unsigned", "failed":
	default:
		errs = append(errs, fieldError(file, "signature",
			"must be signed, unsigned or failed, got %q", pin.Signature))
	}
	for field, value := range map[string]string{
		"build_id":          pin.BuildID,
		"built_from_commit": pin.BuiltFrom,
		"built_at":          pin.BuiltAt,
		"provenance":        pin.Provenance,
		"sbom":              pin.SBOM,
	} {
		if reason := secretLikeReason(value); reason != "" {
			errs = append(errs, fieldError(file, field, "%s", reason))
		}
	}
	return errs
}

func bundleFromPin(name string, pin Pin, recipe Recipe) RuntimeBundle {
	bundle := RuntimeBundle{
		Name:           name,
		Image:          pin.Image,
		RecipeDigest:   pin.RecipeDigest,
		Base:           pin.Base,
		Platforms:      append([]string(nil), pin.Platforms...),
		EgressHosts:    append([]string(nil), recipe.EgressHosts...),
		BuildID:        pin.BuildID,
		GateCommands:   append([]string(nil), recipe.DefaultsCommands().GateCommands...),
		VerifyCommands: append([]string(nil), recipe.DefaultsCommands().VerifyCommands...),
	}
	keys := make([]string, 0, len(recipe.Env))
	for key := range recipe.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		bundle.Env = append(bundle.Env, EnvVar{Name: key, Value: recipe.Env[key]})
	}
	return bundle
}

// DefaultsCommands returns the recipe defaults, or an empty value when the
// recipe declares none. It never returns a nil pointer.
func (r Recipe) DefaultsCommands() RecipeDefaults {
	if r.Defaults == nil {
		return RecipeDefaults{}
	}
	return *r.Defaults
}

func sameStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	seen := make(map[string]bool, len(left))
	for _, value := range left {
		seen[value] = true
	}
	for _, value := range right {
		if !seen[value] {
			return false
		}
	}
	return true
}
