package factory

import (
	"path/filepath"
	"regexp"
	"strings"
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`)

// validateName keeps a workspace or agent name inside the object and label
// grammar Kubernetes accepts, and inside the length a ConfigMap key allows.
func validateName(file, field, name string) error {
	if name == "" {
		return fieldError(file, field, "is required")
	}
	if len(name) > MaxNameLength {
		return fieldError(file, field, "must be at most %d characters, got %d", MaxNameLength, len(name))
	}
	if !namePattern.MatchString(name) {
		return fieldError(file, field,
			"must match %s: lowercase letters, digits, dot, underscore or dash", namePattern.String())
	}
	return nil
}

// resolveAgent applies the workspace defaults and the bundle, then checks every
// reference. A workspace default is a fallback, not a constraint: an agent may
// name anything the catalogue allows.
func resolveAgent(file string, raw agentFile, settings Settings, catalog Catalog, workspace string, runtimeImages map[string]string, workspaceSkills map[string]Skill) (Agent, []error) {
	var errs []error

	if err := validateName(file, "agent", raw.Agent); err != nil {
		errs = append(errs, err)
	}

	runtime := raw.Runtime
	if runtime == "" {
		runtime = settings.Runtime
	}
	if runtime == "" {
		errs = append(errs, fieldError(file, "runtime",
			"is required: set it on the agent or in factory.yaml"))
	}
	bundle, bundleFound := catalog.Bundles[runtime]
	if runtime != "" && !bundleFound {
		errs = append(errs, fieldError(file, "runtime",
			"unknown runtime bundle %q: bundles are defined in catalog.yaml", runtime))
	}
	image := bundle.Image
	teamImage := false
	if override, ok := runtimeImages[runtime]; ok {
		image = override
		teamImage = true
	}

	model := raw.Model
	modelSource := "agent"
	if model == "" {
		model = settings.Model
		modelSource = "factory.yaml"
	}
	if model == "" {
		model = bundle.DefaultModel
		modelSource = "the bundle's default_model"
	}
	switch {
	case model == "":
		errs = append(errs, fieldError(file, "model",
			"is required: name one here, in factory.yaml, or on the bundle"))
	default:
		if _, ok := catalog.Models[model]; !ok {
			errs = append(errs, fieldError(file, "model",
				"unknown model %q (from %s): models are defined in catalog.yaml", model, modelSource))
		} else if bundleFound && !contains(bundle.Models, model) {
			errs = append(errs, fieldError(file, "model",
				"model %q is not allowed by runtime bundle %q", model, runtime))
		}
	}

	if bundleFound {
		workspaceDir := filepath.Dir(filepath.Dir(file))
		for _, skill := range raw.Skills {
			if skill == "" {
				errs = append(errs, fieldError(file, "skills", "skill names must not be empty"))
				continue
			}
			inBundle := contains(bundle.Skills, skill)
			_, inWorkspace := workspaceSkills[skill]
			switch {
			case inBundle && inWorkspace:
				errs = append(errs, fieldError(filepath.Join(workspaceDir, "skills", skill), "",
					"skill %q is also provided by runtime bundle %q; rename one", skill, runtime))
			case !inBundle && !inWorkspace:
				errs = append(errs, fieldError(file, "skills",
					"unknown skill %q for runtime bundle %q and workspace %q", skill, runtime, workspace))
			}
		}
	}

	switch {
	case strings.TrimSpace(raw.Instructions) == "":
		errs = append(errs, fieldError(file, "instructions", "is required"))
	case len(raw.Instructions) > MaxInstructionsBytes:
		errs = append(errs, fieldError(file, "instructions",
			"must be at most %d bytes, got %d", MaxInstructionsBytes, len(raw.Instructions)))
	}

	kind := bundleKind(bundle)
	gateCommands := append([]string(nil), bundle.GateCommands...)
	checks := append([]string(nil), bundle.Checks...)
	if settings.Checks != nil {
		if kind == KindCoding && settings.Checks.Coding != nil && settings.Checks.Coding.Gate != nil {
			gateCommands = append([]string(nil), settings.Checks.Coding.Gate...)
		}
		if kind == KindVerify && settings.Checks.Verify != nil {
			checks = append([]string(nil), settings.Checks.Verify...)
		}
	}
	return Agent{
		Name:                raw.Agent,
		Runtime:             runtime,
		Image:               image,
		TeamImage:           teamImage,
		Model:               model,
		Skills:              raw.Skills,
		Instructions:        raw.Instructions,
		Kind:                kind,
		MaxExecutionSeconds: bundle.MaxExecutionSeconds,
		Resources:           bundle.Resources,
		GateCommands:        gateCommands,
		Checks:              checks,
		Bundle:              bundle,
	}, errs
}

// bundleKind normalises a bundle's kind. An empty kind is the shell runner,
// so every catalogue written before kinds existed keeps its behaviour.
func bundleKind(bundle Bundle) string {
	if bundle.Kind == "" {
		return KindShell
	}
	return bundle.Kind
}

// validateSettings checks the team defaults as references, not as used values:
// an unused default still has to name something the platform knows, so a team
// learns about a typo before the first agent inherits it. The board and policy
// blocks are checked with their own rules.
func validateSettings(file string, settings Settings, catalog Catalog, opts LoadOptions) []error {
	var errs []error
	if settings.Runtime != "" {
		if _, ok := catalog.Bundles[settings.Runtime]; !ok {
			errs = append(errs, fieldError(file, "runtime",
				"unknown runtime bundle %q: bundles are defined in catalog.yaml", settings.Runtime))
		}
	}
	if settings.Model != "" {
		if _, ok := catalog.Models[settings.Model]; !ok {
			errs = append(errs, fieldError(file, "model",
				"unknown model %q: models are defined in catalog.yaml", settings.Model))
		}
	}
	errs = append(errs, validateBoard(file, settings.Board)...)
	errs = append(errs, validatePolicy(file, settings.Policy, opts.maxTimeoutSeconds(), opts.maxBudgetUSD())...)
	errs = append(errs, validateWorkspaceChecks(file, settings.Checks)...)
	return errs
}

// validateWorkspaceChecks checks the explicit command overrides in
// factory.yaml. A list that is present must be non-empty, bounded, and have no
// blank command; an omitted list inherits the bundle default.
func validateWorkspaceChecks(file string, checks *WorkspaceChecks) []error {
	if checks == nil {
		return nil
	}
	var errs []error
	if checks.Coding != nil {
		if checks.Coding.Gate == nil {
			errs = append(errs, fieldError(file, "checks.coding.gate",
				"is required when checks.coding is declared"))
		} else {
			errs = append(errs, validateCommandList(file, "checks.coding.gate", checks.Coding.Gate, true)...)
		}
	}
	if checks.Verify != nil {
		errs = append(errs, validateCommandList(file, "checks.verify", checks.Verify, true)...)
	}
	return errs
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
