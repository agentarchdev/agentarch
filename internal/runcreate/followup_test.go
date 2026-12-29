package runcreate

import (
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/runs"
)

func validFollowUpRequest() Request {
	return Request{
		WorkspaceID: "ws", ProjectID: "7", SpecID: "item", Agent: "coder",
		Branch: "agentarch/run-run-1", PRUpdate: true,
		PRFeedback: &runs.PRFeedback{
			Number: 1, Source: runs.FeedbackSourceCheckRun,
			Repository: "o/r", PullRequestNumber: 7,
			Branch: "agentarch/run-run-1", HeadSHA: strings.Repeat("a", 40),
			Text: "make verify failed",
		},
	}
}

func TestValidateFollowUpRequestAcceptsBoundedLinkedFeedback(t *testing.T) {
	if problem := validateFollowUpRequest(validFollowUpRequest()); problem != "" {
		t.Fatalf("valid follow-up refused: %s", problem)
	}
	specialist := validFollowUpRequest()
	specialist.PRFeedback.Source = runs.FeedbackSourceSpecialist
	specialist.PRFeedback.OriginalRunID = "run-1"
	if problem := validateFollowUpRequest(specialist); problem != "" {
		t.Fatalf("specialist follow-up refused: %s", problem)
	}
	if problem := validateFollowUpRequest(Request{}); problem != "" {
		t.Fatalf("ordinary request refused: %s", problem)
	}
}

func TestValidateFollowUpRequestRefusesUnsafeOrMismatchedFields(t *testing.T) {
	cases := map[string]func(*Request){
		"branch without followup": func(r *Request) { r.PRUpdate = false },
		"feedback without followup": func(r *Request) {
			r.PRUpdate = false
			r.Branch = ""
		},
		"followup without branch": func(r *Request) { r.Branch = "" },
		"bad branch":              func(r *Request) { r.Branch = "main" },
		"traversal branch":        func(r *Request) { r.Branch = "agentarch/run-a..b" },
		"missing feedback":        func(r *Request) { r.PRFeedback = nil },
		"bad source": func(r *Request) {
			r.PRFeedback.Source = "webhook_magic"
		},
		"branch mismatch": func(r *Request) {
			r.Branch = "agentarch/run-run-2"
		},
		"missing head": func(r *Request) { r.PRFeedback.HeadSHA = "" },
		"missing repo": func(r *Request) { r.PRFeedback.Repository = "" },
		"zero pr":      func(r *Request) { r.PRFeedback.PullRequestNumber = 0 },
		"huge text": func(r *Request) {
			r.PRFeedback.Text = strings.Repeat("x", runs.MaxPRFeedbackRunes+1)
		},
		"huge check name": func(r *Request) {
			r.PRFeedback.CheckName = strings.Repeat("x", runs.MaxPRFeedbackFieldRunes+1)
		},
		"reused repo field": func(r *Request) {
			r.PRFeedback.Repository = strings.Repeat("x", runs.MaxPRFeedbackFieldRunes+1)
		},
		"huge head": func(r *Request) {
			r.PRFeedback.HeadSHA = strings.Repeat("a", runs.MaxPRFeedbackFieldRunes+1)
		},
		"huge review state": func(r *Request) {
			r.PRFeedback.ReviewState = strings.Repeat("x", runs.MaxPRFeedbackFieldRunes+1)
		},
		"update number over cap": func(r *Request) { r.PRFeedback.Number = 4 },
		"zero update number":     func(r *Request) { r.PRFeedback.Number = 0 },
		"branch names another run": func(r *Request) {
			r.PRFeedback.OriginalRunID = "run-other"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := validFollowUpRequest()
			mutate(&req)
			if problem := validateFollowUpRequest(req); problem == "" {
				t.Fatalf("invalid follow-up accepted: %+v", req)
			}
		})
	}
}

func TestValidateFollowUpRequestAcceptsReworkSourceWithoutPRFixNumber(t *testing.T) {
	req := validFollowUpRequest()
	req.PRFeedback.Source = runs.FeedbackSourceRework
	req.PRFeedback.Number = 0
	req.PRFeedback.OriginalRunID = "run-1"
	if problem := validateFollowUpRequest(req); problem != "" {
		t.Fatalf("rework follow-up refused: %s", problem)
	}
}
