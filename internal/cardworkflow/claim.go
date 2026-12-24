package cardworkflow

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
)

// ClaimStore is the durable card-claim seam the card workflow uses. The SQL
// store in production and an in-process fake in tests both satisfy it.
type ClaimStore interface {
	Acquire(ctx context.Context, req cardclaim.AcquireRequest) (cardclaim.Claim, error)
	Renew(ctx context.Context, req cardclaim.RenewRequest) (cardclaim.Claim, error)
	Release(ctx context.Context, req cardclaim.ReleaseRequest) (cardclaim.Claim, error)
	Verify(ctx context.Context, req cardclaim.VerifyRequest) (cardclaim.Claim, error)
	LinkRun(ctx context.Context, req cardclaim.RunLink, limit int) (cardclaim.Claim, error)
	EndRun(ctx context.Context, runID string) error
	LinkPullRequest(ctx context.Context, req cardclaim.PullRequestLink) error
	LinkIssue(ctx context.Context, req cardclaim.IssueLink) error
}

// DecisionStore is the append-only decision ledger seam.
type DecisionStore interface {
	Append(ctx context.Context, entry ledger.Entry) (ledger.AppendResult, error)
}

const (
	defaultClaimLeaseSeconds = 300
	defaultClaimRetrySeconds = 5
)

// AcquireClaimRequest asks the claim store for the card lease.
type AcquireClaimRequest struct {
	Card               CardRef
	ClaimID            string
	CardURL            string
	LeaseSeconds       int
	Requester          cardclaim.Requester
	IssueNodeID        string
	IssueRepository    string
	IssueURL           string
	ResolveIssueNode   bool
	Attempt            int
	RequesterActor     string
	RequesterActorType string
}

// AcquireClaimResult reports whether the lease is held and how long to wait
// before retrying when another holder has it.
type AcquireClaimResult struct {
	Acquired          bool
	ClaimID           string
	FencingToken      int64
	ExpiresAt         time.Time
	RetryAfterSeconds int
}

// RenewClaimRequest extends the lease the workflow holds.
type RenewClaimRequest struct {
	CardKey      string
	ClaimID      string
	FencingToken int64
	LeaseSeconds int
}

// RenewClaimResult reports the renewed lease. Acquired false means the lease
// was lost and the workflow must reacquire.
type RenewClaimResult struct {
	Acquired     bool
	ClaimID      string
	FencingToken int64
	ExpiresAt    time.Time
}

// ReleaseClaimRequest releases the lease at a resting point.
type ReleaseClaimRequest struct {
	CardKey      string
	ClaimID      string
	FencingToken int64
}

// RecordDecisionRequest is the serializable form of one ledger entry.
type RecordDecisionRequest struct {
	ID         string
	Kind       string
	OccurredAt time.Time
	Card       CardRef
	CardKey    string
	RunID      string

	PullRequestRepo   string
	PullRequestNumber int64
	PullRequestURL    string

	ActorKind       string
	ActorID         string
	ActorLogin      string
	ActorType       string
	ActorResolution string

	Outcome any
	Why     string
	Options any

	SourceDeliveryID string
	SourceRunID      string
	SourceTurnID     string

	FencingToken int64
}

// LinkIssueRequest maps a child issue node to the parent card.
type LinkIssueRequest struct {
	Card         CardRef
	ClaimID      string
	FencingToken int64
	IssueNodeID  string
	IssueURL     string
	Repository   string
}

func (a *Activities) acquireRequester(req AcquireClaimRequest) cardclaim.Requester {
	r := req.Requester
	if r.Kind == "" && (req.RequesterActor != "" || req.RequesterActorType != "") {
		r.Kind = "github"
		r.ID = req.RequesterActor
		r.Login = req.RequesterActor
		r.ActorType = req.RequesterActorType
		r.Resolution = "unresolved"
	}
	return r
}

// AcquireClaim acquires or refreshes the card lease. A held lease is data,
// not an error, so the workflow can wait and retry on its own timer.
func (a *Activities) AcquireClaim(ctx context.Context, req AcquireClaimRequest) (AcquireClaimResult, error) {
	cardKey := req.Card.Key()
	claimID := req.ClaimID
	if claimID == "" {
		claimID = cardKey
	}
	if a.Claims == nil {
		return AcquireClaimResult{
			Acquired: true, ClaimID: claimID, FencingToken: 1,
		}, nil
	}
	issueNode := req.IssueNodeID
	if issueNode == "" && req.ResolveIssueNode && a.Boards != nil {
		adapter, err := a.Boards(ctx, req.Card.Workspace)
		if err != nil {
			return AcquireClaimResult{}, err
		}
		if adapter != nil {
			item, err := adapter.Read(ctx, itemRef(req.Card))
			if err != nil {
				return AcquireClaimResult{}, err
			}
			issueNode = item.ContentID
		}
	}
	lease := time.Duration(req.LeaseSeconds) * time.Second
	if lease <= 0 {
		lease = defaultClaimLeaseSeconds * time.Second
	}
	claim, err := a.Claims.Acquire(ctx, cardclaim.AcquireRequest{
		Card:        req.Card.Ref(),
		Provider:    "github",
		CardURL:     req.CardURL,
		ClaimID:     claimID,
		Holder:      cardclaim.Holder{Kind: "card", ID: claimID},
		Requester:   a.acquireRequester(req),
		Lease:       lease,
		IssueNodeID: issueNode,
		IssueRepo:   req.IssueRepository,
		IssueURL:    req.IssueURL,
	})
	if err != nil {
		var held cardclaim.HeldError
		if errors.As(err, &held) || errors.Is(err, cardclaim.ErrHeld) {
			retry := defaultClaimRetrySeconds
			if !held.Claim.ExpiresAt.IsZero() {
				if wait := int(time.Until(held.Claim.ExpiresAt).Seconds()) + 1; wait > 0 && wait < retry {
					retry = wait
				}
			}
			return AcquireClaimResult{Acquired: false, RetryAfterSeconds: retry}, nil
		}
		return AcquireClaimResult{}, err
	}
	return AcquireClaimResult{
		Acquired:     true,
		ClaimID:      claim.ClaimID,
		FencingToken: claim.FencingToken,
		ExpiresAt:    claim.ExpiresAt,
	}, nil
}

// RenewClaim extends the lease while work is live.
func (a *Activities) RenewClaim(ctx context.Context, req RenewClaimRequest) (RenewClaimResult, error) {
	if a.Claims == nil {
		return RenewClaimResult{Acquired: true, ClaimID: req.ClaimID, FencingToken: req.FencingToken}, nil
	}
	lease := time.Duration(req.LeaseSeconds) * time.Second
	if lease <= 0 {
		lease = defaultClaimLeaseSeconds * time.Second
	}
	claim, err := a.Claims.Renew(ctx, cardclaim.RenewRequest{
		CardKey:      req.CardKey,
		ClaimID:      req.ClaimID,
		Holder:       cardclaim.Holder{Kind: "card", ID: req.ClaimID},
		FencingToken: req.FencingToken,
		Lease:        lease,
	})
	if err != nil {
		if errors.Is(err, cardclaim.ErrStale) || errors.Is(err, cardclaim.ErrNotFound) {
			return RenewClaimResult{Acquired: false}, nil
		}
		return RenewClaimResult{}, err
	}
	return RenewClaimResult{Acquired: true, ClaimID: claim.ClaimID, FencingToken: claim.FencingToken, ExpiresAt: claim.ExpiresAt}, nil
}

// ReleaseClaim releases the lease. A token that is already stale is ignored:
// the claim belongs to someone else and there is nothing to release.
func (a *Activities) ReleaseClaim(ctx context.Context, req ReleaseClaimRequest) error {
	if a.Claims == nil {
		return nil
	}
	_, err := a.Claims.Release(ctx, cardclaim.ReleaseRequest{
		CardKey:      req.CardKey,
		ClaimID:      req.ClaimID,
		Holder:       cardclaim.Holder{Kind: "card", ID: req.ClaimID},
		FencingToken: req.FencingToken,
	})
	if errors.Is(err, cardclaim.ErrStale) || errors.Is(err, cardclaim.ErrNotFound) {
		return nil
	}
	return err
}

// RecordCardDecision appends one immutable decision. The deterministic id makes
// a retried activity a no-op, and a token, when present, is checked first. The
// name is distinct from workflow.Activities.RecordDecision because both
// activity structs share one Temporal task queue, and the worker registers
// activities by method name.
func (a *Activities) RecordCardDecision(ctx context.Context, req RecordDecisionRequest) error {
	if a.Decisions == nil {
		return nil
	}
	cardKey := req.CardKey
	if cardKey == "" && !req.Card.Ref().IsZero() {
		cardKey = req.Card.Key()
	}
	if req.FencingToken != 0 && cardKey != "" {
		if err := a.verifyFence(ctx, cardKey, cardKey, req.FencingToken); err != nil {
			return err
		}
	}
	entry := ledger.Entry{
		ID:                req.ID,
		Kind:              req.Kind,
		OccurredAt:        req.OccurredAt,
		CardKey:           cardKey,
		CardProvider:      "github",
		CardProject:       req.Card.Project,
		CardItem:          req.Card.Item,
		RunID:             req.RunID,
		PullRequestRepo:   req.PullRequestRepo,
		PullRequestNumber: req.PullRequestNumber,
		PullRequestURL:    req.PullRequestURL,
		ActorKind:         req.ActorKind,
		ActorID:           req.ActorID,
		ActorLogin:        req.ActorLogin,
		ActorType:         req.ActorType,
		ActorResolution:   req.ActorResolution,
		Outcome:           req.Outcome,
		Why:               req.Why,
		Options:           req.Options,
		SourceDeliveryID:  req.SourceDeliveryID,
		SourceRunID:       req.SourceRunID,
		SourceTurnID:      req.SourceTurnID,
	}
	if entry.CardProject == "" && !req.Card.Ref().IsZero() {
		entry.CardProject = req.Card.Project
		entry.CardItem = req.Card.Item
	}
	if entry.OccurredAt.IsZero() {
		entry.OccurredAt = time.Now().UTC()
	}
	if _, err := a.Decisions.Append(ctx, entry); err != nil {
		return err
	}
	return nil
}

// LinkIssue records the issue-node mapping for a child card under the parent
// claim. The store verifies the fencing token before inserting.
func (a *Activities) LinkIssue(ctx context.Context, req LinkIssueRequest) error {
	if a.Claims == nil || req.IssueNodeID == "" || req.FencingToken == 0 {
		return nil
	}
	return a.Claims.LinkIssue(ctx, cardclaim.IssueLink{
		IssueNodeID:  req.IssueNodeID,
		CardKey:      req.Card.Key(),
		Provider:     "github",
		Project:      req.Card.Project,
		Item:         req.Card.Item,
		Repository:   req.Repository,
		IssueURL:     req.IssueURL,
		FencingToken: req.FencingToken,
	})
}

// verifyFence checks the claim's lease before a side effect. cardKey names the
// claimed card row; it is the parent card's key when a parent workflow starts
// a child run, whose own CardRef names the child item. claimID is the card
// workflow holding the lease. A stale token is a non-retryable refusal:
// retrying the same write cannot make it current.
func (a *Activities) verifyFence(ctx context.Context, cardKey, claimID string, token int64) error {
	if a.Claims == nil || token == 0 {
		return nil
	}
	if cardKey == "" {
		cardKey = claimID
	}
	if claimID == "" {
		claimID = cardKey
	}
	if _, err := a.Claims.Verify(ctx, cardclaim.VerifyRequest{
		CardKey:      cardKey,
		ClaimID:      claimID,
		Holder:       &cardclaim.Holder{Kind: "card", ID: claimID},
		FencingToken: token,
	}); err != nil {
		if errors.Is(err, cardclaim.ErrStale) || errors.Is(err, cardclaim.ErrNotFound) || errors.Is(err, cardclaim.ErrInvalid) {
			return temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("card claim %s is stale (token %d)", cardKey, token), "ClaimStale", err)
		}
		return err
	}
	return nil
}

func claimLeaseValid(state *CardState, now time.Time) bool {
	if state == nil || state.Lease == nil || state.Lease.FencingToken == 0 {
		return false
	}
	return state.Lease.ExpiresAt.IsZero() || now.Before(state.Lease.ExpiresAt)
}

func requesterForEvent(event CardEvent, state *CardState, in Input) cardclaim.Requester {
	p := eventPrincipal(state, in, event)
	return requesterFromPrincipal(p)
}

// ensureClaimLease acquires the lease before any side effect. A held lease is
// waited out on a workflow timer, so the event remains pending and no write
// happens until the card actually holds the claim. It reports false when the
// workflow was canceled while waiting.
func ensureClaimLease(ctx workflow.Context, state *CardState, in Input, event CardEvent) (bool, error) {
	if claimLeaseValid(state, workflow.Now(ctx)) {
		return true, nil
	}
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	req := AcquireClaimRequest{
		Card:               in.Card,
		ClaimID:            state.ClaimID,
		LeaseSeconds:       defaultClaimLeaseSeconds,
		Requester:          requesterForEvent(event, state, in),
		IssueNodeID:        event.ContentNodeID,
		ResolveIssueNode:   event.DeliveryID != "",
		Attempt:            currentAttempt(*state),
		RequesterActor:     event.Actor,
		RequesterActorType: event.ActorType,
	}
	for {
		if ctx.Err() != nil {
			return false, nil
		}
		var result AcquireClaimResult
		if err := workflow.ExecuteActivity(actx, (*Activities).AcquireClaim, req).Get(actx, &result); err != nil {
			return false, err
		}
		if result.Acquired {
			claimID := result.ClaimID
			if claimID == "" {
				claimID = state.ClaimID
			}
			state.Lease = &ClaimLease{
				ClaimID:      claimID,
				FencingToken: result.FencingToken,
				ExpiresAt:    result.ExpiresAt,
			}
			return true, nil
		}
		wait := result.RetryAfterSeconds
		if wait <= 0 {
			wait = defaultClaimRetrySeconds
		}
		if err := workflow.NewTimer(ctx, time.Duration(wait)*time.Second).Get(ctx, nil); err != nil {
			return false, nil
		}
	}
}

// renewClaimLease extends the lease once. A lost lease stays nil so the next
// activity that needs one reacquires.
func renewClaimLease(ctx workflow.Context, state *CardState, in Input) error {
	lease := state.Lease
	if lease == nil {
		return nil
	}
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	var result RenewClaimResult
	err := workflow.ExecuteActivity(actx, (*Activities).RenewClaim, RenewClaimRequest{
		CardKey:      in.Card.Key(),
		ClaimID:      lease.ClaimID,
		FencingToken: lease.FencingToken,
		LeaseSeconds: defaultClaimLeaseSeconds,
	}).Get(actx, &result)
	if err != nil {
		return err
	}
	if result.Acquired {
		if result.FencingToken == 0 {
			result.FencingToken = lease.FencingToken
		}
		if result.ClaimID == "" {
			result.ClaimID = lease.ClaimID
		}
		state.Lease = &ClaimLease{
			ClaimID:      result.ClaimID,
			FencingToken: result.FencingToken,
			ExpiresAt:    result.ExpiresAt,
		}
		return nil
	}
	state.Lease = nil
	return nil
}

// claimRenewWait is the timer until the next renewal: half the remaining lease
// is plenty of headroom and keeps a live card renewing without a busy loop.
func claimRenewWait(ctx workflow.Context, state *CardState) time.Duration {
	if state == nil || state.Lease == nil || state.Lease.ExpiresAt.IsZero() {
		return defaultClaimLeaseSeconds / 2 * time.Second
	}
	wait := state.Lease.ExpiresAt.Sub(workflow.Now(ctx)) / 2
	if wait < time.Second {
		wait = time.Second
	}
	return wait
}

// releaseClaim releases the lease. On cancellation it uses a disconnected
// context so the release still runs after the workflow context is done.
func releaseClaim(ctx workflow.Context, state *CardState, in Input, disconnected bool) error {
	if state == nil || state.Lease == nil {
		return nil
	}
	lease := state.Lease
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    2,
		},
	})
	if disconnected {
		disconnectedCtx, cancel := workflow.NewDisconnectedContext(ctx)
		defer cancel()
		actx = workflow.WithActivityOptions(disconnectedCtx, workflow.ActivityOptions{
			StartToCloseTimeout: activityTimeout,
			RetryPolicy: &temporal.RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 2,
				MaximumAttempts:    2,
			},
		})
	}
	var ignored any
	err := workflow.ExecuteActivity(actx, (*Activities).ReleaseClaim, ReleaseClaimRequest{
		CardKey:      in.Card.Key(),
		ClaimID:      lease.ClaimID,
		FencingToken: lease.FencingToken,
	}).Get(actx, &ignored)
	if err != nil {
		if disconnected {
			workflow.GetLogger(ctx).Warn("release claim on cancellation", "error", err)
			state.Lease = nil
			return nil
		}
		return err
	}
	state.Lease = nil
	return nil
}

// stageRunsLive reports whether any run this card started is still live.
// It checks every recorded stage run, not only the current column's: a card
// can be moved to a gate or a terminal column while the run it started is
// still working, and that run's fenced handoff must still find the lease.
// An unreadable run is treated as live: releasing on an unknown would hand a
// live run's card to another holder.
func stageRunsLive(ctx workflow.Context, state *CardState) bool {
	if state == nil {
		return false
	}
	ids := make([]string, 0, len(state.Runs))
	seen := make(map[string]bool, len(state.Runs))
	for _, id := range state.Runs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	// A pull-request follow-up is not a stage run, so it has no entry in
	// state.Runs. It still holds the card's claim fence while it runs: its
	// link update and no-change stop both verify the card token. Treat a live
	// follow-up like a live stage run so a card parked at a gate keeps the
	// lease until the follow-up ends.
	for _, fix := range state.PRFixes {
		if fix.Outcome != "started" || fix.RunID == "" || seen[fix.RunID] {
			continue
		}
		seen[fix.RunID] = true
		ids = append(ids, fix.RunID)
	}
	sort.Strings(ids)
	for _, id := range ids {
		status, err := childRunStatus(ctx, id, state.ClaimID, "stage")
		if err != nil {
			workflow.GetLogger(ctx).Warn("read stage run status", "error", err, "run_id", id)
			return true
		}
		if status.Found && !status.Terminal {
			return true
		}
	}
	return false
}

// cardAtRest reports whether the card has no live work and can release its
// lease: no live child or stage run, and either parked at a human gate or
// waiting on a question, at no stage, in a terminal/none column, or with the
// current agent stage's run already finished.
func cardAtRest(ctx workflow.Context, state CardState, in Input) bool {
	if childrenLive(state) {
		return false
	}
	if stageRunsLive(ctx, &state) {
		return false
	}
	if state.Gate != nil || state.WaitingQuestion != "" || state.Failure != nil {
		return true
	}
	if state.Stage == "" {
		return true
	}
	policy, ok := in.Columns[state.Stage]
	if !ok {
		return false
	}
	switch policy.Stage.Action {
	case factory.SquadActionNone, factory.SquadActionHuman:
		return true
	case factory.SquadActionLeader:
		_, done := attemptCount(state.LeaderTurns, state.Stage, currentAttempt(state))
		return done
	default:
		// An agent or verify stage is live from its start until its run is
		// terminal or gone. With no recorded run the stage may be about to
		// start, so the card is not at rest.
		_, started := attemptValue(state.Runs, state.Stage, currentAttempt(state))
		return started
	}
}

// releaseAtRest releases the lease when the card has nothing live to fence.
// It reports whether a release ran.
func releaseAtRest(ctx workflow.Context, state *CardState, in Input) (bool, error) {
	if state != nil && prFixesLive(*state) {
		settlePRFixes(ctx, state)
	}
	if state == nil || state.Lease == nil || !cardAtRest(ctx, *state, in) {
		return false, nil
	}
	return true, releaseClaim(ctx, state, in, false)
}

// recordCardDecision appends a ledger entry only when this card uses the claim
// patch, so a pre-patch history replays without a new activity command.
func recordCardDecision(ctx workflow.Context, state *CardState, in Input, req RecordDecisionRequest) error {
	if state == nil || state.ClaimPatch != 1 {
		return nil
	}
	req.Card = in.Card
	req.CardKey = in.Card.Key()
	_, req.FencingToken = claimFence(state)
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})
	var ignored any
	return workflow.ExecuteActivity(actx, (*Activities).RecordCardDecision, req).Get(actx, &ignored)
}

// unleasedClaimToken is the fencing token returned for a claim-patched card
// that holds no lease. It is deliberately not zero: zero means "no fence
// check", and a claim-patched card must never write unfenced. The claim store
// has no holder at that token, so every fenced activity refuses it as stale.
const unleasedClaimToken int64 = -1

// claimFence returns the card workflow's claim id and current fencing token.
// A pre-patch card with no lease returns zero, which every activity treats as
// "no fence check" so old histories replay. A claim-patched card that should
// be fenced never falls back to zero.
func claimFence(state *CardState) (string, int64) {
	if state == nil {
		return "", 0
	}
	claimID := state.ClaimID
	if state.Lease != nil {
		if state.Lease.ClaimID != "" {
			claimID = state.Lease.ClaimID
		}
		if state.Lease.FencingToken != 0 {
			return claimID, state.Lease.FencingToken
		}
	}
	if state.ClaimPatch == 1 && claimID != "" {
		return claimID, unleasedClaimToken
	}
	return claimID, 0
}
