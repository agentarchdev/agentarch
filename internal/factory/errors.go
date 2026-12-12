package factory

import (
	"errors"
	"fmt"
)

// FieldError is one invalid definition, identified by the file and the field
// a team has to change. The loader returns every FieldError it finds, joined,
// so one pull request fixes them together instead of one run at a time.
type FieldError struct {
	// File is the path of the definition that failed, as it appears in the
	// source tree.
	File string
	// Field is the YAML field or field path at fault. Empty means the file as
	// a whole is at fault, such as a YAML syntax error.
	Field string
	// Problem is the human-readable reason.
	Problem string
}

// Error implements error. The file and field come first so a team reading a
// CI log or a run failure sees where to look before what is wrong.
func (e *FieldError) Error() string {
	switch {
	case e.Field != "":
		return fmt.Sprintf("%s: field %q: %s", e.File, e.Field, e.Problem)
	default:
		return fmt.Sprintf("%s: %s", e.File, e.Problem)
	}
}

// PreflightError is a snapshot that names an object a run needs but the
// cluster does not hold. Create reports it as a rejected request before a key
// is minted, so the caller sees the missing object instead of a pod that never
// starts. The message names the object without a wrapper prefix, matching the
// failure text the run API documents.
type PreflightError struct {
	Problem string
}

// Error implements error.
func (e *PreflightError) Error() string { return e.Problem }

// fieldError is the constructor the loader uses.
func fieldError(file, field, format string, args ...any) error {
	return &FieldError{File: file, Field: field, Problem: fmt.Sprintf(format, args...)}
}

// joinErrors is a small wrapper around errors.Join that drops nil entries, so
// callers can append unconditionally without producing a non-nil error for an
// empty slice.
func joinErrors(errs []error) error {
	var kept []error
	for _, err := range errs {
		if err != nil {
			kept = append(kept, err)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return errors.Join(kept...)
}
