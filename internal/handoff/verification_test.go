package handoff

import (
	"strings"
	"testing"
)

func TestBuildArtifactReadsVerificationMarkersAndBoundsFindings(t *testing.T) {
	log := strings.Join([]string{
		"working",
		"agentarch-run: verification-pass",
		`agentarch-run: verification-findings {"issues":[],"review":"ok"}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.Verification == nil || artifact.Verification.Result != "pass" || artifact.VerificationFramed {
		t.Fatalf("verification = %+v framed=%v, want legacy unframed pass", artifact.Verification, artifact.VerificationFramed)
	}
	framed := BuildArtifact(framedMarkers("verify-nonce",
		verificationPassPrefix,
		`agentarch-run: verification-findings {"issues":[],"review":"ok"}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
	), "")
	if framed.Verification == nil || framed.Verification.Result != "pass" || !framed.VerificationFramed {
		t.Fatalf("framed verification = %+v framed=%v, want framed pass", framed.Verification, framed.VerificationFramed)
	}
	if string(artifact.Verification.Findings) != `{"issues":[],"review":"ok"}` {
		t.Fatalf("findings = %s", artifact.Verification.Findings)
	}
	if artifact.HeadCommit != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("head commit = %q", artifact.HeadCommit)
	}

	failLog := "agentarch-run: verification-fail\nagentarch-run: verification-findings {\"issues\":[\"broken\"]}\n"
	failed := BuildArtifact(failLog, "")
	if failed.Verification == nil || failed.Verification.Result != "fail" {
		t.Fatalf("failed verification = %+v", failed.Verification)
	}

	// Invalid or oversized findings are dropped, not passed through as text.
	invalid := BuildArtifact("agentarch-run: verification-pass\nagentarch-run: verification-findings not-json\n", "")
	if invalid.Verification == nil || invalid.Verification.Result != "pass" || len(invalid.Verification.Findings) != 0 {
		t.Fatalf("invalid findings = %+v, want pass with empty findings", invalid.Verification)
	}
	huge := strings.Repeat("x", maxVerificationFindings+10)
	oversized := BuildArtifact("agentarch-run: verification-fail\nagentarch-run: verification-findings \""+huge+"\"\n", "")
	if oversized.Verification == nil || oversized.Verification.Result != "fail" || len(oversized.Verification.Findings) != 0 {
		t.Fatalf("oversized findings len = %d, want dropped", len(oversized.Verification.Findings))
	}
}

func TestBodyNamesVerificationIdentityTargetAndFindings(t *testing.T) {
	body := Body(Request{
		RunID:       "verify-run-1",
		WorkspaceID: "ws-1",
		Status:      "failed",
		Verification: &Verification{
			Result:   "fail",
			Findings: []byte(`{"issues":["a ` + "`tick`" + ` issue"]}`),
		},
		VerifierAgent: "verifier",
		VerifierModel: "verify-model",
		TargetRunID:   "target-run-1",
		TargetCommit:  "abcdef0123456789abcdef0123456789abcdef01",
	})
	for _, want := range []string{
		"- Verification: **fail** by verifier / verify-model on target commit `abcdef0123456789abcdef0123456789abcdef01` (target run `target-run-1`)",
		"- Findings: `",
		"a 'tick' issue",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Body() = %q, want %q", body, want)
		}
	}
	if strings.Contains(body, "`tick`") {
		t.Fatalf("Body() = %q, findings must not break the code span", body)
	}
}

func TestBodyVerificationWithoutFindingsOrIdentity(t *testing.T) {
	body := Body(Request{
		RunID: "verify-run-1", WorkspaceID: "ws-1", Status: "succeeded",
		Verification: &Verification{Result: "pass"},
	})
	if !strings.Contains(body, "- Verification: **pass**\n") {
		t.Fatalf("Body() = %q, want the simple verification line", body)
	}
	if strings.Contains(body, "Findings:") || strings.Contains(body, " by ") {
		t.Fatalf("Body() = %q, want no findings or identity when absent", body)
	}
}
