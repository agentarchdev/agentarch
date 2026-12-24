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
	case result == "pass" && !verificationReviewPresent(artifact.Verification.Findings):
		return "verification model review is missing from findings"
	}
	return ""
}

func verificationReviewPresent(raw json.RawMessage) bool {
	var findings struct {
		Review string `json:"review"`
	}
	if err := json.Unmarshal(raw, &findings); err != nil {
		return false
	}
	return strings.TrimSpace(findings.Review) != ""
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
