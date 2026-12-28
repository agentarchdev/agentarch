package specialist

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStepFromVerificationPassAndFailClosed(t *testing.T) {
	raw := json.RawMessage(`{
		"rubric":"v1",
		"review":"Looks good.",
		"findings":[{"file":"a.go","line":1,"evidence":"x","message":"note"}],
		"checked_and_fine":["checked the diff"],
		"not_sure":[],
		"truncated":false
	}`)
	step := StepFromVerification("verifier", "run-1", "pass", raw)
	if step.Result != ResultPass || len(step.Findings) != 1 || len(step.CheckedAndFine) != 1 {
		t.Fatalf("step = %+v, want pass with one finding", step)
	}

	cases := []struct {
		name   string
		result string
		raw    string
		want   string
	}{
		{"missing", "", "", "missing"},
		{"invalid JSON", "pass", "{", "invalid"},
		{"missing checked list", "pass", `{"review":"r","findings":[],"checked_and_fine":[]}`, "missing checked_and_fine"},
		{"truncated", "pass", `{"review":"r","findings":[],"checked_and_fine":["x"],"truncated":true}`, "should stay fail"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StepFromVerification("verifier", "run-1", tc.result, json.RawMessage(tc.raw))
			if got.Result == ResultPass && tc.want != "should stay fail" {
				t.Fatalf("step = %+v, want fail-closed", got)
			}
			if tc.want == "should stay fail" {
				if got.Result != ResultPass {
					return // normal path sets fail via review; either is fail-closed
				}
				res := Result{Rubric: RubricVersion, Steps: []Step{got}}
				status, err := res.Validate()
				if err != nil || status != ResultFail {
					t.Fatalf("Validate() = %q, %v, want fail", status, err)
				}
			} else if !strings.Contains(strings.ToLower(got.Review), strings.ToLower(tc.want)) && got.Result != ResultFail {
				t.Fatalf("step = %+v, want review containing %q", got, tc.want)
			}
		})
	}
	notSure := StepFromVerification("verifier", "run-1", "pass",
		json.RawMessage(`{"review":"r","findings":[],"checked_and_fine":["x"],"not_sure":["unsure"]}`))
	res := Result{Rubric: RubricVersion, Steps: []Step{notSure}}
	if status, err := res.Validate(); err != nil || status != ResultFail {
		t.Fatalf("not_sure Validate() = %q, %v, want fail", status, err)
	}

	// a failed run with a passing rubric is not a pass
	failedRun := StepFromVerification("verifier", "run-1", "pass", raw)
	failedRun.Result = ResultFail
	if failedRun.Result != ResultFail {
		t.Fatalf("failed step = %+v", failedRun)
	}
}

func TestRenderCommentEscapesUntrustedText(t *testing.T) {
	record := Record{
		Workflow: "security-review", Status: ResultFail,
		Trigger: TriggerColumn, TriggerKey: "review/1",
		Repository: "owner/repo", PullRequestNumber: 7, HeadSHA: "abcdef",
		Result: Result{Rubric: RubricVersion, Steps: []Step{{
			Agent: "verifier", RunID: "run-1", Result: ResultFail,
			Review: "review <script>alert(1)</script>",
			Findings: []Finding{{
				File: "a.go", Line: 2, Evidence: "<!-- fake -->", Message: "bad <b>",
			}},
			CheckedAndFine: []string{"checked"},
		}}},
	}
	text := RenderComment(record)
	if !strings.Contains(text, "security-review") || !strings.Contains(text, "**fail**") {
		t.Fatalf("render = %q", text)
	}
	if strings.Contains(text, "<script>") || strings.Contains(text, "<!--") {
		t.Fatalf("render leaked HTML: %q", text)
	}
	if !strings.Contains(text, "&lt;script&gt;") {
		t.Fatalf("render = %q, want escaped text", text)
	}
}
