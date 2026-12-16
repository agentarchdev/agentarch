package cardworkflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"go.temporal.io/sdk/workflow"
)

// RunMetaReader reads one run's durable non-secret metadata.
type RunMetaReader interface {
	Get(ctx context.Context, runID string) (runmeta.Record, error)
}

// PRState is the bounded pull-request state a feedback activity reads.
type PRState struct {
	State   string
	Merged  bool
	HeadSHA string
	HeadRef string
	URL     string
}

// PRReader resolves a linked pull request's open state and current head. The
// activity, not the webhook request, uses the read-only GitHub client.
type PRReader interface {
	PullRequestState(ctx context.Context, workspace, repository string, number int) (PRState, error)
}

// PRCommenter writes one marked pull-request comment. It confirms the marker
// after posting so a retried activity posts it once.
type PRCommenter interface {
	Comment(ctx context.Context, workspace, repository string, number int, body, marker string) error
}

// ResolvePRFeedbackRequest asks for a linked PR's current state and the
// implementation facts needed for a follow-up run.
type ResolvePRFeedbackRequest struct {
	Card          CardRef
	ClaimID       string
	FencingToken  int64
	Workspace     string
	Repository    string
	Number        int
	HeadSHA       string
	Branch        string
	OriginalRunID string
}

// ResolvePRFeedbackResult reports whether the PR is open and current and what
// implementation identity a follow-up should reuse.
type ResolvePRFeedbackResult struct {
	Status  string
	HeadSHA string
	HeadRef string
	URL     string
	RunID   string
	Agent   string
	Role    string
	Stage   string
	Reason  string
}

const (
	PRStatusOpen        = "open"
	PRStatusClosed      = "closed"
	PRStatusMerged      = "merged"
	PRStatusStale       = "stale_head"
	PRStatusForeignCard = "foreign_card"
	PRStatusUnavailable = "unavailable"
)

// ResolvePRFeedback reads the PR link, the PR's open state and current head,
// and the linked run's implementation identity. A PR linked to another card is
// refused rather than updated.
func (a *Activities) ResolvePRFeedback(ctx context.Context, req ResolvePRFeedbackRequest) (ResolvePRFeedbackResult, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return ResolvePRFeedbackResult{}, err
	}
	runID := strings.TrimSpace(req.OriginalRunID)
	if lookup, ok := a.Claims.(cardclaim.PullRequestLookup); ok {
		record, found, err := lookup.LookupPullRequest(ctx, req.Repository, int64(req.Number))
		if err != nil {
			return ResolvePRFeedbackResult{}, err
		}
		if found {
			if record.CardKey != req.Card.Key() {
				return ResolvePRFeedbackResult{Status: PRStatusForeignCard, Reason: "pull request is linked to another card"}, nil
			}
			if strings.TrimSpace(record.RunID) != "" {
				runID = record.RunID
			}
		}
	}
	result := ResolvePRFeedbackResult{RunID: runID}
	if a.Runs != nil && runID != "" {
		if run, err := a.Runs.Get(ctx, runID); err == nil {
			result.Agent = run.Agent
			result.Role = run.Role
			result.Stage = run.Stage
		} else if !errors.Is(err, runs.ErrNotFound) {
			return ResolvePRFeedbackResult{}, err
		}
	}
	if a.RunMeta != nil && runID != "" && (result.Agent == "" || result.Role == "" || result.Stage == "") {
		meta, err := a.RunMeta.Get(ctx, runID)
		switch {
		case err == nil:
			if result.Agent == "" {
				result.Agent = strings.TrimSpace(meta.Agent)
			}
			if result.Role == "" {
				result.Role = strings.TrimSpace(meta.Role)
			}
			if result.Stage == "" {
				result.Stage = strings.TrimSpace(meta.Stage)
			}
		case errors.Is(err, runmeta.ErrNotFound):
		case ctx.Err() != nil:
			return ResolvePRFeedbackResult{}, ctx.Err()
		default:
			if a.Logger != nil {
				a.Logger.Warn("read run metadata for PR feedback", "run_id", runID, "error", err)
			}
		}
	}
	if a.PRReader == nil {
		return ResolvePRFeedbackResult{Status: PRStatusUnavailable, Reason: "the pull request reader is not configured"}, nil
	}
	pr, err := a.PRReader.PullRequestState(ctx, req.Workspace, req.Repository, req.Number)
	if err != nil {
		if errors.Is(err, cardclaim.ErrNotFound) || errors.Is(err, ErrPRNotFound) {
			return ResolvePRFeedbackResult{Status: PRStatusClosed, Reason: "pull request was not found"}, nil
		}
		if ctx.Err() != nil {
			return ResolvePRFeedbackResult{}, err
		}
		// An unconfirmed open state is a refusal to update, never a guess: a
		// closed, merged or moved PR must not receive a follow-up push.
		return ResolvePRFeedbackResult{Status: PRStatusUnavailable, Reason: "pull request state could not be resolved: " + err.Error()}, nil
	}
	result.HeadSHA = strings.TrimSpace(pr.HeadSHA)
	result.HeadRef = strings.TrimSpace(pr.HeadRef)
	result.URL = strings.TrimSpace(pr.URL)
	if pr.Merged || strings.EqualFold(strings.TrimSpace(pr.State), "merged") {
		result.Status = PRStatusMerged
		return result, nil
	}
	if state := strings.ToLower(strings.TrimSpace(pr.State)); state != "" && state != "open" {
		result.Status = PRStatusClosed
		return result, nil
	}
	if result.HeadSHA != "" && !strings.EqualFold(result.HeadSHA, strings.TrimSpace(req.HeadSHA)) {
		result.Status = PRStatusStale
		return result, nil
	}
	result.Status = PRStatusOpen
	return result, nil
}

// ErrPRNotFound is the sentinel a PR reader wraps for a GitHub 404; the
// control plane adapter maps a missing pull request to it.
var ErrPRNotFound = errors.New("pull request not found")

// IsPRNotFound reports whether err is a missing pull request.
func IsPRNotFound(err error) bool { return errors.Is(err, ErrPRNotFound) }

// PRCommentRequest asks for one marked pull-request comment.
type PRCommentRequest struct {
	Card         CardRef
	ClaimID      string
	FencingToken int64
	Workspace    string
	Repository   string
	Number       int
	Marker       string
	Body         string
}

// CommentPRFeedback posts one marked PR comment. A missing commenter is a
// stated no-op for tests that do not exercise PR comments; production wires
// the bounded writer.
func (a *Activities) CommentPRFeedback(ctx context.Context, req PRCommentRequest) error {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return err
	}
	if a.PRComments == nil {
		return nil
	}
	body := req.Body
	if !strings.Contains(body, req.Marker) {
		body = strings.TrimRight(body, "\n") + "\n\n<!-- " + req.Marker + " -->"
	}
	return a.PRComments.Comment(ctx, req.Workspace, req.Repository, req.Number, body, req.Marker)
}

func prFeedbackKey(repo string, number int, head string) string {
	return strings.ToLower(strings.TrimSpace(repo)) + "#" + fmt.Sprintf("%d", number) + "#" + strings.ToLower(strings.TrimSpace(head))
}

func prFeedbackSeen(state CardState, key string) bool {
	for _, seen := range state.PRFeedbackSeen {
		if seen == key {
			return true
		}
	}
	return false
}

func rememberPRFeedback(state *CardState, key string) {
	if key == "" || prFeedbackSeen(*state, key) {
		return
	}
	state.PRFeedbackSeen = append(state.PRFeedbackSeen, key)
	if len(state.PRFeedbackSeen) > MaxPRFeedbackSeen {
		state.PRFeedbackSeen = append([]string(nil), state.PRFeedbackSeen[len(state.PRFeedbackSeen)-MaxPRFeedbackSeen:]...)
	}
}

func appendPRFix(state *CardState, record PRFixRecord) {
	state.PRFixes = append(state.PRFixes, record)
	if len(state.PRFixes) > MaxPRFixLog {
		state.PRFixes = append([]PRFixRecord(nil), state.PRFixes[len(state.PRFixes)-MaxPRFixLog:]...)
	}
}

// handlePRFeedback turns one verified pull-request failure or human review into
// at most one bounded follow-up run. It never changes Stage, Gate, Approvals or
// the human rework Attempt.
func handlePRFeedback(ctx workflow.Context, state *CardState, in Input, event CardEvent) error {
	feedback := event.PRFeedback
	if feedback == nil {
		return nil
	}
	repo := strings.TrimSpace(feedback.Repository)
	number := feedback.PullRequestNumber
	head := strings.TrimSpace(feedback.HeadSHA)
	branch := strings.TrimSpace(feedback.Branch)
	if repo == "" || number <= 0 || head == "" || !runs.ValidRunBranch(branch) {
		return nil
	}
	key := prFeedbackKey(repo, number, head)
	if prFeedbackSeen(*state, key) {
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
	if resolved.Status == PRStatusForeignCard {
		// A PR linked to another card is ignored rather than commented on.
		return nil
	}

	p := eventPrincipal(state, in, event)
	at := event.OccurredAt
	if at.IsZero() {
		at = workflow.Now(ctx)
	}
	rememberPRFeedback(state, key)

	facts := prFeedbackOutcome(feedback, p)
	recorded := RecordDecisionRequest{
		ID:                "pr-feedback:" + key,
		Kind:              "pr_feedback_recorded",
		OccurredAt:        at,
		Card:              in.Card,
		PullRequestRepo:   repo,
		PullRequestNumber: int64(number),
		PullRequestURL:    resolved.URL,
		Outcome:           facts,
		Why:               "pull-request feedback recorded for the linked card",
		SourceDeliveryID:  event.DeliveryID,
		SourceRunID:       strings.TrimSpace(feedback.OriginalRunID),
		FencingToken:      token,
	}
	applyPrincipal(&recorded, p)
	if err := recordCardDecision(ctx, state, in, recorded); err != nil {
		return err
	}

	stop := func(kind, reason, why, body string) error {
		ledgerKind := "pr_fix_skipped"
		idSuffix := "skipped"
		marker := "pr-fix-stop:" + key
		if kind == "stopped" {
			ledgerKind = "pr_fix_stopped"
			idSuffix = "stopped"
		}
		decision := RecordDecisionRequest{
			ID:                "pr-fix:" + key + ":" + idSuffix,
			Kind:              ledgerKind,
			OccurredAt:        at,
			Card:              in.Card,
			PullRequestRepo:   repo,
			PullRequestNumber: int64(number),
			PullRequestURL:    resolved.URL,
			Outcome:           prFixOutcome(feedback, p, reason, ""),
			Why:               why,
			SourceDeliveryID:  event.DeliveryID,
			SourceRunID:       strings.TrimSpace(feedback.OriginalRunID),
			FencingToken:      token,
		}
		applyPrincipal(&decision, p)
		if err := recordCardDecision(ctx, state, in, decision); err != nil {
			return err
		}
		appendPRFix(state, PRFixRecord{
			Number: state.PRFixCount, Key: key, Source: feedback.Source,
			Repository: repo, PullRequestNumber: number, HeadSHA: head, Branch: branch,
			Outcome: kind, Reason: reason, At: at,
		})
		if err := commentCard(ctx, state, in.Card, marker, body); err != nil {
			return err
		}
		return commentPR(ctx, state, in, PRCommentRequest{
			Card: in.Card, ClaimID: claimID, FencingToken: token,
			Workspace: in.Card.Workspace, Repository: repo, Number: number,
			Marker: marker, Body: body,
		})
	}

	if resolved.HeadRef != "" && !strings.EqualFold(resolved.HeadRef, branch) {
		return stop("skipped", "refused",
			"linked pull request head branch changed",
			fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: feedback targets branch `%s`, but the pull request head is now `%s`. No follow-up run was started.", repo, number, branch, resolved.HeadRef))
	}
	switch resolved.Status {
	case PRStatusClosed:
		return stop("skipped", "closed",
			"pull request is closed",
			fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: the pull request is closed. No follow-up run was started.", repo, number))
	case PRStatusMerged:
		return stop("skipped", "merged",
			"pull request is merged",
			fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: the pull request is merged. No follow-up run was started.", repo, number))
	case PRStatusStale:
		return stop("skipped", "stale_head",
			"feedback targets an older head commit",
			fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: feedback targets %s, but the pull request head is now %s. No follow-up run was started.", repo, number, head, resolved.HeadSHA))
	case PRStatusUnavailable:
		return stop("skipped", "refused",
			"pull request state could not be resolved",
			fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: the pull request state could not be resolved. No follow-up run was started.", repo, number))
	case PRStatusOpen:
	default:
		return nil
	}
	if state.PRFixCount >= MaxPRFixes {
		return stop("skipped", "cap",
			"card pull-request auto-fix cap reached",
			fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: this card reached the cap of %d automatic follow-ups. No follow-up run was started.", repo, number, MaxPRFixes))
	}

	role, agent := resolved.Role, resolved.Agent
	if agent == "" {
		if policy, ok := in.Columns[state.Stage]; ok {
			role = policy.Stage.Role
			agent, _ = memberAgent(in.Squad, role)
		}
	}
	if agent == "" && len(in.Squad.Members) > 0 {
		role = in.Squad.Members[0].Role
		agent = in.Squad.Members[0].Agent
	}
	if agent == "" {
		return stop("skipped", "refused",
			"no implementer agent is configured for a follow-up",
			fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: no implementer agent is configured for the follow-up. No follow-up run was started.", repo, number))
	}

	n := state.PRFixCount + 1
	requestedBy := p
	if requestedBy.IsZero() {
		requestedBy = state.RequestedBy
	}
	followUpFeedback := cloneRunsPRFeedback(feedback)
	followUpFeedback.Number = n
	var started StartRunOutcome
	if err := workflow.ExecuteActivity(actx, (*Activities).StartRun, StartRunRequest{
		Card:             in.Card,
		Stage:            "",
		Role:             role,
		Agent:            agent,
		ClaimID:          claimID,
		CardKey:          in.Card.Key(),
		FencingToken:     token,
		DeliveryID:       event.DeliveryID,
		Attempt:          currentAttempt(*state),
		IdempotencyScope: "pr-update-" + fmt.Sprintf("%d", n),
		Branch:           branch,
		PRUpdate:         true,
		PRFeedback:       followUpFeedback,
		RequestedBy:      requestedBy,
	}).Get(actx, &started); err != nil {
		return err
	}
	if started.State != StartCreated || started.RunID == "" {
		reason := "refused"
		why := "the follow-up run was refused"
		if started.Outcome == "coding_busy" {
			reason = "coding_busy"
			why = "the workspace already has an active coding run"
		} else if started.State == StartAmbiguous {
			why = "the follow-up start could not be answered"
		}
		body := fmt.Sprintf("Pull-request auto-fix skipped for %s#%d: %s. No follow-up run is queued.", repo, number, why)
		return stop("skipped", reason, why, body)
	}

	state.PRFixCount++
	appendPRFix(state, PRFixRecord{
		Number: state.PRFixCount, Key: key, Source: feedback.Source,
		Repository: repo, PullRequestNumber: number, HeadSHA: head, Branch: branch,
		RunID: started.RunID, Outcome: "started", At: at,
	})
	decision := RecordDecisionRequest{
		ID:                "pr-fix:" + key + ":started",
		Kind:              "pr_fix_started",
		OccurredAt:        at,
		Card:              in.Card,
		RunID:             started.RunID,
		PullRequestRepo:   repo,
		PullRequestNumber: int64(number),
		PullRequestURL:    resolved.URL,
		Outcome:           prFixOutcome(feedback, p, "", started.RunID),
		Why:               "started bounded follow-up run for pull-request feedback",
		SourceDeliveryID:  event.DeliveryID,
		SourceRunID:       started.RunID,
		FencingToken:      token,
	}
	applyPrincipal(&decision, p)
	if err := recordCardDecision(ctx, state, in, decision); err != nil {
		return err
	}
	marker := "pr-fix:" + key
	body := fmt.Sprintf(
		"Pull-request auto-fix started for %s#%d at %s. Follow-up run `%s` is updating the existing branch `%s`; this card's column, gate and attempt are unchanged.",
		repo, number, shortSHA(head), started.RunID, branch,
	)
	if err := commentCard(ctx, state, in.Card, marker, body); err != nil {
		return err
	}
	return commentPR(ctx, state, in, PRCommentRequest{
		Card: in.Card, ClaimID: claimID, FencingToken: token,
		Workspace: in.Card.Workspace, Repository: repo, Number: number,
		Marker: marker, Body: body,
	})
}

func commentPR(ctx workflow.Context, state *CardState, in Input, req PRCommentRequest) error {
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	var ignored any
	return workflow.ExecuteActivity(actx, (*Activities).CommentPRFeedback, req).Get(actx, &ignored)
}

func prFeedbackOutcome(feedback *runs.PRFeedback, p principal.Principal) map[string]any {
	outcome := map[string]any{
		"source":              feedback.Source,
		"repository":          feedback.Repository,
		"pull_request_number": feedback.PullRequestNumber,
		"head_sha":            feedback.HeadSHA,
		"branch":              feedback.Branch,
		"actor_kind":          p.Kind,
		"actor_type":          p.ActorType,
	}
	if p.Login != "" {
		outcome["actor"] = p.Login
	}
	if feedback.CheckName != "" || feedback.CheckConclusion != "" || feedback.CheckApp != "" {
		outcome["check"] = map[string]any{
			"name":       feedback.CheckName,
			"conclusion": feedback.CheckConclusion,
			"app":        feedback.CheckApp,
		}
	}
	if feedback.ReviewID != 0 || feedback.ReviewState != "" || feedback.Reviewer != "" {
		outcome["review"] = map[string]any{
			"id":       feedback.ReviewID,
			"state":    feedback.ReviewState,
			"reviewer": feedback.Reviewer,
		}
	}
	if text := strings.TrimSpace(feedback.Text); text != "" {
		outcome["text"] = text
	}
	return outcome
}

func prFixOutcome(feedback *runs.PRFeedback, p principal.Principal, reason, runID string) map[string]any {
	outcome := prFeedbackOutcome(feedback, p)
	if reason != "" {
		outcome["stop_reason"] = reason
	}
	if runID != "" {
		outcome["run_id"] = runID
	}
	return outcome
}

func shortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// PRFixCapRemaining reports how many automatic follow-ups a card may still
// start. It is exported for tests and docs.
func PRFixCapRemaining(state CardState) int {
	if state.PRFixCount >= MaxPRFixes {
		return 0
	}
	return MaxPRFixes - state.PRFixCount
}
