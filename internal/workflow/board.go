package workflow

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/lesson"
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
	// TargetPullRequest is the pull request a verify run checked. Required
	// checks are evaluated against it when set.
	TargetPullRequest *handoff.PullRequest `json:"target_pull_request,omitempty"`
	// Repository is the run's platform-resolved repository, used to look up
	// required check statuses when the PR URL does not name one.
	Repository string `json:"repository,omitempty"`
	// RequiredChecks are the workspace's declared GitHub check names pinned at
	// create; the handoff reports readiness for them.
	RequiredChecks []string `json:"required_checks,omitempty"`
	// Coding marks a run that implements a card and may open a pull request.
	Coding bool `json:"coding,omitempty"`
	// Outcome is the wrapper's structured failure marker, parsed before the
	// handoff, so the card comment names the stage and bounded reason.
	Outcome *handoff.RunOutcome `json:"outcome,omitempty"`
	// Verification carries a verify run's parsed result and identity.
	Verification  *handoff.Verification `json:"verification,omitempty"`
	VerifierAgent string                `json:"verifier_agent,omitempty"`
	VerifierModel string                `json:"verifier_model,omitempty"`
	VerifierImage string                `json:"verifier_image,omitempty"`
	TargetRunID   string                `json:"target_run_id,omitempty"`
	TargetCommit  string                `json:"target_commit,omitempty"`
	// StartedColumn is the card column the run started in, which is the stage
	// the run served. Empty for a run that serves no card stage: a public create
	// and a child run. Such a run still carries HumanColumns and leaves a card
	// sitting at a human stage alone; in any other column it moves the card it
	// was given.
	StartedColumn string `json:"started_column,omitempty"`
	// HumanColumns are the squad's human stage columns pinned at create. The
	// handoff never moves a card out of one, whether the run started it or not.
	HumanColumns []string `json:"human_columns,omitempty"`
	// Lessons are the traceability refs the run cited, copied so the card
	// comment and the API read agree.
	Lessons []lesson.LessonRef `json:"lessons,omitempty"`
	// CardKey, ClaimID and FencingToken fence the handoff's board mutations.
	CardKey      string `json:"card_key,omitempty"`
	ClaimID      string `json:"claim_id,omitempty"`
	FencingToken int64  `json:"fencing_token,omitempty"`
	// OccurredAt is the workflow's deterministic terminal time for the ledger
	// entry, so a retried handoff keeps the same digest.
	OccurredAt time.Time `json:"occurred_at,omitempty"`
}

// HandoffOutcome is what the activity reports back, for the workflow log and
// for tests.
type HandoffOutcome struct {
	Column    string `json:"column"`
	Moved     bool   `json:"moved"`
	Commented bool   `json:"commented"`
	// Kept reports that the run left the card where it found it: a person moved
	// it away from the run's started column, or it sits at a human stage column
	// the handoff never moves a card out of. KeptAtHuman says which, and Found
	// is the column it found.
	Kept        bool   `json:"kept,omitempty"`
	KeptAtHuman bool   `json:"kept_at_human,omitempty"`
	Found       string `json:"found,omitempty"`
}

// handoffRequest builds the activity input from the workflow input and the run
// the workflow ended with. The pull request is copied from the run record, so
// the comment and the API read agree.
func handoffRequest(in Input, run runs.Run, outcome *handoff.RunOutcome) HandoffRequest {
	req := HandoffRequest{
		WorkspaceID:  in.WorkspaceID,
		Status:       string(run.Status),
		RunID:        in.RunID,
		BudgetUSD:    in.BudgetUSD,
		Coding:       in.Definition.Coding(),
		Outcome:      outcome,
		CardKey:      in.CardKey,
		ClaimID:      in.ClaimID,
		FencingToken: in.FencingToken,
		OccurredAt:   happenedAt(run),
	}
	if run.PullRequest != nil {
		req.PullRequest = &handoff.PullRequest{
			URL:        run.PullRequest.URL,
			Number:     run.PullRequest.Number,
			Branch:     run.PullRequest.Branch,
			BaseCommit: run.PullRequest.BaseCommit,
			HeadCommit: run.PullRequest.HeadCommit,
		}
	}
	if in.TargetPullRequest != nil {
		req.TargetPullRequest = &handoff.PullRequest{
			URL:        in.TargetPullRequest.URL,
			Number:     in.TargetPullRequest.Number,
			Branch:     in.TargetPullRequest.Branch,
			BaseCommit: in.TargetPullRequest.BaseCommit,
			HeadCommit: in.TargetPullRequest.HeadCommit,
		}
	}
	req.Repository = in.Repository
	req.RequiredChecks = append([]string(nil), in.RequiredChecks...)
	if in.ExternalRef != nil {
		req.Provider = in.ExternalRef.Provider
		req.Board = in.ExternalRef.Board
		req.Item = in.ExternalRef.Item
	}
	if run.Verification != nil {
		req.Verification = &handoff.Verification{
			Result:   run.Verification.Result,
			Findings: run.Verification.Findings,
		}
	}
	if in.Definition.Verify() {
		req.VerifierAgent = in.Agent
		req.VerifierModel = in.Model
		req.VerifierImage = in.Definition.Image
		req.TargetRunID = in.TargetRunID
		req.TargetCommit = in.TargetCommit
		if req.TargetCommit == "" && in.TargetPullRequest != nil {
			req.TargetCommit = in.TargetPullRequest.HeadCommit
		}
	}
	// Only a run the card started for its own stage owns that column. A child
	// run serves a task under a card, and the column it names is the parent
	// card's stage, not a column the child card is in, so it carries no start
	// column: the handoff moves the card it was given, which is the child's own.
	//
	// A run never starts in a human stage, because a human stage parks the card
	// instead of starting work. That alone would not keep the platform's own
	// move out of a gate column, since a public create and a child run carry no
	// started column; the human columns pinned at create close that: the handoff
	// leaves any card sitting in one exactly where it is, whoever the run is.
	if strings.TrimSpace(in.Parent) == "" {
		req.StartedColumn = strings.TrimSpace(in.Stage)
	}
	// Every run carries the workspace's human columns, whatever created it.
	// They are copied for the length of the slice so the request's slice cannot
	// alias workflow state.
	if len(in.HumanColumns) > 0 {
		req.HumanColumns = append([]string(nil), in.HumanColumns...)
	}
	refs := run.Lessons
	if len(refs) == 0 {
		refs = in.LessonRefs
	}
	if len(refs) == 0 {
		refs = lessonRefs(in.Lessons)
	}
	if len(refs) > 0 {
		req.Lessons = append([]lesson.LessonRef(nil), refs...)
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
		WorkspaceID:       r.WorkspaceID,
		Provider:          r.Provider,
		Ref:               board.ItemRef{Board: r.Board, Item: r.Item},
		Status:            r.Status,
		RunID:             r.RunID,
		BudgetUSD:         r.BudgetUSD,
		Coding:            r.Coding,
		Outcome:           r.Outcome,
		PullRequest:       r.PullRequest,
		TargetPullRequest: r.TargetPullRequest,
		Repository:        r.Repository,
		RequiredChecks:    append([]string(nil), r.RequiredChecks...),
		Verification:      r.Verification,
		VerifierAgent:     r.VerifierAgent,
		VerifierModel:     r.VerifierModel,
		VerifierImage:     r.VerifierImage,
		TargetRunID:       r.TargetRunID,
		TargetCommit:      r.TargetCommit,
		StartedColumn:     r.StartedColumn,
		HumanColumns:      r.HumanColumns,
		Lessons:           append([]lesson.LessonRef(nil), r.Lessons...),
		CardKey:           r.CardKey,
		ClaimID:           r.ClaimID,
		FencingToken:      r.FencingToken,
		OccurredAt:        r.OccurredAt,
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

// happenedAt is the run's deterministic terminal timestamp for ledger writes.
func happenedAt(run runs.Run) time.Time {
	if !run.UpdatedAt.IsZero() {
		return run.UpdatedAt
	}
	return run.CreatedAt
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
