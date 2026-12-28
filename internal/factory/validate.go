package factory

import (
	"fmt"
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

// defaultRuntimeResources is the container profile a config-repository runtime
// bundle gets. A recipe installs tools and declares commands, not resources;
// the platform supplies the same profile the shipped harness bundles carry.
func defaultRuntimeResources() *Resources {
	return &Resources{
		Requests: ResourceList{CPU: "500m", Memory: "1Gi"},
		Limits: ResourceList{
			CPU:              "2",
			Memory:           "4Gi",
			EphemeralStorage: "8Gi",
		},
	}
}

// resolveAgent applies the workspace defaults and the bundle, then checks every
// reference. A workspace default is a fallback, not a constraint: an agent may
// name anything the catalogue or a selectable config-repository runtime allows.
func resolveAgent(file string, raw agentFile, settings Settings, catalog Catalog, runtimes RuntimeCatalog, workspace string, runtimeImages map[string]string, workspaceSkills map[string]Skill) (Agent, []error) {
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
	bundle, catalogueBundle := catalog.Bundles[runtime]
	runtimeBundle, runtimeFound, unavailableReason := runtimes.lookup(runtime)
	switch {
	case runtime == "":
	case !catalogueBundle && !runtimeFound:
		if unavailableReason != "" {
			errs = append(errs, fieldError(file, "runtime",
				"runtime %q is not selectable: %s", runtime, unavailableReason))
		} else {
			errs = append(errs, fieldError(file, "runtime",
				"unknown runtime bundle %q: bundles are defined in catalog.yaml or runtimes/<name>.yaml", runtime))
		}
	}

	image := bundle.Image
	teamImage := false
	kind := bundleKind(bundle)
	maxExecutionSeconds := bundle.MaxExecutionSeconds
	resources := bundle.Resources
	gateDefaults := bundle.GateCommands
	checkDefaults := bundle.Checks
	env := bundle.Env

	if runtimeFound && !catalogueBundle {
		// A config-repository runtime bundle is one pinned image that serves
		// both coding and verification. The agent declares which role it
		// plays, and the adapter sets the dispatcher's runner role from it.
		image = runtimeBundle.Image
		teamImage = true
		env = runtimeBundle.Env
		gateDefaults = runtimeBundle.GateCommands
		checkDefaults = runtimeBundle.VerifyCommands
		switch raw.Kind {
		case KindCoding:
			kind = KindCoding
			maxExecutionSeconds = DefaultRuntimeCodingMaxExecutionSeconds
		case KindVerify:
			kind = KindVerify
			maxExecutionSeconds = DefaultRuntimeVerifyMaxExecutionSeconds
		case "":
			errs = append(errs, fieldError(file, "kind",
				"is required for runtime bundle %q: set kind to %q or %q", runtime, KindCoding, KindVerify))
		default:
			errs = append(errs, fieldError(file, "kind",
				"unknown kind %q for runtime bundle %q: want %q or %q", raw.Kind, runtime, KindCoding, KindVerify))
		}
		resources = defaultRuntimeResources()
	} else if raw.Kind != "" {
		errs = append(errs, fieldError(file, "kind",
			"is only valid for a config-repository runtime bundle; catalogue bundle %q has a fixed kind", runtime))
	}

	if override, ok := runtimeImages[runtime]; ok {
		if runtimeFound && !catalogueBundle {
			errs = append(errs, fieldError(file, "runtime",
				"runtime bundle %q is a config-repository runtime; its image is fixed by its pin and cannot be overridden in runtime.yaml", runtime))
		} else {
			image = override
			teamImage = true
		}
	}

	model := raw.Model
	modelSource := "agent"
	if kind == KindVerify && strings.TrimSpace(settings.VerifierModel) != "" {
		model = strings.TrimSpace(settings.VerifierModel)
		modelSource = "factory.yaml verifier_model"
	} else {
		if model == "" {
			model = settings.Model
			modelSource = "factory.yaml"
		}
		if model == "" && catalogueBundle {
			model = bundle.DefaultModel
			modelSource = "the bundle's default_model"
		}
	}
	switch {
	case model == "":
		errs = append(errs, fieldError(file, "model",
			"is required: name one here, in factory.yaml, or on the bundle"))
	default:
		if _, ok := catalog.Models[model]; !ok {
			errs = append(errs, fieldError(file, "model",
				"unknown model %q (from %s): models are defined in catalog.yaml", model, modelSource))
		} else if catalogueBundle && !contains(bundle.Models, model) {
			errs = append(errs, fieldError(file, "model",
				"model %q is not allowed by runtime bundle %q", model, runtime))
		}
	}

	if catalogueBundle || runtimeFound {
		workspaceDir := filepath.Dir(filepath.Dir(file))
		for _, skill := range raw.Skills {
			if skill == "" {
				errs = append(errs, fieldError(file, "skills", "skill names must not be empty"))
				continue
			}
			inBundle := catalogueBundle && contains(bundle.Skills, skill)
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

	gateCommands := append([]string(nil), gateDefaults...)
	gateFixAttempts := 0
	checks := append([]string(nil), checkDefaults...)
	if settings.Checks != nil {
		if kind == KindCoding && settings.Checks.Coding != nil {
			gateFixAttempts = settings.Checks.Coding.GateFixAttempts
		}
		if kind == KindCoding && settings.Checks.Coding != nil && settings.Checks.Coding.Gate != nil {
			gateCommands = append([]string(nil), settings.Checks.Coding.Gate...)
		}
		if kind == KindVerify && settings.Checks.Verify != nil {
			checks = append([]string(nil), settings.Checks.Verify...)
		}
	}
	resolvedBundle := bundle
	resolvedBundle.Env = env
	if !catalogueBundle && runtimeFound {
		resolvedBundle.Image = image
		resolvedBundle.MaxExecutionSeconds = maxExecutionSeconds
		resolvedBundle.Resources = resources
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
		MaxExecutionSeconds: maxExecutionSeconds,
		Resources:           resources,
		GateCommands:        gateCommands,
		GateFixAttempts:     gateFixAttempts,
		Checks:              checks,
		Bundle:              resolvedBundle,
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
func validateSettings(file string, settings Settings, catalog Catalog, runtimes RuntimeCatalog, opts LoadOptions) []error {
	var errs []error
	if settings.Runtime != "" {
		if _, ok := catalog.Bundles[settings.Runtime]; !ok {
			_, found, reason := runtimes.lookup(settings.Runtime)
			switch {
			case found:
			case reason != "":
				errs = append(errs, fieldError(file, "runtime",
					"runtime %q is not selectable: %s", settings.Runtime, reason))
			default:
				errs = append(errs, fieldError(file, "runtime",
					"unknown runtime bundle %q: bundles are defined in catalog.yaml or runtimes/<name>.yaml", settings.Runtime))
			}
		}
	}
	if settings.Model != "" {
		if _, ok := catalog.Models[settings.Model]; !ok {
			errs = append(errs, fieldError(file, "model",
				"unknown model %q: models are defined in catalog.yaml", settings.Model))
		}
	}
	if settings.VerifierModel != "" {
		if _, ok := catalog.Models[settings.VerifierModel]; !ok {
			errs = append(errs, fieldError(file, "verifier_model",
				"unknown model %q: models are defined in catalog.yaml", settings.VerifierModel))
		}
	}
	errs = append(errs, validateBoard(file, settings.Board)...)
	errs = append(errs, validatePolicy(file, settings.Policy, opts.maxTimeoutSeconds(), opts.maxBudgetUSD())...)
	errs = append(errs, validateWorkspaceChecks(file, settings.Checks)...)
	errs = append(errs, validateIntakeSettings(file, settings.Intake)...)
	return errs
}

func validateIntakeSettings(file string, intake *IntakeSettings) []error {
	if intake == nil {
		return nil
	}
	var errs []error
	if intake.Issues != nil {
		if strings.TrimSpace(intake.Issues.Stage) == "" {
			errs = append(errs, fieldError(file, "intake.issues.stage", "is required"))
		}
		if len(intake.Issues.Labels) == 0 {
			errs = append(errs, fieldError(file, "intake.issues.labels", "must list at least one label"))
		}
		if len(intake.Issues.Labels) > 20 {
			errs = append(errs, fieldError(file, "intake.issues.labels", "must have at most 20 labels, got %d", len(intake.Issues.Labels)))
		}
		seen := make(map[string]bool, len(intake.Issues.Labels))
		for i, raw := range intake.Issues.Labels {
			label := strings.TrimSpace(raw)
			switch {
			case label == "":
				errs = append(errs, fieldError(file, fmt.Sprintf("intake.issues.labels[%d]", i), "must not be empty"))
			case len([]rune(label)) > 50:
				errs = append(errs, fieldError(file, fmt.Sprintf("intake.issues.labels[%d]", i), "must be at most 50 characters"))
			case seen[strings.ToLower(label)]:
				errs = append(errs, fieldError(file, fmt.Sprintf("intake.issues.labels[%d]", i), "label %q is listed more than once", label))
			default:
				seen[strings.ToLower(label)] = true
			}
		}
	}
	if intake.Signal != nil && strings.TrimSpace(intake.Signal.Stage) == "" {
		errs = append(errs, fieldError(file, "intake.signal.stage", "is required"))
	}
	if intake.Revert != nil && strings.TrimSpace(intake.Revert.Stage) == "" {
		errs = append(errs, fieldError(file, "intake.revert.stage", "is required"))
	}
	return errs
}

// validateIntakeAgainstSquad requires every intake stage to name a non-human
// squad stage, so intake can never synthesize an approval.
func validateIntakeAgainstSquad(file string, intake *IntakeSettings, squad *Squad) []error {
	if intake == nil {
		return nil
	}
	var errs []error
	check := func(field, stageName string) {
		if strings.TrimSpace(stageName) == "" {
			return
		}
		if squad == nil {
			errs = append(errs, fieldError(file, field, "requires squad.yaml so the stage names a non-human column"))
			return
		}
		for _, stage := range squad.Stages {
			if stage.Column != strings.TrimSpace(stageName) {
				continue
			}
			switch stage.Action {
			case SquadActionAgent, SquadActionLeader, SquadActionVerify, SquadActionWorkflow:
				return
			default:
				errs = append(errs, fieldError(file, field,
					"column %q is a %s stage; intake only starts agent, leader, verify, or workflow stages", stage.Column, stage.Action))
				return
			}
		}
		errs = append(errs, fieldError(file, field, "column %q has no stage in squad.yaml", stageName))
	}
	if intake.Issues != nil {
		check("intake.issues.stage", intake.Issues.Stage)
	}
	if intake.Signal != nil {
		check("intake.signal.stage", intake.Signal.Stage)
	}
	if intake.Revert != nil {
		check("intake.revert.stage", intake.Revert.Stage)
	}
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
		if checks.Coding.GateFixAttempts < 0 {
			errs = append(errs, fieldError(file, "checks.coding.gate_fix_attempts",
				"must be zero or positive, got %d", checks.Coding.GateFixAttempts))
		} else if checks.Coding.GateFixAttempts > MaxGateFixAttempts {
			errs = append(errs, fieldError(file, "checks.coding.gate_fix_attempts",
				"must be at most %d, the platform ceiling", MaxGateFixAttempts))
		}
	}
	if checks.Verify != nil {
		errs = append(errs, validateCommandList(file, "checks.verify", checks.Verify, true)...)
	}
	errs = append(errs, validateRequiredChecks(file, "checks.required_checks", checks.RequiredChecks)...)
	return errs
}

// validateRequiredChecks checks the workspace's required GitHub check names.
// Names are trimmed, bounded, non-duplicated (case-insensitively), and may not
// carry control characters or leading/trailing whitespace.
func validateRequiredChecks(file, field string, names []string) []error {
	var errs []error
	if len(names) > MaxRequiredChecks {
		errs = append(errs, fieldError(file, field,
			"must have at most %d checks, got %d", MaxRequiredChecks, len(names)))
	}
	seen := make(map[string]bool, len(names))
	for i, raw := range names {
		itemField := fmt.Sprintf("%s[%d]", field, i)
		name := strings.TrimSpace(raw)
		if name == "" {
			errs = append(errs, fieldError(file, itemField, "must not be empty"))
			continue
		}
		if name != raw {
			errs = append(errs, fieldError(file, itemField,
				"must not have leading or trailing whitespace"))
		}
		if len([]rune(name)) > MaxRequiredCheckNameLength {
			errs = append(errs, fieldError(file, itemField,
				"must be at most %d characters, got %d", MaxRequiredCheckNameLength, len([]rune(name))))
		}
		hasControl := false
		for _, r := range name {
			if r < 0x20 || r == 0x7f {
				hasControl = true
				break
			}
		}
		if hasControl {
			errs = append(errs, fieldError(file, itemField, "must be a single line with no control characters"))
		}
		key := strings.ToLower(name)
		if seen[key] {
			errs = append(errs, fieldError(file, itemField, "duplicates required check %q", name))
		}
		seen[key] = true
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
