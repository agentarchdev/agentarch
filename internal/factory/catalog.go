package factory

import (
	"fmt"
	"sort"
	"strings"
)

// validateCatalog checks the platform-owned catalogue. A broken catalogue is a
// platform problem, but it fails the same CI the team files do so a team learns
// before its own change is blamed.
func validateCatalog(file string, catalog Catalog) []error {
	var errs []error
	if len(catalog.Bundles) == 0 {
		errs = append(errs, fieldError(file, "bundles", "at least one runtime bundle is required"))
	}
	if len(catalog.Models) == 0 {
		errs = append(errs, fieldError(file, "models", "at least one model is required"))
	}

	names := make([]string, 0, len(catalog.Bundles))
	for name := range catalog.Bundles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		bundle := catalog.Bundles[name]
		field := "bundles." + name
		if err := validateName(file, field, name); err != nil {
			errs = append(errs, err)
		}
		if bundle.Image == "" {
			errs = append(errs, fieldError(file, field+".image", "is required"))
		} else if _, err := imageRegistry(bundle.Image); err != nil {
			errs = append(errs, fieldError(file, field+".image", "%v", err))
		}
		if len(bundle.Models) == 0 {
			errs = append(errs, fieldError(file, field+".models", "at least one model is required"))
		}
		allowed := make(map[string]bool, len(bundle.Models))
		for _, model := range bundle.Models {
			allowed[model] = true
			if _, ok := catalog.Models[model]; !ok {
				errs = append(errs, fieldError(file, field+".models",
					"unknown model %q: models are defined under models in this catalogue", model))
			}
		}
		if bundle.DefaultModel == "" {
			errs = append(errs, fieldError(file, field+".default_model", "is required"))
		} else if _, ok := catalog.Models[bundle.DefaultModel]; !ok {
			errs = append(errs, fieldError(file, field+".default_model",
				"unknown model %q: models are defined under models in this catalogue", bundle.DefaultModel))
		} else if !allowed[bundle.DefaultModel] {
			errs = append(errs, fieldError(file, field+".default_model",
				"model %q is not listed in %s.models", bundle.DefaultModel, field))
		}

		switch bundleKind(bundle) {
		case KindShell:
			if bundle.MaxExecutionSeconds != 0 {
				errs = append(errs, fieldError(file, field+".max_execution_seconds",
					"is only valid for a coding bundle"))
			}
			if bundle.Resources != nil {
				errs = append(errs, fieldError(file, field+".resources",
					"is only valid for a coding bundle"))
			}
			if len(bundle.Checks) > 0 {
				errs = append(errs, fieldError(file, field+".checks",
					"is only valid for a verify bundle"))
			}
		case KindCoding:
			errs = append(errs, validateCodingBundle(file, field, bundle)...)
			if len(bundle.Checks) > 0 {
				errs = append(errs, fieldError(file, field+".checks",
					"is only valid for a verify bundle"))
			}
		case KindVerify:
			errs = append(errs, validateVerifyBundle(file, field, bundle)...)
		default:
			errs = append(errs, fieldError(file, field+".kind",
				"unknown kind %q: want %q, %q or %q", bundle.Kind, KindShell, KindCoding, KindVerify))
		}

		seenSkills := make(map[string]bool, len(bundle.Skills))
		for _, skill := range bundle.Skills {
			if skill == "" {
				errs = append(errs, fieldError(file, field+".skills", "skill names must not be empty"))
				continue
			}
			if seenSkills[skill] {
				errs = append(errs, fieldError(file, field+".skills", "duplicate skill %q", skill))
			}
			seenSkills[skill] = true
		}

		seenEnv := make(map[string]bool, len(bundle.Env))
		for _, entry := range bundle.Env {
			envField := field + ".env"
			if entry.Name == "" {
				errs = append(errs, fieldError(file, envField+".name", "is required"))
				continue
			}
			if seenEnv[entry.Name] {
				errs = append(errs, fieldError(file, envField, "duplicate environment variable %q", entry.Name))
			}
			seenEnv[entry.Name] = true
			switch {
			case entry.Value != "" && entry.SecretKeyRef != nil:
				errs = append(errs, fieldError(file, envField+"."+entry.Name,
					"set only one of value and secret_key_ref"))
			case entry.Value == "" && entry.SecretKeyRef == nil:
				errs = append(errs, fieldError(file, envField+"."+entry.Name,
					"one of value and secret_key_ref is required"))
			case entry.SecretKeyRef != nil:
				if entry.SecretKeyRef.Name == "" {
					errs = append(errs, fieldError(file, envField+"."+entry.Name+".secret_key_ref.name", "is required"))
				}
				if entry.SecretKeyRef.Key == "" {
					errs = append(errs, fieldError(file, envField+"."+entry.Name+".secret_key_ref.key", "is required"))
				}
			}
		}
	}

	modelNames := make([]string, 0, len(catalog.Models))
	for name := range catalog.Models {
		modelNames = append(modelNames, name)
	}
	sort.Strings(modelNames)
	for _, name := range modelNames {
		model := catalog.Models[name]
		field := "models." + name
		if err := validateName(file, field, name); err != nil {
			errs = append(errs, err)
		}
		if model.Provider == "" {
			errs = append(errs, fieldError(file, field+".provider", "is required"))
		}
	}
	return errs
}

// validateCodingBundle checks the bounds a coding bundle must carry. The image
// is already digest-pinned by the catalogue check above; this adds the cap and
// the resource profile a harness needs.
func validateCodingBundle(file, field string, bundle Bundle) []error {
	return validateHarnessBundle(file, field, "coding", bundle)
}

func validateVerifyBundle(file, field string, bundle Bundle) []error {
	errs := validateHarnessBundle(file, field, "verify", bundle)
	if len(bundle.Checks) == 0 {
		return append(errs, fieldError(file, field+".checks",
			"at least one check is required for a verify bundle"))
	}
	if len(bundle.Checks) > MaxVerifyChecks {
		errs = append(errs, fieldError(file, field+".checks",
			"must have at most %d checks, got %d", MaxVerifyChecks, len(bundle.Checks)))
	}
	for i, check := range bundle.Checks {
		checkField := fmt.Sprintf("%s.checks[%d]", field, i)
		if strings.TrimSpace(check) == "" {
			errs = append(errs, fieldError(file, checkField, "must not be empty"))
			continue
		}
		if len(check) > MaxVerifyCheckLength {
			errs = append(errs, fieldError(file, checkField,
				"must be at most %d bytes, got %d", MaxVerifyCheckLength, len(check)))
		}
	}
	return errs
}

func validateHarnessBundle(file, field, kind string, bundle Bundle) []error {
	var errs []error
	if bundle.MaxExecutionSeconds <= 0 {
		errs = append(errs, fieldError(file, field+".max_execution_seconds",
			"is required for a %s bundle and must be positive", kind))
	}
	if bundle.Resources == nil {
		errs = append(errs, fieldError(file, field+".resources",
			"is required for a %s bundle", kind))
		return errs
	}
	requests := bundle.Resources.Requests
	if requests.CPU == "" {
		errs = append(errs, fieldError(file, field+".resources.requests.cpu", "is required"))
	}
	if requests.Memory == "" {
		errs = append(errs, fieldError(file, field+".resources.requests.memory", "is required"))
	}
	limits := bundle.Resources.Limits
	if limits.CPU == "" {
		errs = append(errs, fieldError(file, field+".resources.limits.cpu", "is required"))
	}
	if limits.Memory == "" {
		errs = append(errs, fieldError(file, field+".resources.limits.memory", "is required"))
	}
	if limits.EphemeralStorage == "" {
		errs = append(errs, fieldError(file, field+".resources.limits.ephemeral-storage", "is required"))
	}
	return errs
}
