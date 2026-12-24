package cardworkflow

import (
	"fmt"
	"strings"

	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/runs"
)

// failureColumnForCard picks the failure column a card-level failure lands on:
// the current stage's effective failure column when it has one, otherwise the
// workspace failure column pinned at create.
func failureColumnForCard(in Input, state CardState) string {
	if target, ok := failureColumn(in, state.Stage); ok && strings.TrimSpace(target) != "" {
		return strings.TrimSpace(target)
	}
	return strings.TrimSpace(in.FailureColumn)
}

// handlePRMerged fails a card whose linked pull request was merged. The
// webhook proves the pull request identity; ResolvePRFeedback still validates
// the card-owned link so a foreign or unlinked pull request cannot fail the
// card.
func handlePRMerged(ctx workflow.Context, state *CardState, in Input, event CardEvent) error {
	feedback := event.PRFeedback
	if feedback == nil {
		return nil
	}
	if state.Failure != nil {
		return nil
	}
	repo := strings.TrimSpace(feedback.Repository)
	number := feedback.PullRequestNumber
	head := strings.TrimSpace(feedback.HeadSHA)
	branch := strings.TrimSpace(feedback.Branch)
	if repo == "" || number <= 0 || head == "" || !runs.ValidRunBranch(branch) {
		return nil
	}
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	claimID, token := claimFence(state)
	var resolved ResolvePRFeedbackResult
	if err := workflow.ExecuteActivity(actx, (*Activities).ResolvePRFeedback, ResolvePRFeedbackRequest{
		Card:          in.Card,
		ClaimID:       claimID,
		FencingToken:  token,
		Workspace:     in.Card.Workspace,
		Repository:    repo,
		Number:        number,
		HeadSHA:       head,
		Branch:        branch,
		OriginalRunID: strings.TrimSpace(feedback.OriginalRunID),
	}).Get(actx, &resolved); err != nil {
		return err
	}
	switch resolved.Status {
	case PRStatusForeignCard, PRStatusUnlinked, PRStatusBranchMismatch, PRStatusHeadRepoMismatch:
		return nil
	case PRStatusMerged:
	default:
		return nil
	}
	url := strings.TrimSpace(resolved.URL)
	if url == "" {
		url = fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
	}
	return failCardForMergedPR(ctx, state, in, event, url, number, repo)
}

// failCardForMergedPR applies the terminal failure for a merged pull request:
// one marked card comment with the exact reason and a move to the failure
// column when one is configured. The card starts no new run.
func failCardForMergedPR(
	ctx workflow.Context, state *CardState, in Input, event CardEvent, pullURL string, number int, repo string,
) error {
	repo = strings.ToLower(strings.TrimSpace(repo))
	prKey := fmt.Sprintf("%s#%d", repo, number)
	marker := "pr-merged:" + prKey
	if state.Failure != nil && state.Failure.Marker == marker {
		return nil
	}
	column := failureColumnForCard(in, *state)
	claimID, token := claimFence(state)
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	var ignored any
	if err := workflow.ExecuteActivity(actx, (*Activities).FailCard, FailCardRequest{
		Card:           in.Card,
		Column:         column,
		Reason:         "PR was merged",
		Marker:         marker,
		PullRequestURL: strings.TrimSpace(pullURL),
		ClaimID:        claimID,
		FencingToken:   token,
	}).Get(actx, &ignored); err != nil {
		return err
	}
	at := workflow.Now(ctx)
	p := eventPrincipal(state, in, event)
	sourceRunID := ""
	if event.PRFeedback != nil {
		sourceRunID = strings.TrimSpace(event.PRFeedback.OriginalRunID)
	}
	decision := RecordDecisionRequest{
		ID:                "card-failed:" + marker,
		Kind:              "card_failed",
		OccurredAt:        at,
		Card:              in.Card,
		RunID:             sourceRunID,
		PullRequestRepo:   strings.TrimSpace(repo),
		PullRequestNumber: int64(number),
		PullRequestURL:    strings.TrimSpace(pullURL),
		Outcome:           map[string]any{"reason": "PR was merged", "column": column, "pull_request": prKey},
		Why:               "PR was merged",
		SourceDeliveryID:  event.DeliveryID,
	}
	applyPrincipal(&decision, p)
	if err := recordCardDecision(ctx, state, in, decision); err != nil {
		return err
	}
	state.Failure = &CardFailure{
		Reason:         "PR was merged",
		Column:         column,
		PullRequestKey: prKey,
		PullRequestURL: strings.TrimSpace(pullURL),
		Marker:         marker,
		OccurredAt:     at,
	}
	if column != "" {
		state.Stage = column
	}
	state.Gate = nil
	return nil
}
