package lessonturn

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/lesson"
)

// Candidate kinds the model may answer.
const (
	CandidateKindLesson = "lesson"
	CandidateKindNoop   = "noop"
)

// Outcome status strings used by the turn. They match rejection.Outcome
// statuses without making this package's validator depend on the Kubernetes
// record package.
const (
	TurnStatusNoop      = "noop"
	TurnStatusCandidate = "candidate"
	TurnStatusRejected  = "rejected"
	TurnStatusFailed    = "failed"
)

const (
	// maxAnswerReasonChars keeps a model reason inside the outcome record
	// bounds and the candidate string bound.
	maxAnswerReasonChars = 2000
	// maxCandidateStringChars matches the outcome candidate string bound.
	maxCandidateStringChars = 2000
	// maxCandidateListEntries matches the outcome candidate list bound. The
	// candidate's fixed shape then keeps its JSON value count well under the
	// outcome node cap.
	maxCandidateListEntries = 128
	// maxCandidateJSONBytes matches the outcome candidate bound.
	maxCandidateJSONBytes = 16 * 1024
	// maxFindings matches the outcome findings bound.
	maxFindings = 64
	// maxFindingChars matches the outcome finding bound.
	maxFindingChars = 500
)

// Candidate is a validated lesson-turn answer. EvidenceDigest is set by the
// platform, never by the model, so the PR body can repeat exactly what the turn
// saw.
type Candidate struct {
	Kind           string           `json:"kind"`
	Reason         string           `json:"reason,omitempty"`
	Lesson         *CandidateLesson `json:"lesson,omitempty"`
	EvidenceDigest string           `json:"evidence_digest,omitempty"`
}

// CandidateLesson is the normalized lesson the model proposed.
type CandidateLesson struct {
	Role          string           `json:"role"`
	Trigger       string           `json:"trigger"`
	AppliesTo     lesson.AppliesTo `json:"applies_to"`
	Text          string           `json:"text"`
	ExpiresInDays int              `json:"expires_in_days"`
	Supersedes    string           `json:"supersedes,omitempty"`
}

// LessonLink is one existing non-expired lesson in the pinned workspace. The
// validator uses the links to resolve active ids and supersedes cycles without
// reading configuration itself.
type LessonLink struct {
	ID         string `json:"id"`
	Supersedes string `json:"supersedes,omitempty"`
}

// CandidateContext is the trusted validation context derived from the pinned
// rejection and configuration. It is passed to the turn activity but is not
// part of the evidence bundle or the model message.
type CandidateContext struct {
	Workspace string       `json:"workspace,omitempty"`
	Trigger   string       `json:"trigger,omitempty"`
	Roles     []string     `json:"roles,omitempty"`
	Stages    []string     `json:"stages,omitempty"`
	Lessons   []LessonLink `json:"lessons,omitempty"`
}

// CandidateValidation is the result of validating one model answer.
type CandidateValidation struct {
	Kind      string
	Reason    string
	Candidate *Candidate
	Findings  []string
}

// candidateAnswer is the strict input shape. It is separate from Candidate so
// a model cannot supply the platform-owned evidence digest.
type candidateAnswer struct {
	Kind   string           `json:"kind"`
	Reason string           `json:"reason"`
	Lesson *candidateLesson `json:"lesson"`
}

type candidateLesson struct {
	Role          string           `json:"role"`
	Trigger       string           `json:"trigger"`
	AppliesTo     lesson.AppliesTo `json:"applies_to"`
	Text          string           `json:"text"`
	ExpiresInDays json.RawMessage  `json:"expires_in_days"`
	Supersedes    string           `json:"supersedes"`
}

// ValidateAnswer decodes one JSON object strictly and judges it before anything
// can be published. Unknown fields, wrong types and every schema or lint rule
// become findings; a valid lesson is returned with the evidence digest echoed.
func ValidateAnswer(raw json.RawMessage, ctx CandidateContext, evidenceDigest string) CandidateValidation {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var answer candidateAnswer
	if err := decoder.Decode(&answer); err != nil {
		return CandidateValidation{Findings: []string{
			safeFinding("answer", schemaError(err)),
		}}
	}
	if err := ensureNoTrailing(decoder); err != nil {
		return CandidateValidation{Findings: []string{
			safeFinding("answer", err.Error()),
		}}
	}

	reason := strings.TrimSpace(answer.Reason)
	var findings []string
	add := func(field, message string) {
		if len(findings) >= maxFindings {
			return
		}
		findings = append(findings, safeFinding(field, message))
	}
	switch {
	case reason == "":
		add("reason", "is required")
	case utf8.RuneCountInString(reason) > maxAnswerReasonChars:
		add("reason", fmt.Sprintf("must be at most %d characters, got %d",
			maxAnswerReasonChars, utf8.RuneCountInString(reason)))
	}
	for _, violation := range lesson.CheckString("reason", answer.Reason, true) {
		add(violation.Field, violation.Message)
	}

	kind := strings.TrimSpace(answer.Kind)
	switch kind {
	case CandidateKindNoop:
		if answer.Lesson != nil {
			add("lesson", `must be omitted when kind is "noop"`)
		}
		if len(findings) > 0 {
			return CandidateValidation{Kind: kind, Reason: reason, Findings: findings}
		}
		return CandidateValidation{Kind: kind, Reason: reason}

	case CandidateKindLesson:
		if answer.Lesson == nil {
			add("lesson", `is required when kind is "lesson"`)
			return CandidateValidation{Kind: kind, Reason: reason, Findings: findings}
		}
		candidate, lessonFindings := validateCandidateLesson(answer.Lesson, reason, ctx, add)
		findings = append(findings, lessonFindings...)
		if len(findings) > maxFindings {
			findings = findings[:maxFindings]
		}
		if len(findings) > 0 {
			return CandidateValidation{Kind: kind, Reason: reason, Findings: findings}
		}
		candidate.EvidenceDigest = evidenceDigest
		return CandidateValidation{
			Kind:      kind,
			Reason:    reason,
			Candidate: candidate,
		}

	case "":
		add("kind", "is required: one of lesson or noop")
	default:
		add("kind", fmt.Sprintf("%q is not allowed: one of lesson or noop", clipString(kind, 80)))
	}
	return CandidateValidation{Kind: kind, Reason: reason, Findings: findings}
}

func validateCandidateLesson(
	input *candidateLesson, reason string, ctx CandidateContext, add func(string, string),
) (*Candidate, []string) {
	roles := make(map[string]bool, len(ctx.Roles))
	for _, role := range ctx.Roles {
		roles[role] = true
	}
	stages := make(map[string]bool, len(ctx.Stages))
	for _, stage := range ctx.Stages {
		stages[stage] = true
	}
	checkStringBound := func(field, value string) {
		if n := utf8.RuneCountInString(value); n > maxCandidateStringChars {
			add(field, fmt.Sprintf("must be at most %d characters, got %d",
				maxCandidateStringChars, n))
		}
	}

	for _, violation := range lesson.CheckString("lesson.role", input.Role, true) {
		add(violation.Field, violation.Message)
	}
	checkStringBound("lesson.role", input.Role)
	if err := lesson.CheckRole(input.Role, roles); err != nil {
		add("lesson.role", err.Error())
	}

	for _, violation := range lesson.CheckString("lesson.trigger", input.Trigger, false) {
		add(violation.Field, violation.Message)
	}
	checkStringBound("lesson.trigger", input.Trigger)
	if err := lesson.CheckTrigger(input.Trigger); err != nil {
		add("lesson.trigger", err.Error())
	}
	if ctx.Trigger != "" && input.Trigger != ctx.Trigger {
		add("lesson.trigger", fmt.Sprintf("trigger %q must equal the rejection trigger %q",
			input.Trigger, ctx.Trigger))
	}

	if len(input.AppliesTo.Stages) > maxCandidateListEntries {
		add("lesson.applies_to.stages", fmt.Sprintf("must have at most %d entries, got %d",
			maxCandidateListEntries, len(input.AppliesTo.Stages)))
	}
	for i, stage := range input.AppliesTo.Stages {
		field := fmt.Sprintf("lesson.applies_to.stages[%d]", i)
		for _, violation := range lesson.CheckString(field, stage, true) {
			add(violation.Field, violation.Message)
		}
		checkStringBound(field, stage)
		if err := lesson.CheckStage(stage, stages); err != nil {
			add(field, err.Error())
		}
	}
	if len(input.AppliesTo.Paths) > maxCandidateListEntries {
		add("lesson.applies_to.paths", fmt.Sprintf("must have at most %d entries, got %d",
			maxCandidateListEntries, len(input.AppliesTo.Paths)))
	}
	for i, pattern := range input.AppliesTo.Paths {
		field := fmt.Sprintf("lesson.applies_to.paths[%d]", i)
		checkStringBound(field, pattern)
		if err := lesson.CheckPath(pattern); err != nil {
			add(field, err.Error())
		}
	}

	for _, violation := range lesson.LintText(input.Text) {
		add("lesson."+violation.Field, violation.Message)
	}

	expiry := lesson.DefaultExpiryDays
	if raw := bytes.TrimSpace(input.ExpiresInDays); len(raw) > 0 {
		// Omitted defaults to 90; an explicit null is a wrong type, not an
		// omission, so the model cannot silently reset expiry with null.
		if bytes.Equal(raw, []byte("null")) {
			add("lesson.expires_in_days", "has the wrong type: must be an integer")
		} else {
			var parsed int
			if err := json.Unmarshal(raw, &parsed); err != nil {
				add("lesson.expires_in_days", "has the wrong type: must be an integer")
			} else {
				expiry = parsed
			}
		}
	}
	if expiry < 1 || expiry > lesson.MaxExpiryDays {
		add("lesson.expires_in_days", fmt.Sprintf("must be between 1 and %d, got %d",
			lesson.MaxExpiryDays, expiry))
	}

	if input.Supersedes != "" {
		for _, violation := range lesson.CheckString("lesson.supersedes", input.Supersedes, false) {
			add(violation.Field, violation.Message)
		}
		checkStringBound("lesson.supersedes", input.Supersedes)
		if err := lesson.CheckID(input.Supersedes); err != nil {
			add("lesson.supersedes", "must name a lesson id: "+err.Error())
		} else {
			links := make(map[string]string, len(ctx.Lessons))
			superseded := make(map[string]bool, len(ctx.Lessons))
			edges := make(map[string]string, len(ctx.Lessons))
			for _, link := range ctx.Lessons {
				links[link.ID] = link.Supersedes
				if link.Supersedes != "" && link.Supersedes != link.ID {
					superseded[link.Supersedes] = true
					edges[link.ID] = link.Supersedes
				}
			}
			if _, exists := links[input.Supersedes]; !exists || superseded[input.Supersedes] {
				add("lesson.supersedes", fmt.Sprintf(
					"lesson %q is not an active lesson in this workspace", input.Supersedes))
			}
			for _, cycle := range lesson.SupersedesCycles(edges) {
				add("lesson.supersedes", "the supersedes graph forms a cycle: "+strings.Join(cycle, " -> "))
			}
		}
	}

	candidate := &Candidate{
		Kind:   CandidateKindLesson,
		Reason: reason,
		Lesson: &CandidateLesson{
			Role:    input.Role,
			Trigger: input.Trigger,
			AppliesTo: lesson.AppliesTo{
				Stages: append([]string(nil), input.AppliesTo.Stages...),
				Paths:  append([]string(nil), input.AppliesTo.Paths...),
			},
			Text:          input.Text,
			ExpiresInDays: expiry,
			Supersedes:    input.Supersedes,
		},
	}
	if encoded, err := json.Marshal(candidate); err != nil {
		add("candidate", "could not be encoded")
	} else if len(encoded) > maxCandidateJSONBytes {
		add("candidate", fmt.Sprintf("is larger than %d bytes", maxCandidateJSONBytes))
	}
	return candidate, nil
}

func ensureNoTrailing(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("must contain exactly one JSON object")
		}
		return fmt.Errorf("invalid trailing content: %v", err)
	}
	return nil
}

func schemaError(err error) string {
	if syntax, ok := err.(*json.SyntaxError); ok {
		return fmt.Sprintf("is not valid JSON: %v", syntax)
	}
	if _, ok := err.(*json.UnmarshalTypeError); ok {
		return "has a field of the wrong type: " + err.Error()
	}
	return err.Error()
}

// safeFinding keeps findings inside the outcome record bounds and removes
// credential shapes or control characters a model could reflect back.
func safeFinding(field, message string) string {
	value := field + ": " + message
	value = credscan.Redact(value)
	value = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	clipped, _ := clipRunes(value, maxFindingChars)
	return clipped
}
