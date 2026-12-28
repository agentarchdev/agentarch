// Package specialist stores bounded results produced by team-defined
// specialist workflows. A result is a small rubric per analysis step; the
// aggregate fails closed on any non-pass, uncertain or truncated step.
package specialist

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Result and trigger constants.
const (
	RubricVersion = "v1"

	ResultPass = "pass"
	ResultFail = "fail"

	TriggerColumn      = "column"
	TriggerPullRequest = "pull_request"
	TriggerSchedule    = "schedule"
	TriggerManual      = "manual"

	MaxSteps            = 4
	MaxFindingsPerStep  = 20
	MaxFindingFileRunes = 300
	MaxFindingMessage   = 300
	MaxFindingEvidence  = 1000
	MaxFindingLine      = 1000000
	MaxCheckedEntries   = 20
	MaxCheckedEntry     = 300
	MaxNotSureEntries   = 20
	MaxNotSureEntry     = 300
	MaxReviewRunes      = 4000
)

// Errors returned by validation and stores.
var (
	ErrInvalid  = errors.New("specialist: invalid result")
	ErrConflict = errors.New("specialist: result id already exists with different content")
	ErrNotFound = errors.New("specialist: result not found")
)

// Finding is one bounded issue reported by a specialist analysis step.
type Finding struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Evidence string `json:"evidence"`
	Message  string `json:"message"`
}

// Step is one analysis agent's result on a pinned target. Result is "pass" or
// "fail"; uncertainty and truncation fail closed even when Result says pass.
type Step struct {
	Agent          string    `json:"agent"`
	RunID          string    `json:"run_id"`
	Result         string    `json:"result"`
	Review         string    `json:"review,omitempty"`
	Findings       []Finding `json:"findings,omitempty"`
	CheckedAndFine []string  `json:"checked_and_fine,omitempty"`
	NotSure        []string  `json:"not_sure,omitempty"`
	Truncated      bool      `json:"truncated,omitempty"`
}

// Result is the bounded rubric a specialist workflow publishes.
type Result struct {
	Rubric string `json:"rubric"`
	Steps  []Step `json:"steps"`
}

// Validate checks every field bound and returns the fail-closed aggregate
// status: pass only when every step passed with no uncertainty or truncation.
func (r Result) Validate() (string, error) {
	if strings.TrimSpace(r.Rubric) != RubricVersion {
		return "", fmt.Errorf("%w: rubric must be %q", ErrInvalid, RubricVersion)
	}
	if len(r.Steps) == 0 {
		return "", fmt.Errorf("%w: at least one step is required", ErrInvalid)
	}
	if len(r.Steps) > MaxSteps {
		return "", fmt.Errorf("%w: at most %d steps are allowed, got %d", ErrInvalid, MaxSteps, len(r.Steps))
	}
	status := ResultPass
	seenAgents := make(map[string]bool, len(r.Steps))
	seenRuns := make(map[string]bool, len(r.Steps))
	for i, step := range r.Steps {
		if err := validateStep(i, step, seenAgents, seenRuns); err != nil {
			return "", err
		}
		if step.Result != ResultPass || step.Truncated || len(step.NotSure) > 0 {
			status = ResultFail
		}
	}
	return status, nil
}

func validateStep(index int, step Step, seenAgents, seenRuns map[string]bool) error {
	prefix := fmt.Sprintf("steps[%d]", index)
	agent := strings.TrimSpace(step.Agent)
	if agent == "" {
		return fmt.Errorf("%w: %s.agent is required", ErrInvalid, prefix)
	}
	if len(agent) > 200 {
		return fmt.Errorf("%w: %s.agent is too long", ErrInvalid, prefix)
	}
	if seenAgents[agent] {
		return fmt.Errorf("%w: %s repeats agent %q", ErrInvalid, prefix, agent)
	}
	seenAgents[agent] = true
	runID := strings.TrimSpace(step.RunID)
	if runID == "" {
		return fmt.Errorf("%w: %s.run_id is required", ErrInvalid, prefix)
	}
	if len(runID) > 200 {
		return fmt.Errorf("%w: %s.run_id is too long", ErrInvalid, prefix)
	}
	if seenRuns[runID] {
		return fmt.Errorf("%w: %s repeats run_id %q", ErrInvalid, prefix, runID)
	}
	seenRuns[runID] = true
	if step.Result != ResultPass && step.Result != ResultFail {
		return fmt.Errorf("%w: %s.result must be %q or %q", ErrInvalid, prefix, ResultPass, ResultFail)
	}
	if utf8.RuneCountInString(step.Review) > MaxReviewRunes {
		return fmt.Errorf("%w: %s.review exceeds %d runes", ErrInvalid, prefix, MaxReviewRunes)
	}
	if len(step.Findings) > MaxFindingsPerStep {
		return fmt.Errorf("%w: %s.findings exceeds %d entries", ErrInvalid, prefix, MaxFindingsPerStep)
	}
	for j, finding := range step.Findings {
		if err := validateFinding(prefix, j, finding); err != nil {
			return err
		}
	}
	if len(step.CheckedAndFine) == 0 && step.Result == ResultPass {
		return fmt.Errorf("%w: %s.checked_and_fine must list at least one entry", ErrInvalid, prefix)
	}
	if len(step.CheckedAndFine) > MaxCheckedEntries {
		return fmt.Errorf("%w: %s.checked_and_fine exceeds %d entries", ErrInvalid, prefix, MaxCheckedEntries)
	}
	for j, entry := range step.CheckedAndFine {
		if strings.TrimSpace(entry) == "" {
			return fmt.Errorf("%w: %s.checked_and_fine[%d] must not be empty", ErrInvalid, prefix, j)
		}
		if utf8.RuneCountInString(entry) > MaxCheckedEntry {
			return fmt.Errorf("%w: %s.checked_and_fine[%d] exceeds %d runes", ErrInvalid, prefix, j, MaxCheckedEntry)
		}
	}
	if len(step.NotSure) > MaxNotSureEntries {
		return fmt.Errorf("%w: %s.not_sure exceeds %d entries", ErrInvalid, prefix, MaxNotSureEntries)
	}
	for j, entry := range step.NotSure {
		if strings.TrimSpace(entry) == "" {
			return fmt.Errorf("%w: %s.not_sure[%d] must not be empty", ErrInvalid, prefix, j)
		}
		if utf8.RuneCountInString(entry) > MaxNotSureEntry {
			return fmt.Errorf("%w: %s.not_sure[%d] exceeds %d runes", ErrInvalid, prefix, j, MaxNotSureEntry)
		}
	}
	return nil
}

func validateFinding(prefix string, index int, finding Finding) error {
	field := fmt.Sprintf("%s.findings[%d]", prefix, index)
	if utf8.RuneCountInString(finding.File) > MaxFindingFileRunes {
		return fmt.Errorf("%w: %s.file exceeds %d runes", ErrInvalid, field, MaxFindingFileRunes)
	}
	if finding.Line < 0 || finding.Line > MaxFindingLine {
		return fmt.Errorf("%w: %s.line must be between 0 and %d", ErrInvalid, field, MaxFindingLine)
	}
	if utf8.RuneCountInString(finding.Evidence) > MaxFindingEvidence {
		return fmt.Errorf("%w: %s.evidence exceeds %d runes", ErrInvalid, field, MaxFindingEvidence)
	}
	if utf8.RuneCountInString(finding.Message) > MaxFindingMessage {
		return fmt.Errorf("%w: %s.message exceeds %d runes", ErrInvalid, field, MaxFindingMessage)
	}
	return nil
}
