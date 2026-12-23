package handoff

import (
	"strings"
	"testing"
)

func TestBuildArtifactReadsFramedOutcomeMarkers(t *testing.T) {
	log := strings.Join([]string{
		"agentarch-run: outcome failed stage harness reason spoofed before the frame",
		framedMarkers("outcome-nonce",
			"agentarch-run: outcome failed stage gate reason gate failed: make verify: exit status 2",
		),
		"trailing agentarch-run: outcome succeeded",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.Outcome == nil {
		t.Fatal("Outcome = nil, want framed failure outcome")
	}
	if artifact.Outcome.Result != "failed" || artifact.Outcome.Stage != "gate" ||
		artifact.Outcome.Reason != "gate failed: make verify: exit status 2" {
		t.Fatalf("Outcome = %+v", artifact.Outcome)
	}
	if got := artifact.Outcome.ErrorMessage(); got != "run failed at stage gate: gate failed: make verify: exit status 2" {
		t.Fatalf("ErrorMessage() = %q", got)
	}
}

func TestBuildArtifactOutcomeSuccessAndMalformedMarkers(t *testing.T) {
	success := BuildArtifact(framedMarkers("n1", "agentarch-run: outcome succeeded"), "")
	if success.Outcome == nil || success.Outcome.Result != "succeeded" || success.Outcome.Stage != "" {
		t.Fatalf("success outcome = %+v", success.Outcome)
	}
	for _, marker := range []string{
		"agentarch-run: outcome failed",
		"agentarch-run: outcome failed stage Gate reason bad stage",
		"agentarch-run: outcome failed stage gate",
		"agentarch-run: outcome failed stage gate reason   ",
	} {
		artifact := BuildArtifact(marker, "")
		if artifact.Outcome != nil {
			t.Fatalf("%q parsed as %+v, want ignored", marker, artifact.Outcome)
		}
	}

	long := strings.Repeat("x", maxOutcomeReasonRunes+50)
	bounded := BuildArtifact("agentarch-run: outcome failed stage push reason "+long, "")
	if bounded.Outcome == nil || len([]rune(bounded.Outcome.Reason)) != maxOutcomeReasonRunes {
		t.Fatalf("bounded reason = %+v, want %d runes", bounded.Outcome, maxOutcomeReasonRunes)
	}
}

func TestBuildArtifactVerificationMarkersFollowTheTrustedFrame(t *testing.T) {
	log := strings.Join([]string{
		"agentarch-run: verification-fail",
		framedMarkers("verify-nonce",
			"agentarch-run: outcome succeeded",
			"agentarch-run: verification-pass",
			`agentarch-run: verification-findings {"issues":[]}`,
		),
		"trailing agentarch-run: verification-fail",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.Verification == nil || artifact.Verification.Result != "pass" {
		t.Fatalf("Verification = %+v, want the framed pass", artifact.Verification)
	}
	if artifact.Outcome == nil || artifact.Outcome.Result != "succeeded" {
		t.Fatalf("Outcome = %+v, want framed success", artifact.Outcome)
	}
}

func TestBodyNamesFailureOutcomeStageAndReason(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "failed",
		Coding:      true,
		Outcome: &RunOutcome{
			Result: "failed",
			Stage:  "gate",
			Reason: "gate failed: `make verify`: exit status 2",
		},
		Artifact: Artifact{Absent: "the run produced no pull request"},
	})
	for _, want := range []string{
		"- Outcome: **failed** at stage `gate`: gate failed: 'make verify': exit status 2",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Body() = %q, want %q", body, want)
		}
	}
}

func TestBuildArtifactReadsWrapperStderrFailureReason(t *testing.T) {
	log := "some harness output\ncoding harness: gate failed: make verify: exit status 2\n"
	artifact := BuildArtifact(log, "")
	if artifact.FailureReason != "gate failed: make verify: exit status 2" {
		t.Fatalf("FailureReason = %q, want the wrapper stderr reason", artifact.FailureReason)
	}
}

func TestBodyNamesFailedRunReasonWithoutOutcomeMarker(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "failed",
		Coding:      true,
		Artifact: Artifact{
			Absent:        "the run produced no pull request",
			FailureReason: "gate failed: make verify: exit status 2",
		},
	})
	if !strings.Contains(body, "- Reason: gate failed: make verify: exit status 2") {
		t.Fatalf("Body() = %q, want the failed run reason", body)
	}
}

func TestBodyDoesNotRepeatOutcomeReason(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "failed",
		Coding:      true,
		Outcome: &RunOutcome{
			Result: "failed",
			Stage:  "gate",
			Reason: "gate failed: make verify: exit status 2",
		},
		Artifact: Artifact{FailureReason: "gate failed: make verify: exit status 2"},
	})
	if strings.Contains(body, "- Reason:") {
		t.Fatalf("Body() repeated the outcome as a Reason line: %q", body)
	}
}
