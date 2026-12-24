package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestParseModelRubricStructuredAndLegacy(t *testing.T) {
	rubric, err := parseModelRubric(`{"review":"looks fine","findings":[{"file":"a.go","line":12,"evidence":"x := 1","message":"unused"}],"checked_and_fine":["tests"],"not_sure":[]}`)
	if err != nil {
		t.Fatalf("parseModelRubric: %v", err)
	}
	if !rubric.Structured || rubric.Review != "looks fine" || len(rubric.Findings) != 1 ||
		rubric.Findings[0].File != "a.go" || rubric.Findings[0].Line != 12 || len(rubric.CheckedAndFine) != 1 {
		t.Fatalf("rubric = %+v", rubric)
	}
	legacy, err := parseModelRubric("no issues found")
	if err != nil || legacy.Structured || legacy.Review != "no issues found" {
		t.Fatalf("legacy = %+v err=%v", legacy, err)
	}
	fenced, err := parseModelRubric("```json\n{\"review\":\"ok\",\"checked_and_fine\":[\"a\"]}\n```")
	if err != nil || !fenced.Structured || fenced.Review != "ok" {
		t.Fatalf("fenced = %+v err=%v", fenced, err)
	}
	for _, raw := range []string{
		"Here is the rubric:\n```JSON\n{\"review\":\"ok\",\"checked_and_fine\":[\"a\"]}\n```",
		"Here is the rubric: {\"review\":\"ok\",\"checked_and_fine\":[\"a\"]}",
	} {
		parsed, err := parseModelRubric(raw)
		if err != nil || !parsed.Structured || parsed.Review != "ok" || len(parsed.CheckedAndFine) != 1 {
			t.Fatalf("parseModelRubric(%q) = %+v err=%v, want parsed rubric", raw, parsed, err)
		}
	}
}

func TestParseModelRubricRejectsInvalidAndOversized(t *testing.T) {
	for _, raw := range []string{
		`{"review":""}`,
		`{"review":"ok","unknown":true}`,
		`{"review":"ok"} trailing`,
		`{"review":"ok","findings":[{"message":"bad","line":-1}]}`,
		`{"review":"ok","not_sure":["` + strings.Repeat("x", maxRubricMessage+1) + `"]}`,
	} {
		if _, err := parseModelRubric(raw); err == nil {
			t.Fatalf("parseModelRubric(%q) succeeded, want rejection", raw)
		}
	}
}

func TestRunStructuredRubricUncertainFailsVerification(t *testing.T) {
	bare, first, _ := testRepo(t)
	server, _ := reviewServer(t, http.StatusOK,
		`{"review":"not fully sure","findings":[],"checked_and_fine":["tests"],"not_sure":["race window unclear"]}`)
	cfg := verifyConfig(t, bare, first, server.URL, []string{"true"})
	cfg.HTTP = server.Client()
	cfg.Log = io.Discard
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Passed {
		t.Fatal("Run passed with an uncertain rubric")
	}
	if result.Findings.Rubric != rubricVersion || len(result.Findings.NotSure) != 1 ||
		len(result.Findings.CheckedAndFine) != 1 {
		t.Fatalf("findings = %+v, want rubric with uncertainty preserved", result.Findings)
	}
	if !strings.Contains(strings.Join(result.Findings.Issues, "; "), "verifier is not sure") {
		t.Fatalf("issues = %v, want uncertainty failure", result.Findings.Issues)
	}
}

func TestBoundFindingsBoundsCheckOutputWithoutFailingRubric(t *testing.T) {
	bound := BoundFindings(Findings{
		Rubric: rubricVersion,
		Checks: []CheckResult{{Command: "go vet ./...", Passed: true, Output: strings.Repeat("x", 400)}},
		Review: "clean", CheckedAndFine: []string{"checks"},
	})
	if bound.Truncated {
		t.Fatal("long check output marked the model rubric truncated")
	}
	if len(bound.Checks[0].Output) > 240 {
		t.Fatalf("check output length = %d, want bounded", len(bound.Checks[0].Output))
	}
}

func TestBoundFindingsMarksTruncatedAndBoundsFields(t *testing.T) {
	bound := BoundFindings(Findings{
		Rubric: rubricVersion,
		Review: strings.Repeat("r", maxReviewBytes+100),
		Findings: []IssueFinding{{
			File: strings.Repeat("f", maxRubricFile+10), Evidence: strings.Repeat("e", maxRubricEvidence+10),
			Message: strings.Repeat("m", maxRubricMessage+10),
		}},
		CheckedAndFine: []string{strings.Repeat("c", maxRubricMessage+10)},
		NotSure:        []string{strings.Repeat("u", maxRubricMessage+10)},
	})
	if !bound.Truncated {
		t.Fatal("BoundFindings did not mark Truncated")
	}
	if len(bound.Review) > maxReviewBytes || len(bound.Findings[0].Message) > maxRubricMessage ||
		len(bound.Findings[0].Evidence) > maxRubricEvidence || len(bound.CheckedAndFine[0]) > maxRubricMessage {
		t.Fatalf("bound findings still exceed bounds: %+v", bound)
	}
}
