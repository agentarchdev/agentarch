package cardworkflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

// RunCreator is the one run-creation path. The card workflow reaches it
// through this interface so a test can decide what a run start returns.
type RunCreator interface {
	Create(ctx context.Context, req runcreate.Request, idempotencyKey, requestHash string) (runcreate.Result, error)
	// Replay answers what an idempotency key already created, so a start that
	// lost its answer can adopt the run instead of guessing.
	Replay(ctx context.Context, idempotencyKey, requestHash string) (runs.Creation, bool, error)
}

// BoardFor resolves a workspace's board. The card workflow carries no
// credential, so the mirror activity asks for the board the platform already
// knows how to build.
type BoardFor func(ctx context.Context, workspace string) (board.Board, error)

// Activities are the card workflow's side effects: the delivery record, the
// board mirror, a run start and the leader turn. The workflow holds no
// credential itself.
type Activities struct {
	Creator    RunCreator
	Boards     BoardFor
	Deliveries delivery.Recorder
	// Claims is the durable card-claim store. Nil keeps a test card working
	// without a database: the workflow still acquires a synthetic lease, and
	// every fence check is a no-op.
	Claims ClaimStore
	// Decisions is the append-only decision ledger. Nil discards decisions.
	Decisions DecisionStore
	// Runs reads a child run's status. It is the projection the public read
	// uses, so a child's terminal status is the same answer a person gets.
	Runs runs.Projection
	// Turns is the leader turn: one card read, one paid model call, and the
	// key's removal. It is nil when the control plane has no gateway, and a
	// leader stage then records a failed turn instead of calling anything.
	Turns *leaderturn.Turn
	// PRReader reads a linked pull request's open state and current head,
	// PRHeads resolves a check_run whose payload names no pull request by its
	// managed branch and head commit, and PRComments writes one marked
	// pull-request comment. All three are optional in tests; production wires
	// bounded read-only clients on the control plane.
	PRReader   PRReader
	PRHeads    PRHeadResolver
	PRComments PRCommenter
	// PRDiff reads a redacted bounded diff summary for review-gate evidence.
	PRDiff PRDiffReader
	// Checks reads observed required-check statuses for review-gate evidence.
	Checks CheckStatusReader
	// PRFeedback reads the latest human review/comment text for a board
	// rework. Optional; without it the previous failure reason still travels.
	PRFeedback PRFeedbackSource
	// Codeowners reads a repository's CODEOWNERS text for advisory reviewer
	// routing. Optional; nil leaves codeowners routing unassigned.
	Codeowners CodeownerReader
	// BoardLogins are platform-owned board logins excluded from human review
	// text so platform comments are never treated as reviewer feedback.
	BoardLogins []string
	// Rejections and LessonStarter emit the board-review rejection signal and
	// start the lesson workflow. Optional; nil keeps lesson emission off.
	Rejections    ReworkRejectionRecorder
	LessonStarter ReworkLessonStarter
	// RunMeta supplies the linked run's implementation identity when the run
	// projection no longer holds it (for example after a control-plane restart
	// or for a seeded acceptance run). Nil falls back to the projection only.
	RunMeta RunMetaReader
	// SpecialistStarter starts advisory specialist workflows from the pinned
	// snapshot definitions. Specialists reads stored specialist results for
	// gate evidence and card result comments. Both are optional in tests.
	SpecialistStarter SpecialistStarter
	Specialists       specialist.Store
	Logger            *slog.Logger
}

// StartRunRequest is what a stage needs to start one run.
//
// A run the card starts for itself names its stage; a run it starts for a plan
// task names the task instead, and carries the parent claim and the reservation
// the run may spend.
type StartRunRequest struct {
	Card    CardRef
	Stage   string
	Role    string
	Agent   string
	ClaimID string
	// CardKey is the card whose claim fences this start. For a child run it is
	// the parent card; for a stage run it is the card itself.
	CardKey      string
	FencingToken int64
	DeliveryID   string
	// TaskKey names the plan task a child run serves. Empty for a run the card
	// starts for itself.
	TaskKey string
	// Parent is the claim a child run reports under.
	Parent string
	// BudgetUSD is the reservation a child run may spend. Zero uses the
	// workspace policy.
	BudgetUSD float64
	// Attempt is the card's attempt this run serves. It scopes the run's
	// idempotency key, so a rework of the same stage starts a second run
	// instead of replaying the one it replaces.
	Attempt int
	// ApprovedBy names the person who let the card through the gate that
	// unlocked this run. Empty when no gate was crossed.
	ApprovedBy string
	// FailureColumn is the column the card will read this run's failure
	// against, pinned on the card with the squad it was started with. The run
	// pins the same value, so a squad published between the card's first
	// delivery and this create cannot make the run land somewhere the card does
	// not recognize as failure.
	FailureColumn string
	// SuccessColumn is the destination the card pins for a successful run.
	SuccessColumn string
	// TargetRunID, TargetCommit and TargetPullRequest pin what a verify run
	// checks. They are empty for non-verify starts.
	TargetRunID       string
	TargetCommit      string
	TargetPullRequest *runs.PullRequest
	// PlanSummary, TaskTitles, BriefDigest and TurnReason are bounded plan
	// context copied from CardState at StartRun. They are stored in run metadata
	// from P3 and never appear in the public run read.
	PlanSummary string
	TaskTitles  []string
	BriefDigest string
	TurnReason  string
	// RequestedBy is the principal the card pins as the requester of this run.
	RequestedBy principal.Principal `json:"requested_by,omitzero"`
	// IdempotencyScope, when set, replaces the human stage/attempt scope for a
	// follow-up run. Pull-request updates use pr-update-<n>, independent of the
	// human attempt key.
	IdempotencyScope string
	// Branch, PRUpdate and PRFeedback describe a bounded follow-up run.
	// Feedback is bounded review/rework context for a coding run without a
	// pull-request follow-up.
	Branch     string
	PRUpdate   bool
	PRFeedback *runs.PRFeedback
	Feedback   string
	// Repository optionally pins the owner/name this run works on. Empty
	// resolves it from the follow-up feedback, verify target, or card issue.
	Repository string
}

// Start states. A start reports what exists, not what an error suggests.
const (
	// StartCreated is a run the create made and a workflow owns.
	StartCreated = "created"
	// StartRefused is a create the platform refused before writing anything:
	// an invalid request, a policy refusal, a busy coding queue, a
	// conflicting idempotency key.
	StartRefused = "refused"
	// StartFailedNoRun is a create that failed with no run left behind: the
	// store wrote nothing, or a failed start was cleaned up.
	StartFailedNoRun = "failed_no_run"
	// StartKeptRun is a create that failed after a run record was written and
	// kept, and whose start the cluster rejected before it could accept the
	// execution. Nothing can spend it, so the card releases its reservation and
	// says the record remains.
	StartKeptRun = "kept_run"
	// StartAmbiguous is a start that could not tell whether the run has a
	// workflow: the key answered that a run exists, or the start request timed
	// out after the cluster may have accepted it. The card holds the reservation
	// and asks a person to reconcile.
	StartAmbiguous = "ambiguous"
)

// StartRunOutcome is what one start did. It is a result rather than an error
// because Temporal discards an activity's result when it fails: a domain
// outcome travels as data, and only an unknown failure travels as an error.
type StartRunOutcome struct {
	State string
	// RunID is the run the platform created, or the one it kept after a
	// failed start. Empty when nothing exists.
	RunID string
	// TimeoutSeconds is the run's execution window. The current settlement
	// never reads it: a hold ends when the run does. It stays because a card
	// recorded before the change replays its deadline from this number.
	TimeoutSeconds int
	// Reason is why the start did not create a run, as the platform said it.
	Reason string
	// Outcome is the run service's classification (for example coding_busy or
	// policy_rejected) when a start was refused.
	Outcome string
	// Repository is the resolved owner/name the started run clones.
	Repository string
}

// FailCardRequest asks the board mirror to move a card to its failure column
// and post the marked failure reason. It is used when a linked pull request is
// merged and the task must fail without starting another run.
type FailCardRequest struct {
	Card           CardRef
	Column         string
	Reason         string
	Marker         string
	PullRequestURL string
	ClaimID        string
	FencingToken   int64
}

// FailCard moves the card to Column (when one is configured) and posts the
// failure comment. The marker makes a retried activity or repeated merged
// webhook one comment and one move.
func (a *Activities) FailCard(ctx context.Context, req FailCardRequest) error {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return err
	}
	if a.Boards == nil {
		return nil
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return err
	}
	if adapter == nil {
		return nil
	}
	ref := itemRef(req.Card)
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "the task failed"
	}
	if column := strings.TrimSpace(req.Column); column != "" {
		if err := adapter.Move(ctx, ref, column); err != nil {
			return fmt.Errorf("move failed card %s to %q: %w", req.Card.Item, column, err)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "This task failed: %s.\n\n- Reason: %s\n", reason, reason)
	if url := strings.TrimSpace(req.PullRequestURL); url != "" {
		fmt.Fprintf(&b, "- Pull request: <%s>\n", url)
	}
	b.WriteString("\nNo further run was started automatically.")
	marker := strings.TrimSpace(req.Marker)
	if marker != "" {
		b.WriteString("\n\n<!-- " + marker + " -->")
	}
	if err := adapter.Comment(ctx, ref, b.String(), marker); err != nil {
		return fmt.Errorf("comment failed card %s: %w", req.Card.Item, err)
	}
	return nil
}

// UnconfiguredStageRequest is the one-time comment for a column the squad does
// not configure.
type UnconfiguredStageRequest struct {
	Card         CardRef
	Column       string
	ClaimID      string
	FencingToken int64
}

// PinColumnsRequest asks the board for the option id behind each of the
// squad's columns.
type PinColumnsRequest struct {
	Card    CardRef
	Columns []string
}

// PinColumns resolves the squad's column names to the board's option ids. The
// result is pinned in the card's state on the first event, so a later rename
// or reorder on the board cannot change what this card already planned.
func (a *Activities) PinColumns(ctx context.Context, req PinColumnsRequest) (map[string]string, error) {
	if a.Boards == nil {
		return nil, errors.New("cardworkflow: no board resolver")
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return nil, err
	}
	if adapter == nil {
		return nil, errors.New("cardworkflow: the workspace has no board")
	}
	reader, ok := adapter.(board.ColumnReader)
	if !ok {
		return nil, errors.New("cardworkflow: the board cannot resolve columns")
	}
	return reader.ResolveColumns(ctx, itemRef(req.Card), req.Columns)
}

// RecordDelivery marks a delivery handled and reports whether it was the
// first. The record outlives the workflow, so a redelivery that arrives after
// the workflow closed is still a duplicate. It is the pre-claim path's
// activity; new cards use RecordIntake.
func (a *Activities) RecordDelivery(ctx context.Context, deliveryID string) (bool, error) {
	if a.Deliveries == nil {
		return false, errors.New("cardworkflow: no delivery recorder")
	}
	return a.Deliveries.Record(ctx, deliveryID)
}

// RecordIntakeRequest carries the full delivery intake record through the
// activity boundary.
type RecordIntakeRequest struct {
	Intake delivery.Intake
}

// RecordIntake writes the delivery's full intake record once and reports
// whether this call created it. A duplicate never rewrites the record.
func (a *Activities) RecordIntake(ctx context.Context, req RecordIntakeRequest) (bool, error) {
	if a.Deliveries == nil {
		return false, errors.New("cardworkflow: no delivery recorder")
	}
	return a.Deliveries.RecordIntake(ctx, req.Intake)
}

// StartRun creates one run for a stage. The idempotency key is the claim plus
// the stage, so a retried activity replays the run it already created instead
// of creating a second one.
func (a *Activities) StartRun(ctx context.Context, req StartRunRequest) (StartRunOutcome, error) {
	if a.Creator == nil {
		return StartRunOutcome{}, errors.New("cardworkflow: no run creator")
	}
	if req.FencingToken != 0 {
		cardKey := req.CardKey
		if cardKey == "" {
			cardKey = req.Card.Key()
		}
		if err := a.verifyFence(ctx, cardKey, req.ClaimID, req.FencingToken); err != nil {
			return StartRunOutcome{}, err
		}
	}
	reference := &runs.ExternalRef{
		Provider: "github",
		Board:    req.Card.Project,
		Item:     req.Card.Item,
	}
	// A child run and the card's own run for the same column are different
	// runs, so the task key is part of the idempotency key. A retried start for
	// one task replays its run instead of starting a second one.
	key := claimStageKey(req.ClaimID, stageScope(req.Stage, req.Attempt))
	if req.TaskKey != "" {
		key = claimStageKey(req.ClaimID, "child-"+stageScope(req.TaskKey, req.Attempt))
	}
	if strings.TrimSpace(req.IdempotencyScope) != "" {
		key = claimStageKey(req.ClaimID, strings.TrimSpace(req.IdempotencyScope))
	}
	var budget *float64
	if req.BudgetUSD > 0 {
		budget = &req.BudgetUSD
	}
	repository, err := a.resolveRunRepository(ctx, req)
	if err != nil {
		return StartRunOutcome{}, err
	}
	request := runcreate.Request{
		WorkspaceID:       req.Card.Workspace,
		ProjectID:         req.Card.Project,
		SpecID:            req.Card.Item,
		Agent:             req.Agent,
		Repository:        repository,
		BudgetUSD:         budget,
		ExternalRef:       reference,
		Stage:             req.Stage,
		Role:              req.Role,
		Parent:            req.Parent,
		ClaimID:           req.ClaimID,
		CardKey:           req.CardKey,
		FencingToken:      req.FencingToken,
		Attempt:           req.Attempt,
		ApprovedBy:        req.ApprovedBy,
		FailureColumn:     req.FailureColumn,
		SuccessColumn:     req.SuccessColumn,
		TargetRunID:       req.TargetRunID,
		TargetCommit:      req.TargetCommit,
		TargetPullRequest: clonePullRequest(req.TargetPullRequest),
		PlanSummary:       req.PlanSummary,
		TaskTitles:        append([]string(nil), req.TaskTitles...),
		BriefDigest:       req.BriefDigest,
		TurnReason:        req.TurnReason,
		RequestedBy:       req.RequestedBy,
		Requester:         requesterFromPrincipal(req.RequestedBy),
		Branch:            req.Branch,
		PRUpdate:          req.PRUpdate,
		PRFeedback:        cloneRunsPRFeedback(req.PRFeedback),
		Feedback:          req.Feedback,
	}
	result, err := a.Creator.Create(ctx, request, key, requestHash(request))
	if err != nil {
		if _, legacy := legacyStartFailureOf(err); legacy {
			// A card recorded before the change holds this payload in its
			// history. Returning it unchanged lets the pre-slice branch read it;
			// a current card treats it as an unknown and asks the key.
			return StartRunOutcome{}, err
		}
		var failure *runcreate.Failure
		if !errors.As(err, &failure) || failure.Unknown {
			// The create said nothing about what exists. The key can: adopt the
			// run it already made, or report an absence only when the key is
			// definitively empty. An error from the key is not evidence of
			// absence, so it is returned as one.
			a.logStartFailure(req, failure, err)
			return a.askTheKey(ctx, request, key, err)
		}
		a.logStartFailure(req, failure, err)
		outcome := StartRunOutcome{RunID: failure.RunID, Reason: failure.Error(), Outcome: failure.Outcome}
		switch {
		case failure.Refused:
			outcome.State = StartRefused
		case failure.RunExists() && failure.MayHaveStarted:
			// The record was kept and the start was never refused: a timeout or
			// a lost response may have been accepted, so a workflow may own the
			// key. Hold, and ask a person rather than handing the money back.
			outcome.State = StartAmbiguous
		case failure.RunExists():
			// Kept after a rejection the cluster answered before accepting the
			// execution: no workflow exists to spend it.
			outcome.State = StartKeptRun
		default:
			outcome.State = StartFailedNoRun
		}
		return outcome, nil
	}
	return StartRunOutcome{
		State:          StartCreated,
		RunID:          result.Creation.Run.ID,
		TimeoutSeconds: result.Creation.Run.TimeoutSeconds,
		Repository:     repository,
	}, nil
}

// resolveRunRepository picks the repository one card-started run works on. A
// pull-request follow-up keeps its feedback repository; a verify run checks
// the target run's repository; every other card starts on the repository of
// its own issue. Empty leaves runcreate to resolve the workspace's single
// repository (or refuse a multi-repository workspace).
func (a *Activities) resolveRunRepository(ctx context.Context, req StartRunRequest) (string, error) {
	if repository := strings.TrimSpace(req.Repository); repository != "" {
		return repository, nil
	}
	if req.PRFeedback != nil {
		if repository := strings.TrimSpace(req.PRFeedback.Repository); repository != "" {
			return repository, nil
		}
	}
	if runID := strings.TrimSpace(req.TargetRunID); runID != "" && a.RunMeta != nil {
		meta, err := a.RunMeta.Get(ctx, runID)
		switch {
		case err == nil && strings.TrimSpace(meta.Repository) != "":
			return strings.TrimSpace(meta.Repository), nil
		case err == nil, errors.Is(err, runmeta.ErrNotFound):
		default:
			return "", err
		}
	}
	if a.Boards == nil {
		return "", nil
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return "", err
	}
	if adapter == nil {
		return "", nil
	}
	reader, ok := adapter.(board.CardReader)
	if !ok {
		return "", nil
	}
	card, err := reader.ReadCard(ctx, itemRef(req.Card))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(card.Repository), nil
}

// logStartFailure records a create the card could not act on, with the facts it
// carried, so a stuck child can be traced without reading the card.
func clonePullRequest(pr *runs.PullRequest) *runs.PullRequest {
	if pr == nil {
		return nil
	}
	copied := *pr
	return &copied
}

func cloneRunsPRFeedback(feedback *runs.PRFeedback) *runs.PRFeedback {
	if feedback == nil {
		return nil
	}
	copied := *feedback
	return &copied
}

// requestHashPRFeedback renders the feedback deterministically for the request
// digest, so two different feedback updates cannot replay each other.
func requestHashPRFeedback(feedback *runs.PRFeedback) string {
	if feedback == nil {
		return ""
	}
	raw, err := json.Marshal(feedback)
	if err != nil {
		return fmt.Sprintf("%+v", *feedback)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// runLater reports whether a is later than b by CreatedAt, then ID.
func runLater(a, b runs.Run) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// VerificationTargetRequest asks for the latest implementing run and its linked
// pull request and head commit.
type VerificationTargetRequest struct {
	Card   CardRef
	RunIDs []string
}

// VerificationTargetResult reports the verify target, or why none exists.
type VerificationTargetResult struct {
	Found        bool
	RunID        string
	TargetCommit string
	PullRequest  *runs.PullRequest
	Reason       string
	MissingHead  bool
}

// ResolveVerificationTarget resolves the latest implementing run and linked PR
// from the runs the card started. A missing head commit is reported as such so
// the workflow posts a fenced refusal and starts no pod.
func (a *Activities) ResolveVerificationTarget(ctx context.Context, req VerificationTargetRequest) (VerificationTargetResult, error) {
	if a.Runs == nil {
		return VerificationTargetResult{Reason: "the run projection is not configured"}, nil
	}
	var latestImplementing, latestLinked, latestComplete *runs.Run
	for _, id := range req.RunIDs {
		if id == "" {
			continue
		}
		run, err := a.Runs.Get(ctx, id)
		if errors.Is(err, runs.ErrNotFound) {
			continue
		}
		if err != nil {
			return VerificationTargetResult{}, err
		}
		if run.Definition.Verify() {
			continue
		}
		copied := run
		if latestImplementing == nil || runLater(copied, *latestImplementing) {
			latestImplementing = &copied
		}
		if run.PullRequest == nil || strings.TrimSpace(run.PullRequest.URL) == "" {
			continue
		}
		linked := copied
		if latestLinked == nil || runLater(linked, *latestLinked) {
			latestLinked = &linked
		}
		if strings.TrimSpace(run.PullRequest.HeadCommit) == "" {
			continue
		}
		complete := copied
		if latestComplete == nil || runLater(complete, *latestComplete) {
			latestComplete = &complete
		}
	}
	if latestComplete != nil {
		return VerificationTargetResult{
			Found:        true,
			RunID:        latestComplete.ID,
			TargetCommit: strings.TrimSpace(latestComplete.PullRequest.HeadCommit),
			PullRequest:  clonePullRequest(latestComplete.PullRequest),
		}, nil
	}
	if latestLinked != nil {
		return VerificationTargetResult{
			RunID:       latestLinked.ID,
			PullRequest: clonePullRequest(latestLinked.PullRequest),
			Reason:      fmt.Sprintf("target run %s has no head commit to verify", latestLinked.ID),
			MissingHead: true,
		}, nil
	}
	if latestImplementing == nil {
		return VerificationTargetResult{Reason: "no implementing run exists for this card"}, nil
	}
	return VerificationTargetResult{
		RunID:  latestImplementing.ID,
		Reason: fmt.Sprintf("target run %s has no linked pull request", latestImplementing.ID),
	}, nil
}

func (a *Activities) logStartFailure(req StartRunRequest, failure *runcreate.Failure, err error) {
	if a.Logger == nil {
		return
	}
	attrs := []any{"claim_id", req.ClaimID, "stage", req.Stage, "task", req.TaskKey, "error", err}
	if failure != nil {
		attrs = append(attrs,
			"refused", failure.Refused, "recorded", failure.Recorded,
			"kept", failure.Kept, "unknown", failure.Unknown)
	}
	a.Logger.Error("card stage could not start a run", attrs...)
}

// askTheKey settles a start the create could not answer by asking the
// idempotency key itself. A run under the key is adopted; a definitive absence
// is reported as one; an error from the key is returned, because an error is
// not evidence that a run is missing.
func (a *Activities) askTheKey(
	ctx context.Context, request runcreate.Request, key string, cause error,
) (StartRunOutcome, error) {
	creation, found, err := a.Creator.Replay(ctx, key, requestHash(request))
	if err != nil {
		return StartRunOutcome{}, fmt.Errorf(
			"%w; the idempotency key %s could not be replayed: %v", cause, key, err)
	}
	if !found {
		return StartRunOutcome{State: StartFailedNoRun, Reason: cause.Error()}, nil
	}
	// The key holds a run. Whether its workflow started is what the card cannot
	// see, so it does not promise an action that may not answer.
	return StartRunOutcome{
		State:          StartAmbiguous,
		RunID:          creation.Run.ID,
		TimeoutSeconds: creation.Run.TimeoutSeconds,
		Reason:         fmt.Sprintf("the create did not answer and key %s holds run %s", key, creation.Run.ID),
	}, nil
}

// StartFailureType is the type a failed start carried before the patch. A card
// recorded then holds that payload in its history, and a replay has to classify
// it the way the worker that recorded it did, so the type stays readable.
const StartFailureType = "child-run-start"

// StartFailureDetails is what a pre-patch failed start told the card about what
// it may have left behind. It is decoded from a replayed history and never
// produced.
type StartFailureDetails struct {
	MayExist bool
	RunID    string
	Reason   string
}

// legacyStartFailureOf reads the classification a pre-patch failed start
// carried on its error.
func legacyStartFailureOf(err error) (StartFailureDetails, bool) {
	var applicationErr *temporal.ApplicationError
	if !errors.As(err, &applicationErr) {
		return StartFailureDetails{}, false
	}
	if applicationErr.Type() != StartFailureType {
		return StartFailureDetails{}, false
	}
	var details StartFailureDetails
	if decodeErr := applicationErr.Details(&details); decodeErr != nil {
		return StartFailureDetails{}, false
	}
	return details, true
}

// ChildStatusRequest asks for one child run's status.
type ChildStatusRequest struct {
	RunID   string
	ClaimID string
	TaskKey string
}

// ChildStatusResult is a child run's status.
type ChildStatusResult struct {
	// Found reports whether the platform still has the run. A run that is gone
	// is not an error: the card holds the reservation and names the run.
	Found    bool
	Status   string
	Terminal bool
	// WindowSeconds is the execution window the run was created with. Only the
	// pre-slice settlement reads it, to replay the deadline it recorded.
	WindowSeconds int
	// Error is the run's terminal error message, bounded for the card record.
	Error string
	// HasPullRequest reports whether the terminal run recorded a pull request.
	// A succeeded follow-up without one is a no-change stop.
	HasPullRequest bool
}

// ChildRunStatus reads one child run's status. It is the same projection the
// public read uses, so the card sees the status a person would.
func (a *Activities) ChildRunStatus(ctx context.Context, req ChildStatusRequest) (ChildStatusResult, error) {
	if a.Runs == nil || req.RunID == "" {
		return ChildStatusResult{}, nil
	}
	run, err := a.Runs.Get(ctx, req.RunID)
	if errors.Is(err, runs.ErrNotFound) {
		return ChildStatusResult{Found: false}, nil
	}
	if err != nil {
		return ChildStatusResult{}, err
	}
	out := ChildStatusResult{
		Found:          true,
		Status:         string(run.Status),
		Terminal:       run.Status.Terminal(),
		WindowSeconds:  run.TimeoutSeconds,
		HasPullRequest: run.PullRequest != nil,
	}
	if run.Error != nil {
		out.Error = strings.TrimSpace(*run.Error)
		if len([]rune(out.Error)) > 300 {
			out.Error = string([]rune(out.Error)[:299]) + "…"
		}
	}
	return out, nil
}

// PriceTurnRequest names the call one turn made, so the proxy's priced row for
// it can be read once it has been written.
type PriceTurnRequest struct {
	RequestID string
	Alias     string
	ClaimID   string
}

// PriceTurnResult reports the priced figure, when the proxy has written it.
type PriceTurnResult struct {
	Found bool
	USD   float64
}

// PriceTurn reads what the proxy booked for one call. The proxy writes the
// spend row a few seconds after it answers, so this runs behind a settle delay
// and waits for the row. Every outcome is advisory: a spend log that is down or
// still empty leaves the turn's record saying its price is not known yet.
func (a *Activities) PriceTurn(ctx context.Context, req PriceTurnRequest) (PriceTurnResult, error) {
	if a.Turns == nil || a.Turns.Keys == nil || req.RequestID == "" {
		return PriceTurnResult{}, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, leaderturn.SpendReadTimeout)
	defer cancel()
	send := litellm.SpendRequest{RequestID: req.RequestID}
	for attempt := 1; ; attempt++ {
		record, err := a.Turns.Keys.Spend(readCtx, send)
		if err != nil {
			// A spend log that answers with an error is not going to answer
			// with a price; waiting again only holds the card open.
			if a.Logger != nil {
				a.Logger.Warn("card could not price a leader turn",
					"claim_id", req.ClaimID, "alias", req.Alias,
					"request_id", req.RequestID, "error", err)
			}
			return PriceTurnResult{}, nil
		}
		if record.Found || attempt >= priceAttempts {
			return PriceTurnResult{Found: record.Found, USD: record.USD}, nil
		}
		select {
		case <-readCtx.Done():
			return PriceTurnResult{}, nil
		case <-time.After(priceInterval):
		}
	}
}

// MirrorPlanRequest asks for one plan version to be rendered on the card.
type MirrorPlanRequest struct {
	Card         CardRef
	Plan         leaderturn.Plan
	Marker       string
	Spend        leaderturn.Spend
	ClaimID      string
	FencingToken int64
}

// MirrorPlanResult reports what the mirror did.
type MirrorPlanResult struct {
	// Outcome is one of MirrorPosted, MirrorSkippedDraft or
	// MirrorSkippedNoBoard.
	Outcome string
	// Detail says why, in a sentence the card's turn log keeps.
	Detail string
}

// LeaderTurn runs one leader turn. It is the leader stage's only activity.
func (a *Activities) LeaderTurn(ctx context.Context, req leaderturn.TurnRequest) (leaderturn.TurnResult, error) {
	if a.Turns == nil {
		return leaderturn.TurnResult{
			Failure: leaderturn.FailureModel,
			Detail:  "the control plane has no leader turn configured",
		}, nil
	}
	return a.Turns.Run(ctx, req)
}

// MirrorPlan renders a validated plan as a card comment. The plan is already
// the workflow's record by the time this runs, so every outcome here is
// advisory: a draft card or a board without a comment path says so instead of
// failing the turn.
//
// The comment carries the plan's version marker, and the board adapter refuses
// to post a comment whose marker is already on the card. A retried activity
// therefore posts the same version once, which is the guarantee the workflow
// itself cannot give.
func (a *Activities) MirrorPlan(ctx context.Context, req MirrorPlanRequest) (MirrorPlanResult, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return MirrorPlanResult{}, err
	}
	if req.Marker == "" {
		return MirrorPlanResult{}, errors.New("cardworkflow: a plan mirror needs its version marker")
	}
	if a.Boards == nil {
		return MirrorPlanResult{
			Outcome: MirrorSkippedNoBoard,
			Detail:  "the workspace has no board resolver, so the plan stays in workflow state",
		}, nil
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return MirrorPlanResult{}, err
	}
	if adapter == nil {
		return MirrorPlanResult{
			Outcome: MirrorSkippedNoBoard,
			Detail:  "the workspace has no board, so the plan stays in workflow state",
		}, nil
	}
	item, err := adapter.Read(ctx, itemRef(req.Card))
	if err != nil {
		return MirrorPlanResult{}, err
	}
	if item.Draft {
		// A draft issue exists only on the project: GitHub has no issue to
		// comment on. The plan is still the card's record, so this is a
		// stated skip rather than a failure or a raw error.
		return MirrorPlanResult{
			Outcome: MirrorSkippedDraft,
			Detail: "the card is a draft issue, which cannot be commented on; " +
				"the plan is recorded in workflow state",
		}, nil
	}
	body := leaderturn.RenderPlan(req.Plan, req.Card.Key(), req.Spend)
	if err := adapter.Comment(ctx, itemRef(req.Card), body, req.Marker); err != nil {
		return MirrorPlanResult{}, err
	}
	return MirrorPlanResult{
		Outcome: MirrorPosted,
		Detail:  fmt.Sprintf("plan v%d posted with marker %s", req.Plan.Version, req.Marker),
	}, nil
}

// CommentNoStage posts one comment for an unconfigured column. The marker is
// the column, so a retry or a repeat event does not post it twice.
func (a *Activities) CommentNoStage(ctx context.Context, req UnconfiguredStageRequest) error {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return err
	}
	if a.Boards == nil {
		return nil
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return err
	}
	if adapter == nil {
		return nil
	}
	marker := "stage-unconfigured:" + req.Column
	body := fmt.Sprintf(
		"No stage is configured for column %q, so this move started nothing. A workspace configures stages in squad.yaml."+
			"\n\n<!-- %s -->",
		req.Column, marker,
	)
	return adapter.Comment(ctx, itemRef(req.Card), body, marker)
}

// GateCommentRequest posts one line of gate or rework commentary. The marker
// makes it idempotent: a retried activity, a redelivered event, or a handoff
// that re-reads the state posts it once.
type GateCommentRequest struct {
	Card         CardRef
	Marker       string
	Body         string
	ClaimID      string
	FencingToken int64
}

// CommentGate posts one comment with a marker the board de-duplicates on.
//
// The marker is part of the body it posts: a board confirms a comment by
// finding the marker in the thread it read back, so a marker that travels only
// as an argument is a comment the board accepts and then reports unconfirmed.
// An HTML comment keeps it invisible to a reader.
func (a *Activities) CommentGate(ctx context.Context, req GateCommentRequest) error {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return err
	}
	if a.Boards == nil {
		return nil
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return err
	}
	if adapter == nil {
		return nil
	}
	body := req.Body + "\n\n<!-- " + req.Marker + " -->"
	return adapter.Comment(ctx, itemRef(req.Card), body, req.Marker)
}

func itemRef(card CardRef) board.ItemRef {
	return board.ItemRef{Board: card.Project, Item: card.Item}
}

// claimStageKey is the Idempotency-Key for one stage of one claim.
func claimStageKey(claimID, stage string) string {
	return claimID + "/" + stage
}

// requestHash is a stable digest of the fields a stage start sets, so two
// different requests cannot replay each other under one key.
func requestHash(req runcreate.Request) string {
	parts := []string{
		req.WorkspaceID,
		req.ProjectID,
		req.SpecID,
		req.Agent,
		req.Stage,
		req.Role,
		req.ClaimID,
		strconv.Itoa(req.Attempt),
		req.TargetRunID,
		req.TargetCommit,
		req.Branch,
		strconv.FormatBool(req.PRUpdate),
		requestHashPRFeedback(req.PRFeedback),
		req.Feedback,
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}
