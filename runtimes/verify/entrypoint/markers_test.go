package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestWriteMarkersFramesOutcomeAndVerificationMarkers(t *testing.T) {
	var passed bytes.Buffer
	WriteMarkers(&passed, Result{Passed: true, HeadCommit: "abcdef0123456789abcdef0123456789abcdef01"})
	lines := strings.Split(strings.TrimSuffix(passed.String(), "\n"), "\n")
	if len(lines) < 4 {
		t.Fatalf("markers = %q, want a framed block", passed.String())
	}
	nonce, ok := strings.CutPrefix(lines[0], MarkerBeginPrefix)
	if !ok || len(nonce) != 32 {
		t.Fatalf("begin line = %q, want a 32-char nonce", lines[0])
	}
	if lines[len(lines)-1] != MarkerEndPrefix+nonce {
		t.Fatalf("end line = %q, want matching nonce %q", lines[len(lines)-1], nonce)
	}
	body := passed.String()
	for _, want := range []string{
		OutcomePrefix + "succeeded",
		VerificationPassPrefix,
		VerificationFindingsPrefix,
		HeadCommitPrefix + "abcdef0123456789abcdef0123456789abcdef01",
		ResultPrefix + "verification passed",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("markers missing %q:\n%s", want, body)
		}
	}

	var failed bytes.Buffer
	WriteMarkers(&failed, Result{Passed: false, HeadCommit: "abcdef0123456789abcdef0123456789abcdef01",
		Findings: Findings{Issues: []string{`check "go test ./..." failed`}}})
	failText := failed.String()
	for _, want := range []string{
		OutcomePrefix + `failed stage verify reason verification failed: check "go test ./..." failed`,
		VerificationFailPrefix,
		MarkerEndPrefix,
	} {
		if !strings.Contains(failText, want) {
			t.Fatalf("failed markers missing %q:\n%s", want, failText)
		}
	}
}

func TestWriteFailureMarkersFramesSetupFailure(t *testing.T) {
	var out bytes.Buffer
	writeFailureMarkers(&out, StageSetup, boundOutcomeReason("git checkout failed\nwith detail"))
	text := out.String()
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("failure markers = %q, want framed block", text)
	}
	nonce, _ := strings.CutPrefix(lines[0], MarkerBeginPrefix)
	if nonce == "" || lines[2] != MarkerEndPrefix+nonce {
		t.Fatalf("failure frame = %q", text)
	}
	if lines[1] != OutcomePrefix+"failed stage setup reason git checkout failed with detail" {
		t.Fatalf("outcome line = %q", lines[1])
	}
}

func TestBoundOutcomeReasonBoundsLongMessages(t *testing.T) {
	reason := boundOutcomeReason(strings.Repeat("x", maxOutcomeReasonRunes+10))
	if len([]rune(reason)) != maxOutcomeReasonRunes || !strings.HasSuffix(reason, "...") {
		t.Fatalf("reason = %q (%d runes)", reason, len([]rune(reason)))
	}
}
