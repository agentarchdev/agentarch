package workflow

import (
	"context"
	"errors"
	"strings"

	"go.temporal.io/sdk/temporal"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// HandoffRunner lands a finished run on its card. The control plane supplies
// the real implementation; the workflow tests supply a fake.
type HandoffRunner interface {
	Handoff(ctx context.Context, req handoff.Request) (handoff.Outcome, error)
}

// HandoffRequest is the workflow's serializable view of one handoff. Workflow
// history only holds plain values, so the activity input cannot carry the
// handoff package's request type.
type HandoffRequest struct {
	WorkspaceID string  `json:"workspace_id"`
	Provider    string  `json:"provider"`
	Board       string  `json:"board"`
	Item        string  `json:"item"`
	Status      string  `json:"status"`
	RunID       string  `json:"run_id"`
	BudgetUSD   float64 `json:"budget_usd"`
	// ProjectNumber, SuccessColumn and FailureColumn are the mapping pinned at
	// create. Empty ProjectNumber selects the one-release ConfigMap fallback.
	ProjectNumber string `json:"project_number,omitempty"`
	SuccessColumn string `json:"success_column,omitempty"`
	FailureColumn string `json:"failure_column,omitempty"`
	// PullRequest is the draft pull request a coding run opened. It was read
	// from the wrapper's marker before the handoff.
	PullRequest *handoff.PullRequest `json:"pull_request,omitempty"`
	// Coding marks a run that implements a card and may open a pull request.
	Coding bool `json:"coding,omitempty"`
}

// HandoffOutcome is what the activity reports back, for the workflow log and
// for tests.
type HandoffOutcome struct {
	Column    string `json:"column"`
	Moved     bool   `json:"moved"`
	Commented bool   `json:"commented"`
}

// handoffRequest builds the activity input from the workflow input and the run
// the workflow ended with. The pull request is copied from the run record, so
// the comment and the API read agree.
func handoffRequest(in Input, run runs.Run) HandoffRequest {
	req := HandoffRequest{
		WorkspaceID: in.WorkspaceID,
		Status:      string(run.Status),
		RunID:       in.RunID,
		BudgetUSD:   in.BudgetUSD,
		Coding:      in.Definition.Coding(),
	}
	if run.PullRequest != nil {
		req.PullRequest = &handoff.PullRequest{
			URL:        run.PullRequest.URL,
			Number:     run.PullRequest.Number,
			Branch:     run.PullRequest.Branch,
			BaseCommit: run.PullRequest.BaseCommit,
		}
	}
	if in.ExternalRef != nil {
		req.Provider = in.ExternalRef.Provider
		req.Board = in.ExternalRef.Board
		req.Item = in.ExternalRef.Item
	}
	if in.Board != nil {
		req.ProjectNumber = in.Board.ProjectNumber
		req.SuccessColumn = in.Board.SuccessColumn
		req.FailureColumn = in.Board.FailureColumn
	}
	return req
}

// toHandoff translates the activity input into the handoff package's request.
func (r HandoffRequest) toHandoff() handoff.Request {
	req := handoff.Request{
		WorkspaceID: r.WorkspaceID,
		Provider:    r.Provider,
		Ref:         board.ItemRef{Board: r.Board, Item: r.Item},
		Status:      r.Status,
		RunID:       r.RunID,
		BudgetUSD:   r.BudgetUSD,
		Coding:      r.Coding,
		PullRequest: r.PullRequest,
	}
	// A run created before board settings were pinned has an empty project
	// number and uses the deprecated ConfigMap fallback.
	if r.ProjectNumber != "" {
		req.Mapping = &handoff.Mapping{
			ProjectNumber: r.ProjectNumber,
			SuccessColumn: r.SuccessColumn,
			FailureColumn: r.FailureColumn,
		}
	}
	return req
}

// appendError adds an observation to a run's error without discarding an
// earlier reason. A run that exhausted its budget and then failed to reach the
// board shows both.
func appendError(existing *string, addition string) *string {
	addition = strings.TrimSpace(addition)
	if addition == "" {
		return existing
	}
	if existing == nil || strings.TrimSpace(*existing) == "" {
		return &addition
	}
	combined := strings.TrimSpace(*existing) + "; " + addition
	return &combined
}

// handoffReason returns the reason a run's error should show. Temporal wraps an
// activity failure with its type and retryability, which says nothing to the
// person reading the run; the application error's message does. A plain error,
// such as the one a test fake returns, is used as it is.
func handoffReason(err error) string {
	var applicationErr *temporal.ApplicationError
	if errors.As(err, &applicationErr) {
		return applicationErr.Message()
	}
	return err.Error()
}
