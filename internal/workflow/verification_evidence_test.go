package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/handoff"
)

func TestVerificationEvidenceRequiresFramedMarkersAndValidatesRubric(t *testing.T) {
	const commit = "abcdef0123456789abcdef0123456789abcdef01"
	legacy := `{"issues":[],"review":"looks correct"}`
	findings := func(raw string) json.RawMessage { return json.RawMessage(raw) }
	framed := func(result, raw string) handoff.Artifact {
		log := strings.Join([]string{
			"agentarch-run: markers-begin n",
			"agentarch-run: verification-" + result,
			"agentarch-run: verification-findings " + raw,
			"agentarch-run: head-commit " + commit,
			"agentarch-run: markers-end n",
		}, "\n")
		return handoff.BuildArtifact(log, "")
	}
	unframedLog := "agentarch-run: verification-pass\nagentarch-run: verification-findings " + legacy +
		"\nagentarch-run: head-commit " + commit + "\n"
	unframed := handoff.BuildArtifact(unframedLog, "")
	if unframed.Verification == nil || unframed.VerificationFramed {
		t.Fatalf("unframed artifact = %+v, want parsed but not framed", unframed.Verification)
	}
	if issue := verificationEvidenceIssue(commit, unframed, "pass"); !strings.Contains(issue, "not framed") {
		t.Fatalf("unframed issue = %q, want not framed", issue)
	}
	valid := framed("pass", `{"rubric":"v1","review":"ok","findings":[],"checked_and_fine":["tests"],"not_sure":[]}`)
	if issue := verificationEvidenceIssue(commit, valid, "pass"); issue != "" {
		t.Fatalf("valid rubric issue = %q", issue)
	}
	legacyFramed := framed("pass", legacy)
	if issue := verificationEvidenceIssue(commit, legacyFramed, "pass"); issue != "" {
		t.Fatalf("framed legacy issue = %q", issue)
	}
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"truncated", `{"rubric":"v1","review":"ok","checked_and_fine":["x"],"truncated":true}`, "truncated"},
		{"not sure", `{"rubric":"v1","review":"ok","checked_and_fine":["x"],"not_sure":["maybe"]}`, "uncertain"},
		{"missing rubric list", `{"rubric":"v1","review":"ok"}`, "checked_and_fine"},
		{"unsupported rubric", `{"rubric":"v9","review":"ok"}`, "unsupported"},
		{"invalid json", `not json`, "invalid JSON"},
		{"oversized finding", `{"rubric":"v1","review":"ok","checked_and_fine":["x"],"findings":[{"message":"bad","evidence":"` + strings.Repeat("x", 1001) + `"}]}`, "field bounds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artifact := handoff.Artifact{
				VerificationFramed: true,
				HeadCommit:         commit,
				Verification:       &handoff.Verification{Result: "pass", Findings: findings(tc.raw)},
			}
			if issue := verificationEvidenceIssue(commit, artifact, "pass"); !strings.Contains(issue, tc.want) {
				t.Fatalf("issue = %q, want %q", issue, tc.want)
			}
		})
	}
}
