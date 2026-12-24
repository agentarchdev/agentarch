package cardworkflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/prmarker"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"go.temporal.io/sdk/workflow"
)

// RunMetaReader reads one run's durable non-secret metadata.
type RunMetaReader interface {
	Get(ctx context.Context, runID string) (runmeta.Record, error)
}

// PRState is the bounded pull-request state a feedback activity reads. The
// head and base repository identities are required to keep a fork pull request
// whose branch name collides with a managed run branch from joining a card.
type PRState struct {
	State    string
	Merged   bool
	HeadSHA  string
	HeadRef  string
	HeadRepo string
	BaseRepo string
	URL      string
}

// PRReader resolves a linked pull request's open state and current head. The
// card activity, never the webhook request, uses the read-only GitHub client.
type PRReader interface {
	PullRequestState(ctx context.Context, workspace, repository string, number int) (PRState, error)
}

// PRHead is the bounded pull-request identity returned by the fallback
// lookup for a check_run whose payload names no pull request.
type PRHead struct {
	Number   int
	URL      string
	State    string
	HeadSHA  string
	HeadRef  string
	HeadRepo string
	BaseRepo string
}

// PRHeadResolver resolves the one open same-repository pull request for a
// managed run branch and head commit. The card activity uses it only when
// both check_run pull_requests arrays were empty; the webhook request never
// calls GitHub.
type PRHeadResolver interface {
	PullRequestByHead(ctx context.Context, workspace, repository, branch, headSHA string) (PRHead, bool, error)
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
	Number  int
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
	PRStatusOpen             = "open"
	PRStatusClosed           = "closed"
	PRStatusMerged           = "merged"
	PRStatusStale            = "stale_head"
	PRStatusForeignCard      = "foreign_card"
	PRStatusUnlinked         = "unlinked"
	PRStatusBranchMismatch   = "branch_mismatch"
	PRStatusHeadRepoMismatch = "head_repo_mismatch"
	PRStatusUnavailable      = "unavailable"
)

// ResolvePRFeedback reads the PR link, the PR's open state and current head,
// and the linked run's implementation identity. When the check_run payload
// named no pull request (Number 0), it first resolves the bounded open
// same-repository pull request for the managed branch and head commit; a
// missing, closed, fork or mismatched candidate, or a lookup error, is
// reported as unlinked so the card ignores the delivery without touching
// state and a later delivery for the same head can retry. A PR linked to
// another card is refused rather than updated. A PR without a card-owned link
// whose branch and original run match the feedback is also refused: an open
// pull request whose head merely parses as agentarch/run-<id> is not proof it
// belongs to this run.
func (a *Activities) ResolvePRFeedback(ctx context.Context, req ResolvePRFeedbackRequest) (ResolvePRFeedbackResult, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return ResolvePRFeedbackResult{}, err
	}
	runID := strings.TrimSpace(req.OriginalRunID)
	number := req.Number
	if number <= 0 {
		// A check_run or check_suite payload may name no pull request. The
		// branch and head commit still identify the linked run, so resolve the
		// one open same-repository pull request here in the activity, never in
		// the webhook request. A missing, closed, fork or mismatched candidate
		// or a lookup error is accepted and ignored: there is no PR number to
		// comment on or record, the head stays retryable, and a later delivery
		// for the same head can resolve it.
		if a.PRHeads == nil || strings.TrimSpace(req.Branch) == "" || strings.TrimSpace(req.HeadSHA) == "" {
			return ResolvePRFeedbackResult{Status: PRStatusUnlinked, Reason: "check_run names no pull request and no pull request lookup is configured"}, nil
		}
		head, found, err := a.PRHeads.PullRequestByHead(
			ctx, req.Workspace, req.Repository, strings.TrimSpace(req.Branch), strings.TrimSpace(req.HeadSHA),
		)
		if err != nil {
			if ctx.Err() != nil {
				return ResolvePRFeedbackResult{}, err
			}
			return ResolvePRFeedbackResult{Status: PRStatusUnlinked, Reason: "pull request lookup for the managed branch failed: " + err.Error()}, nil
		}
		if !found || !prHeadMatchesRequest(req, head) {
			return ResolvePRFeedbackResult{Status: PRStatusUnlinked, Reason: "no open same-repository pull request matches the managed branch and head"}, nil
		}
		number = head.Number
	}
	lookup, ok := a.Claims.(cardclaim.PullRequestLookup)
	if !ok {
		return ResolvePRFeedbackResult{Status: PRStatusUnlinked, Reason: "pull request link proof is not available"}, nil
	}
	record, found, err := lookup.LookupPullRequest(ctx, req.Repository, int64(number))
	if err != nil {
		return ResolvePRFeedbackResult{}, err
	}
	if !found {
		return ResolvePRFeedbackResult{Status: PRStatusUnlinked, Reason: "pull request is not linked to a card"}, nil
	}
	if record.CardKey != req.Card.Key() {
		return ResolvePRFeedbackResult{Status: PRStatusForeignCard, Reason: "pull request is linked to another card"}, nil
	}
	if !strings.EqualFold(strings.TrimSpace(record.Repo), strings.TrimSpace(req.Repository)) ||
		record.Number != int64(number) {
		return ResolvePRFeedbackResult{Status: PRStatusUnlinked, Reason: "pull request link does not match the repository and number"}, nil
	}
	linkedBranch := strings.TrimSpace(record.Branch)
	linkedOriginal := strings.TrimSpace(record.OriginalRunID)
	if linkedBranch == "" || linkedOriginal == "" ||
		linkedBranch != runs.RunBranchPrefix+linkedOriginal ||
		linkedBranch != strings.TrimSpace(req.Branch) {
		return ResolvePRFeedbackResult{Status: PRStatusBranchMismatch, Reason: "pull request link branch does not match the feedback branch"}, nil
	}
	if requested := strings.TrimSpace(req.OriginalRunID); requested != "" && !strings.EqualFold(linkedOriginal, requested) {
		return ResolvePRFeedbackResult{Status: PRStatusBranchMismatch, Reason: "pull request link original run does not match the feedback run"}, nil
	}
	if strings.TrimSpace(record.RunID) == "" {
		return ResolvePRFeedbackResult{Status: PRStatusUnlinked, Reason: "pull request link names no run"}, nil
	}
	runID = strings.TrimSpace(record.RunID)
	result := ResolvePRFeedbackResult{Number: number, RunID: runID}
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
	pr, err := a.PRReader.PullRequestState(ctx, req.Workspace, req.Repository, number)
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
	headRepo := strings.TrimSpace(pr.HeadRepo)
	baseRepo := strings.TrimSpace(pr.BaseRepo)
	if headRepo == "" || baseRepo == "" ||
		!strings.EqualFold(headRepo, req.Repository) || !strings.EqualFold(baseRepo, req.Repository) {
		result.Status = PRStatusHeadRepoMismatch
		result.Reason = fmt.Sprintf("pull request head repository %q or base repository %q is not %s", headRepo, baseRepo, req.Repository)
		return result, nil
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

// prHeadMatchesRequest validates the fallback PR-by-head candidate before its
// number is trusted: it must be open, in this repository on both sides, on the
// managed branch and at the checked head commit when those fields are present.
func prHeadMatchesRequest(req ResolvePRFeedbackRequest, head PRHead) bool {
	if head.Number <= 0 {
		return false
	}
	if state := strings.ToLower(strings.TrimSpace(head.State)); state != "" && state != "open" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(head.HeadRepo), strings.TrimSpace(req.Repository)) {
		return false
	}
	if base := strings.TrimSpace(head.BaseRepo); base != "" && !strings.EqualFold(base, strings.TrimSpace(req.Repository)) {
		return false
	}
	if ref := strings.TrimSpace(head.HeadRef); ref != "" && !strings.EqualFold(ref, strings.TrimSpace(req.Branch)) {
		return false
	}
	if sha := strings.TrimSpace(head.HeadSHA); sha != "" && !strings.EqualFold(sha, strings.TrimSpace(req.HeadSHA)) {
		return false
	}
	return true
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
	return prmarker.Key(repo, number, head)
}

// prDeliveryToken scopes ledger ids and skip markers to one delivery. A
// transient skip for a head does not consume the feedback, so a later
// delivery for the same head must be able to record and post its own attempt
// without colliding with the earlier entry; a redelivery of the same delivery
// produces the same token and marker.
func prDeliveryToken(deliveryID string) string {
	return prmarker.Token(deliveryID)
}

// prStopIsTerminal reports whether a skip permanently suppresses retries for
// the same repository, pull request and head. Transient refusals (busy,
// unavailable state, no starts) keep the feedback retryable.
func prStopIsTerminal(reason string) bool {
	switch reason {
	case "closed", "merged", "stale_head", "cap":
		return true
	default:
		return false
	}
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
	if repo == "" || number < 0 || head == "" || !runs.ValidRunBranch(branch) {
		return nil
	}
	if number == 0 && feedback.Source != runs.FeedbackSourceCheckRun {
		return nil
	}
	if number > 0 && prFeedbackSeen(*state, prFeedbackKey(repo, number, head)) {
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
		// A PR linked to another card, an unlinked branch-collision PR, a
		// mismatched branch/original run, or a fork head is ignored without
		// touching the card, the dedupe state or the PR.
		return nil
	}
	if resolved.Number > 0 && number <= 0 {
		number = resolved.Number
		feedback.PullRequestNumber = number
	}
	if number <= 0 {
		return nil
	}
	key := prFeedbackKey(repo, number, head)
	if prFeedbackSeen(*state, key) {
		return nil
	}

	p := eventPrincipal(state, in, event)
	at := event.OccurredAt
	if at.IsZero() {
		at = workflow.Now(ctx)
	}
	deliveryToken := prDeliveryToken(event.DeliveryID)

	facts := prFeedbackOutcome(feedback, p)
	recorded := RecordDecisionRequest{
		ID:                "pr-feedback:" + key + ":" + deliveryToken,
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

	stop := func(kind, reason, why, detail string) error {
		body := prFeedbackComment(repo, number, feedback, kind, reason, detail)
		ledgerKind := "pr_fix_skipped"
		idSuffix := "skipped"
		// A transient skip is delivery-scoped under its own prefix so repeated
		// attempts each post a comment while a same-delivery retry stays
		// deduped. A terminal skip uses the stop prefix, so it can never be
		// suppressed by an earlier transient skip for the same head.
		marker := prmarker.Skipped(key, event.DeliveryID)
		if prStopIsTerminal(reason) {
			marker = prmarker.CardStopped(key, event.DeliveryID)
		}
		if kind == "stopped" {
			ledgerKind = "pr_fix_stopped"
			idSuffix = "stopped"
		}
		decision := RecordDecisionRequest{
			ID:                "pr-fix:" + key + ":" + idSuffix + ":" + deliveryToken,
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
		if err := commentPR(ctx, state, in, PRCommentRequest{
			Card: in.Card, ClaimID: claimID, FencingToken: token,
			Workspace: in.Card.Workspace, Repository: repo, Number: number,
			Marker: marker, Body: body,
		}); err != nil {
			return err
		}
		if prStopIsTerminal(reason) {
			rememberPRFeedback(state, key)
		}
		return nil
	}

	if resolved.HeadRef != "" && !strings.EqualFold(resolved.HeadRef, branch) {
		return stop("skipped", "refused",
			"linked pull request head branch changed",
			fmt.Sprintf("Feedback targets branch `%s`, but the pull request head is now `%s`. No follow-up run was started.", branch, resolved.HeadRef))
	}
	switch resolved.Status {
	case PRStatusClosed:
		return stop("skipped", "closed",
			"pull request is closed",
			"The pull request is closed. No follow-up run was started.")
	case PRStatusMerged:
		pullURL := strings.TrimSpace(resolved.URL)
		if pullURL == "" {
			pullURL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
		}
		return failCardForMergedPR(ctx, state, in, event, pullURL, number, repo)
	case PRStatusStale:
		return stop("skipped", "stale_head",
			"feedback targets an older head commit",
			fmt.Sprintf("Feedback targets %s, but the pull request head is now %s. No follow-up run was started.", head, resolved.HeadSHA))
	case PRStatusUnavailable:
		return stop("skipped", "refused",
			"pull request state could not be resolved",
			"The pull request state could not be resolved. No follow-up run was started.")
	case PRStatusOpen:
	default:
		return nil
	}
	if state.PRFixCount >= MaxPRFixes {
		return stop("skipped", "cap",
			"card pull-request auto-fix cap reached",
			fmt.Sprintf("This card reached the cap of %d automatic follow-ups. No follow-up run was started.", MaxPRFixes))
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
			"No implementer agent is configured for the follow-up. No follow-up run was started.")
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
		commentWhy := "The follow-up run was refused"
		if started.Outcome == "coding_busy" {
			reason = "coding_busy"
			why = "the workspace already has an active coding run"
			commentWhy = "The workspace already has an active coding run"
		} else if started.State == StartAmbiguous {
			why = "the follow-up start could not be answered"
			commentWhy = "The follow-up start could not be answered"
		}
		return stop("skipped", reason, why, commentWhy+". No follow-up run is queued.")
	}

	state.PRFixCount++
	appendPRFix(state, PRFixRecord{
		Number: state.PRFixCount, Key: key, Source: feedback.Source,
		Repository: repo, PullRequestNumber: number, HeadSHA: head, Branch: branch,
		RunID: started.RunID, Outcome: "started", At: at,
	})
	rememberPRFeedback(state, key)
	decision := RecordDecisionRequest{
		ID:                "pr-fix:" + key + ":started:" + deliveryToken,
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
	marker := prmarker.Started(key)
	body := prFeedbackComment(repo, number, feedback, "started", "",
		fmt.Sprintf("Follow-up run `%s` is updating the existing branch `%s`; this card's column, gate and attempt are unchanged.", started.RunID, branch))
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

// prFeedbackComment builds one bounded plain-prose body shared by the card and
// pull-request comments for an auto-fix decision. It always names the feedback
// source, full trigger head commit, and disposition.
func prFeedbackComment(repo string, number int, feedback *runs.PRFeedback, action, reason, detail string) string {
	source := feedback.SourceLabel()
	head := strings.TrimSpace(feedback.HeadSHA)
	disposition := strings.TrimSpace(action)
	if reason = strings.TrimSpace(reason); reason != "" {
		disposition += " " + reason
	}
	body := fmt.Sprintf(
		"Pull-request auto-fix %s for %s#%d: source: %s; head: %s; disposition: %s.",
		action, repo, number, source, head, disposition,
	)
	if detail = strings.TrimSpace(detail); detail != "" {
		body += " " + detail
	}
	return body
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
	if feedback.CheckName != "" || feedback.CheckConclusion != "" || feedback.CheckApp != "" || feedback.CheckAppID != 0 {
		check := map[string]any{
			"name":       feedback.CheckName,
			"conclusion": feedback.CheckConclusion,
			"app":        feedback.CheckApp,
		}
		if feedback.CheckAppID != 0 {
			check["app_id"] = feedback.CheckAppID
		}
		if feedback.CheckAppSlug != "" {
			check["app_slug"] = feedback.CheckAppSlug
		}
		if feedback.CheckAppName != "" {
			check["app_name"] = feedback.CheckAppName
		}
		if feedback.CheckSuiteAppID != 0 {
			check["suite_app_id"] = feedback.CheckSuiteAppID
		}
		if feedback.CheckSuiteAppSlug != "" {
			check["suite_app_slug"] = feedback.CheckSuiteAppSlug
		}
		if feedback.CheckSuiteAppName != "" {
			check["suite_app_name"] = feedback.CheckSuiteAppName
		}
		outcome["check"] = check
		if feedback.Actor != "" || feedback.ActorType != "" {
			outcome["sender"] = map[string]any{"login": feedback.Actor, "type": feedback.ActorType}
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

// PRFixCapRemaining reports how many automatic follow-ups a card may still
// start. It is exported for tests and docs.
func PRFixCapRemaining(state CardState) int {
	if state.PRFixCount >= MaxPRFixes {
		return 0
	}
	return MaxPRFixes - state.PRFixCount
}
