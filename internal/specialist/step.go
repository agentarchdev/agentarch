package specialist

import (
	"encoding/json"
	"fmt"
	"html"
	"strconv"
	"strings"
	"unicode/utf8"
)

// StepFromVerification turns one verify run's structured verification result
// into a bounded specialist step. Any malformed, missing, truncated or
// uncertain evidence fails closed.
func StepFromVerification(agent, runID, verificationResult string, raw json.RawMessage) Step {
	step := Step{
		Agent:  strings.TrimSpace(agent),
		RunID:  strings.TrimSpace(runID),
		Result: ResultFail,
	}
	result := strings.ToLower(strings.TrimSpace(verificationResult))
	var parsed struct {
		Rubric         string   `json:"rubric"`
		Review         string   `json:"review"`
		Truncated      bool     `json:"truncated"`
		CheckedAndFine []string `json:"checked_and_fine"`
		NotSure        []string `json:"not_sure"`
		Findings       []struct {
			File     string `json:"file"`
			Line     int    `json:"line"`
			Evidence string `json:"evidence"`
			Message  string `json:"message"`
		} `json:"findings"`
	}
	if len(raw) == 0 {
		step.Review = "verification result was missing"
		return step
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		step.Review = "verification result was invalid: " + clipRunes(err.Error(), 200)
		return step
	}
	if len(parsed.Findings) > MaxFindingsPerStep {
		step.Truncated = true
		parsed.Findings = parsed.Findings[:MaxFindingsPerStep]
	}
	step.Review = clipRunes(strings.TrimSpace(parsed.Review), MaxReviewRunes)
	step.CheckedAndFine = boundStrings(parsed.CheckedAndFine, MaxCheckedEntries, MaxCheckedEntry)
	step.NotSure = boundStrings(parsed.NotSure, MaxNotSureEntries, MaxNotSureEntry)
	if len(parsed.NotSure) > MaxNotSureEntries {
		step.Truncated = true
	}
	step.Truncated = step.Truncated || parsed.Truncated
	for _, finding := range parsed.Findings {
		step.Findings = append(step.Findings, Finding{
			File:     finding.File,
			Line:     finding.Line,
			Evidence: finding.Evidence,
			Message:  finding.Message,
		})
	}
	switch result {
	case ResultPass, ResultFail:
		step.Result = result
	default:
		step.Result = ResultFail
		if step.Review == "" {
			step.Review = "verification result was missing"
		}
		return step
	}
	if step.Result == ResultPass && len(step.CheckedAndFine) == 0 {
		step.Result = ResultFail
		step.Review = clipRunes("verification rubric is missing checked_and_fine", MaxReviewRunes)
	}
	return step
}

func boundStrings(values []string, maxEntries, maxRunes int) []string {
	out := make([]string, 0, min(len(values), maxEntries))
	for i, value := range values {
		if i >= maxEntries {
			break
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		out = append(out, clipRunes(value, maxRunes))
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func clipRunes(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit]) + "..."
}

// RenderComment builds the bounded human-readable rendering of a stored
// result for a card or pull-request comment. All untrusted text is escaped and
// clipped; callers append their own HTML comment marker.
func RenderComment(record Record) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Specialist workflow `%s` result: **%s**.\n\n",
		escapeText(record.Workflow, 120), escapeText(record.Status, 20))
	fmt.Fprintf(&b, "- Trigger: `%s` `%s`\n", escapeText(record.Trigger, 40), escapeText(record.TriggerKey, 160))
	if record.PullRequestNumber > 0 {
		fmt.Fprintf(&b, "- Pull request: `%s#%d` at `%s`\n",
			escapeText(record.Repository, 200), record.PullRequestNumber, escapeText(record.HeadSHA, 80))
	}
	for _, step := range record.Result.Steps {
		fmt.Fprintf(&b, "\n**%s** (`%s`): %s",
			escapeText(step.Agent, 120), escapeText(step.RunID, 120), escapeText(step.Result, 20))
		if step.Truncated {
			b.WriteString(" (truncated)")
		}
		b.WriteString("\n")
		if review := clipRunes(strings.TrimSpace(step.Review), 1200); review != "" {
			fmt.Fprintf(&b, "\n%s\n", escapeText(review, 1200))
		}
		for _, finding := range step.Findings {
			location := strings.TrimSpace(finding.File)
			if finding.Line > 0 {
				if location != "" {
					location += ":" + strconv.Itoa(finding.Line)
				} else {
					location = "line " + strconv.Itoa(finding.Line)
				}
			}
			message := clipRunes(strings.TrimSpace(finding.Message), MaxFindingMessage)
			if location != "" {
				fmt.Fprintf(&b, "- `%s`: %s\n", escapeText(location, MaxFindingFileRunes), escapeText(message, MaxFindingMessage))
			} else {
				fmt.Fprintf(&b, "- %s\n", escapeText(message, MaxFindingMessage))
			}
			if evidence := clipRunes(strings.TrimSpace(finding.Evidence), 300); evidence != "" {
				fmt.Fprintf(&b, "  - evidence: %s\n", escapeText(evidence, 300))
			}
		}
		if len(step.NotSure) > 0 {
			fmt.Fprintf(&b, "\nNot sure: %s\n", escapeText(strings.Join(step.NotSure, "; "), 600))
		}
		if len(step.CheckedAndFine) > 0 {
			fmt.Fprintf(&b, "\nChecked and fine: %s\n", escapeText(strings.Join(step.CheckedAndFine, "; "), 600))
		}
	}
	return clipRunes(b.String(), 6000)
}

// escapeText makes untrusted text single-line Markdown-safe: HTML entities
// neutralise comments and tags, and whitespace collapses.
func escapeText(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	if limit > 0 && utf8.RuneCountInString(value) > limit {
		value = clipRunes(value, limit)
	}
	return html.EscapeString(value)
}
