package workflow

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/handoff"
)

func verificationEvidenceIssue(targetCommit string, artifact handoff.Artifact, result string) string {
	switch {
	case !artifact.VerificationFramed:
		return "verification markers are not framed"
	case result == "":
		return "verification result is missing"
	case result != "pass" && result != "fail":
		return "verification result is invalid: " + clipVerificationIssue(result, 40)
	case strings.TrimSpace(artifact.HeadCommit) == "":
		return "verification head commit is missing from the runner log"
	case !strings.EqualFold(strings.TrimSpace(artifact.HeadCommit), strings.TrimSpace(targetCommit)):
		return fmt.Sprintf("verification checked commit %s does not match target commit %s",
			clipVerificationIssue(artifact.HeadCommit, 64), clipVerificationIssue(targetCommit, 64))
	}
	if result == "pass" || result == "fail" {
		if issue := verificationFindingsIssue(artifact.Verification.Findings, result); issue != "" {
			return issue
		}
	}
	return ""
}

const (
	verificationRubricVersion  = "v1"
	maxVerificationFindings    = 20
	maxVerificationChecked     = 20
	maxVerificationNotSure     = 20
	maxVerificationMessage     = 300
	maxVerificationFile        = 300
	maxVerificationEvidence    = 1000
	maxVerificationLine        = 1000000
	maxVerificationReviewRunes = 4000
)

func verificationFindingsIssue(raw json.RawMessage, result string) string {
	if len(raw) == 0 {
		if result == "pass" {
			return "verification model review is missing from findings"
		}
		return ""
	}
	var doc struct {
		Rubric   string `json:"rubric"`
		Review   string `json:"review"`
		Findings []struct {
			File     string `json:"file"`
			Line     int    `json:"line"`
			Evidence string `json:"evidence"`
			Message  string `json:"message"`
		} `json:"findings"`
		CheckedAndFine []string `json:"checked_and_fine"`
		NotSure        []string `json:"not_sure"`
		Truncated      bool     `json:"truncated"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "verification findings are invalid JSON"
	}
	if doc.Rubric != "" && doc.Rubric != verificationRubricVersion {
		return "verification findings rubric is unsupported"
	}
	if doc.Truncated {
		return "verification findings are truncated"
	}
	if len(doc.Findings) > maxVerificationFindings {
		return "verification findings exceed the issue bound"
	}
	for _, finding := range doc.Findings {
		if strings.TrimSpace(finding.Message) == "" ||
			len([]rune(finding.Message)) > maxVerificationMessage ||
			len([]rune(finding.File)) > maxVerificationFile ||
			len([]rune(finding.Evidence)) > maxVerificationEvidence ||
			finding.Line < 0 || finding.Line > maxVerificationLine {
			return "verification findings exceed field bounds"
		}
	}
	if len(doc.CheckedAndFine) > maxVerificationChecked || len(doc.NotSure) > maxVerificationNotSure {
		return "verification findings lists exceed bounds"
	}
	for _, entry := range append(append([]string(nil), doc.CheckedAndFine...), doc.NotSure...) {
		if len([]rune(entry)) > maxVerificationMessage {
			return "verification findings list entry exceeds bounds"
		}
	}
	if len([]rune(doc.Review)) > maxVerificationReviewRunes {
		return "verification review exceeds the bound"
	}
	if len(doc.NotSure) > 0 {
		return "verification reported uncertain findings: " + clipVerificationIssue(strings.Join(doc.NotSure, "; "), 200)
	}
	if result == "pass" {
		if strings.TrimSpace(doc.Review) == "" {
			return "verification model review is missing from findings"
		}
		if doc.Rubric == verificationRubricVersion && len(doc.CheckedAndFine) == 0 {
			return "verification findings rubric is missing checked_and_fine"
		}
	}
	return ""
}

func appendVerificationIssue(raw json.RawMessage, issue string) json.RawMessage {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		doc = map[string]any{}
	}
	issues := make([]any, 0, 1)
	if existing, ok := doc["issues"].([]any); ok {
		issues = append(issues, existing...)
	}
	issues = append(issues, issue)
	doc["issues"] = issues
	encoded, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return json.RawMessage(encoded)
}

func clipVerificationIssue(value string, max int) string {
	value = strings.Join(strings.Fields(strings.ReplaceAll(value, "\x00", " ")), " ")
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max]) + "…"
}
