// Package runcreate is the platform's one run-creation path.
//
// The HTTP handler shapes and authenticates a request; the card workflow calls
// in directly. Both get the same rules: resolve the snapshot and its agent,
// apply the workspace policy, refuse a card from another project, bound a
// coding run, mint the key, store the record, and start the workflow.
package runcreate

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.temporal.io/api/serviceerror"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// defaultSandboxNamespace is where the chart places run Sandboxes.
const defaultSandboxNamespace = "control-plane"

// Deps are the service's collaborators. Every field except Logger is required.
type Deps struct {
	Store      runs.Store
	Projection runs.Projection
	Keys       litellm.Client
	Workflow   runs.Workflow
	Factory    factory.Provider
	// Repositories is the platform-owned workspace-to-repository allowlist.
	Repositories map[string][]string
	// SandboxNamespace is where run Sandboxes live. Empty uses control-plane.
	SandboxNamespace string
	// KeyTTL is the fallback execution window when neither the run nor the
	// workspace policy declares one.
	KeyTTL time.Duration
	// StartupTimeout is the platform's readiness budget.
	StartupTimeout time.Duration
	// PolicyMaxTimeoutSeconds and PolicyMaxBudgetUSD are the platform
	// ceilings. Zero uses the factory defaults.
	PolicyMaxTimeoutSeconds int
	PolicyMaxBudgetUSD      float64
	// RunMeta is the durable, non-secret join record written for a coding run
	// before its workflow starts.
	RunMeta runmeta.Recorder
	// Claims is the durable card claim store. Nil keeps creates working
	// without a database, which is what existing unit tests use.
	Claims cardclaim.Store
	// Decisions is the append-only decision ledger. Nil discards decisions.
	Decisions DecisionStore
	// Metrics publishes queue depth, oldest age, and dispatch wait. Nil records
	// nothing.
	Metrics *metrics.Metrics
	Logger  *slog.Logger
}

// DecisionStore is the ledger seam run creation uses.
type DecisionStore interface {
	Append(ctx context.Context, entry ledger.Entry) (ledger.AppendResult, error)
}

// Service owns run creation. It is safe for concurrent use: creates that share
// an Idempotency-Key serialize on that key, then replay. Different cards and
// repositories create independently, so a workspace may run several coding
// pods at once.
type Service struct {
	deps  Deps
	locks *keyLocks
}

// New returns a service. A nil Logger discards failures the client cannot see.
func New(d Deps) *Service {
	return &Service{
		deps:  d,
		locks: newKeyLocks(),
	}
}

// Request is everything a caller knows before any rule runs. Pointers
// distinguish an omitted optional field from an explicit zero.
type Request struct {
	WorkspaceID    string
	ProjectID      string
	SpecID         string
	Agent          string
	Model          *string
	BudgetUSD      *float64
	TimeoutSeconds *int
	ExternalRef    *runs.ExternalRef
	// Stage, Role, Parent and ClaimID describe a run the card workflow
	// started. They travel on the run record and the workflow input only; the
	// public request body does not accept them.
	Stage   string
	Role    string
	Parent  string
	ClaimID string
	// CardKey and FencingToken are the card claim the run executes under. A
	// card-started run carries the parent token and verifies it; a direct API
	// run with an external_ref and no token acquires the claim as run:<id>.
	CardKey      string
	FencingToken int64
	// Requester is who asked for this run, when known.
	Requester cardclaim.Requester
	// RequestedBy is the resolved principal that asked for this run. A create
	// with neither a card event nor a requester is workspace-attributed with
	// resolution api_request.
	RequestedBy principal.Principal
	// Attempt is the card attempt the run serves, and ApprovedBy is the person
	// who let the card through the gate that unlocked it. Both travel on the
	// run record; empty and zero mean "no gate was crossed".
	Attempt    int
	ApprovedBy string
	// Repository selects one of the workspace's allowed repositories. Empty
	// uses the only allowed repository when the workspace has one; a card
	// passes the repository of its issue, and a direct API create names it
	// when the workspace allows more than one.
	Repository string
	// FailureColumn is the failure column the caller pinned for this run. A
	// card passes the column it will classify the run's failure against, so the
	// run and the card cannot read different values across a publish. Empty
	// resolves the stage's on_failure from the current snapshot, which is what a
	// public create gets.
	FailureColumn string
	// PlanSummary, TaskTitles, BriefDigest and TurnReason are bounded plan
	// context the card workflow copies from CardState at StartRun. They are
	// stored in run metadata from P3 and never appear in the public run read.
	PlanSummary string
	TaskTitles  []string
	BriefDigest string
	TurnReason  string
	// TargetRunID, TargetCommit and TargetPullRequest pin what a verify run
	// checks: the latest implementing run, its exact head commit and its PR.
	TargetRunID       string
	TargetCommit      string
	TargetPullRequest *runs.PullRequest
	// SuccessColumn is the success column the caller pinned for this run.
	SuccessColumn string
	// Branch, PRUpdate and PRFeedback describe a bounded follow-up run a card
	// starts for pull-request feedback. They stay hidden from the public run
	// read and travel on the run record and workflow input.
	Branch     string
	PRUpdate   bool
	PRFeedback *runs.PRFeedback
	// Feedback is bounded review/rework context for a card-started coding run
	// that is not a pull-request follow-up.
	Feedback string
}

// Result is a created or replayed run and the metric label for it.
type Result struct {
	Creation runs.Creation
	Outcome  string
}

// Replay answers what an idempotency key already created. A caller that lost a
// create's answer asks the key instead of guessing whether a run exists.
func (s *Service) Replay(ctx context.Context, idempotencyKey, requestHash string) (runs.Creation, bool, error) {
	return s.deps.Store.Replay(ctx, idempotencyKey, requestHash)
}

// Failure is a create the platform refused or could not finish. Status and
// Problem are the client-facing answer; Outcome is the metric label; Err is
// the cause a handler logs instead of showing.
//
// The facts say what exists, so a caller holding budget never infers it from
// an error type: RunID is the id the create allocated, Recorded says the store
// wrote the record, and Kept says nothing removed it afterwards. A refusal is
// a decision taken before anything was written.
type Failure struct {
	Status  int
	Problem string
	Outcome string
	Err     error

	// RunID is the id the create allocated, when it got that far.
	RunID string
	// Recorded reports that the store wrote the run record.
	Recorded bool
	// Kept reports that a recorded run or its durable join metadata was kept.
	// It is false when a failed start was fully cleaned up: the key was
	// revoked, the record discarded and any run metadata deleted. If metadata
	// deletion fails the run record is gone but the orphaned metadata remains
	// joinable, so Kept stays true.
	Kept bool
	// Refused reports a decision taken before anything was written.
	Refused bool
	// MayHaveStarted reports that a failed start of a recorded run may have
	// been accepted: a timeout or a lost response leaves the workflow possibly
	// running. It is false only when the server rejected the start before it
	// could accept the execution, which is what a caller needs to know before
	// releasing the money a run would spend.
	MayHaveStarted bool
	// Unknown reports a create that could not learn what exists: the store
	// could not say whether the key already holds a run. A caller must not read
	// it as an absence — it holds its reservation and asks the key.
	Unknown bool
}

// RunExists reports whether the failure left a run a caller must settle.
func (f *Failure) RunExists() bool {
	return f != nil && f.Recorded && f.Kept
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return f.Err.Error()
	}
	return f.Problem
}

// Unwrap exposes the cause so a caller can test it with errors.Is.
func (f *Failure) Unwrap() error { return f.Err }

// validateFollowUpRequest bounds the follow-up fields a card workflow supplies.
// Feedback text is untrusted, but no field can choose a repository, branch
// outside the linked run namespace, token or permission.
func validateFollowUpRequest(req Request) string {
	if len([]rune(req.Feedback)) > runs.MaxPRFeedbackRunes {
		return "review feedback exceeds the bound"
	}
	branch := strings.TrimSpace(req.Branch)
	if !req.PRUpdate {
		if branch != "" {
			return "a branch override is allowed only for a pull-request follow-up run"
		}
		if req.PRFeedback != nil {
			return "pull-request feedback requires a pull-request follow-up run"
		}
		return ""
	}
	if !runs.ValidRunBranch(branch) {
		return "a pull-request follow-up branch must be a linked agentarch/run-* branch"
	}
	feedback := req.PRFeedback
	if feedback == nil {
		return "a pull-request follow-up requires bounded pull-request feedback"
	}
	switch feedback.Source {
	case runs.FeedbackSourceCheckRun, runs.FeedbackSourceReviewChangesReq, runs.FeedbackSourceRework, runs.FeedbackSourceSpecialist:
	default:
		return "a pull-request follow-up has an unsupported feedback source"
	}
	if !runs.ValidRunBranch(feedback.Branch) || strings.TrimSpace(feedback.Branch) != branch {
		return "pull-request feedback branch must match the linked agentarch/run-* follow-up branch"
	}
	if strings.TrimSpace(feedback.Repository) == "" || feedback.PullRequestNumber <= 0 || strings.TrimSpace(feedback.HeadSHA) == "" {
		return "pull-request feedback requires a repository, pull request number and head commit"
	}
	for name, value := range map[string]string{
		"repository":       feedback.Repository,
		"head_sha":         feedback.HeadSHA,
		"check_name":       feedback.CheckName,
		"check_conclusion": feedback.CheckConclusion,
		"check_app":        feedback.CheckApp,
		"check_app_slug":   feedback.CheckAppSlug,
		"check_app_name":   feedback.CheckAppName,
		"check_suite_app":  feedback.CheckSuiteApp,
		"check_suite_slug": feedback.CheckSuiteAppSlug,
		"check_suite_name": feedback.CheckSuiteAppName,
		"review_state":     feedback.ReviewState,
		"reviewer":         feedback.Reviewer,
		"actor":            feedback.Actor,
		"actor_type":       feedback.ActorType,
		"original_id":      feedback.OriginalRunID,
	} {
		if len([]rune(value)) > runs.MaxPRFeedbackFieldRunes {
			return "pull-request feedback field " + name + " exceeds the bound"
		}
	}
	if strings.TrimSpace(feedback.OriginalRunID) != "" &&
		branch != runs.RunBranchPrefix+strings.TrimSpace(feedback.OriginalRunID) {
		return "pull-request follow-up branch must name the linked original run"
	}
	if feedback.Source != runs.FeedbackSourceRework && (feedback.Number < 1 || feedback.Number > 3) {
		return "pull-request follow-up number must be between 1 and 3"
	}
	if len([]rune(feedback.Text)) > runs.MaxPRFeedbackRunes {
		return "pull-request feedback text exceeds the bound"
	}
	if len([]rune(req.Feedback)) > runs.MaxPRFeedbackRunes {
		return "review feedback exceeds the bound"
	}
	return ""
}

// Create makes the idempotency decision, resolves the definition, applies the
// policy, mints the key, stores the record, writes the coding run's durable
// metadata, and starts the workflow. A replayed creation starts nothing; it
// only ensures the metadata record exists.
func (s *Service) Create(ctx context.Context, req Request, idempotencyKey, requestHash string) (Result, error) {
	// Serialize the create and start of one Idempotency-Key, then answer a
	// replay before anything reads the factory. A replay is not a new create:
	// the stored body must come back even if the agent it named has since been
	// removed or renamed by its team.
	unlock := s.locks.lock(idempotencyKey)
	defer unlock()
	if locker, ok := s.deps.Store.(runs.Locker); ok {
		lease, err := locker.LockCreate(ctx, idempotencyKey)
		if err != nil {
			s.logError("acquire create lock failed", err)
			return Result{}, &Failure{
				Status:  500,
				Problem: "could not create the run",
				Outcome: "error",
				Err:     err,
				// The lock failure happened before the store could say whether
				// this key already holds a run, which is not an absence.
				Unknown: true,
			}
		}
		defer lease.Release()
	}

	creation, found, err := s.deps.Store.Replay(ctx, idempotencyKey, requestHash)
	if err != nil {
		if errors.Is(err, runs.ErrIdempotencyConflict) {
			return Result{}, &Failure{
				Status:  409,
				Problem: "Idempotency-Key was already used with a different request body",
				Outcome: "conflict",
				Err:     err,
				// Nothing was written for this request: the key belongs to
				// another body.
				Refused: true,
			}
		}
		s.logError("read idempotency outcome failed", err)
		return Result{}, &Failure{
			Status:  500,
			Problem: "could not create the run",
			Outcome: "error",
			Err:     err,
			// The store could not say whether this key already holds a run, so
			// this is not an absence: a caller holding budget must ask the key
			// rather than hand the money back.
			Unknown: true,
		}
	}
	if found {
		// A replay must leave the same join record a first create wrote. The
		// record is create-only, so ensuring it is one idempotent write: a
		// present record is a duplicate, a pruned or lost one is healed.
		if runNeedsMeta(creation.Run) {
			if err := s.ensureRunMeta(ctx, creation.Run, ""); err != nil {
				s.logErrorArgs("record replayed run metadata failed", err, "run_id", creation.Run.ID)
				return Result{}, &Failure{
					Status:   500,
					Problem:  "could not record the run metadata",
					Outcome:  "error",
					Err:      err,
					RunID:    creation.Run.ID,
					Recorded: true,
					Kept:     true,
				}
			}
		}
		return Result{Creation: creation, Outcome: "replayed"}, nil
	}

	if problem := validateFollowUpRequest(req); problem != "" {
		return Result{}, &Failure{
			Status:  422,
			Problem: problem,
			Outcome: "invalid",
			Refused: true,
		}
	}

	// A genuinely new create resolves the agent before a key is minted or a
	// run is stored: a missing snapshot or an unknown agent rejects the create
	// with the object and name in the problem, and no pod is ever created.
	resolved, err := s.resolveAgent(ctx, req)
	if err != nil {
		var declined *rejection
		var missing *factory.PreflightError
		switch {
		case errors.As(err, &declined), errors.As(err, &missing), errors.Is(err, factory.ErrNotConfigured):
			return Result{}, &Failure{
				Status:  422,
				Problem: err.Error(),
				Outcome: "invalid",
				Err:     err,
				Refused: true,
			}
		default:
			s.logErrorArgs("resolve run agent failed", err,
				"workspace_id", req.WorkspaceID, "agent", req.Agent)
			return Result{}, &Failure{
				Status:  500,
				Problem: "could not resolve the agent definition",
				Outcome: "error",
				Err:     err,
			}
		}
	}
	if req.PRUpdate && resolved.kind != "coding" {
		return Result{}, &Failure{
			Status:   422,
			Problem:  "pull-request follow-ups require a coding agent",
			Outcome:  "invalid",
			Refused:  true,
			Recorded: false,
			Kept:     false,
		}
	}

	// The workspace policy bounds this run. The effective values are computed
	// once, here, so the record, the start request, and the key's cap cannot
	// disagree.
	plan, err := computePolicy(
		req.WorkspaceID, resolved.policy, req, s.deps.KeyTTL,
		policyCeilings{
			TimeoutSeconds: s.deps.PolicyMaxTimeoutSeconds,
			BudgetUSD:      s.deps.PolicyMaxBudgetUSD,
		},
		resolved.maxExecutionSeconds,
	)
	if err != nil {
		var refused *policyRefusal
		if !errors.As(err, &refused) {
			s.logErrorArgs("resolve run policy failed", err, "workspace_id", req.WorkspaceID)
			return Result{}, &Failure{
				Status:  500,
				Problem: "could not resolve the workspace policy",
				Outcome: "error",
				Err:     err,
			}
		}
		if s.deps.Logger != nil {
			s.deps.Logger.Warn("run create refused by workspace policy",
				"workspace_id", req.WorkspaceID,
				"field", refused.field,
				"requested", refused.requested,
				"allowed", refused.allowed,
			)
		}
		return Result{}, &Failure{
			Status:  422,
			Problem: refused.problem,
			Outcome: "policy_rejected",
			Err:     err,
			Refused: true,
		}
	}

	// A run's card must belong to the project the workspace is configured for.
	// Checking here, before a key is minted and before any pod exists, turns a
	// handoff-time surprise into a create-time refusal.
	if req.ExternalRef != nil {
		switch {
		case resolved.board == nil:
			return Result{}, &Failure{
				Status: 422,
				Problem: fmt.Sprintf(
					"workspace %q has no board configuration; add board: to factory.yaml or omit external_ref",
					req.WorkspaceID,
				),
				Outcome: "invalid",
				Refused: true,
			}
		case resolved.board.ProjectNumber != req.ExternalRef.Board:
			return Result{}, &Failure{
				Status: 422,
				Problem: fmt.Sprintf(
					"card %s belongs to project %s, but workspace %q is configured for project %s",
					req.ExternalRef.Item, req.ExternalRef.Board, req.WorkspaceID, resolved.board.ProjectNumber,
				),
				Outcome: "invalid",
				Refused: true,
			}
		}
	}

	id, err := newID()
	if err != nil {
		s.logError("allocate a run id failed", err)
		return Result{}, &Failure{
			Status:  500,
			Problem: "could not allocate a run id",
			Outcome: "error",
			Err:     err,
		}
	}

	now := time.Now().UTC()

	requestedBy := req.RequestedBy
	if requestedBy.IsZero() && req.Requester.Kind != "" {
		requestedBy = principal.Principal{
			Kind: req.Requester.Kind, ID: req.Requester.ID, Login: req.Requester.Login,
			ActorType: req.Requester.ActorType, Resolution: req.Requester.Resolution,
		}
	}
	if requestedBy.IsZero() {
		requestedBy = principal.APIRequest(req.WorkspaceID)
	}
	req.RequestedBy = requestedBy

	// The card claim fences this create. A card-started run verifies the
	// parent token before anything is minted or stored; a direct run with an
	// external_ref acquires the claim as its own holder or is refused with
	// 409 card_claimed, before a key is minted or a record written.
	cardKey := strings.TrimSpace(req.CardKey)
	if cardKey == "" && req.ExternalRef != nil && req.ExternalRef.Provider == "github" {
		cardKey = cardref.Ref{Workspace: req.WorkspaceID, Project: req.ExternalRef.Board, Item: req.ExternalRef.Item}.Key()
	}
	cardStarted := strings.TrimSpace(req.ClaimID) != "" || req.FencingToken != 0
	directClaim := false
	claimToken := req.FencingToken
	if s.deps.Claims != nil && cardKey != "" {
		if cardStarted {
			claimID := strings.TrimSpace(req.ClaimID)
			if claimID == "" {
				claimID = cardKey
			}
			_, err := s.deps.Claims.Verify(ctx, cardclaim.VerifyRequest{
				CardKey:      cardKey,
				ClaimID:      claimID,
				Holder:       &cardclaim.Holder{Kind: "card", ID: claimID},
				FencingToken: req.FencingToken,
			})
			if err != nil {
				if errors.Is(err, cardclaim.ErrStale) || errors.Is(err, cardclaim.ErrNotFound) ||
					errors.Is(err, cardclaim.ErrInvalid) {
					return Result{}, &Failure{
						Status:  409,
						Problem: "card_claim_stale: the card claim token is stale",
						Outcome: "card_claim_stale",
						Err:     err,
						Refused: true,
					}
				}
				s.logErrorArgs("verify card claim before run create failed", err, "card_key", cardKey)
				return Result{}, &Failure{
					Status:  500,
					Problem: "could not verify the card claim",
					Outcome: "error",
					Err:     err,
				}
			}
		} else if req.ExternalRef != nil {
			lease := plan.Timeout + s.deps.StartupTimeout + time.Hour
			if lease < time.Hour {
				lease = time.Hour
			}
			requester := req.Requester
			if requester.Kind == "" {
				requester = cardclaim.Requester{
					Kind:       requestedBy.Kind,
					ID:         requestedBy.ID,
					Login:      requestedBy.Login,
					ActorType:  requestedBy.ActorType,
					Resolution: requestedBy.Resolution,
				}
			}
			acquired, err := s.deps.Claims.Acquire(ctx, cardclaim.AcquireRequest{
				Card:      cardref.Ref{Workspace: req.WorkspaceID, Project: req.ExternalRef.Board, Item: req.ExternalRef.Item},
				Provider:  req.ExternalRef.Provider,
				ClaimID:   cardKey,
				Holder:    cardclaim.Holder{Kind: "run", ID: id},
				Requester: requester,
				Lease:     lease,
			})
			if err != nil {
				var held cardclaim.HeldError
				if errors.As(err, &held) || errors.Is(err, cardclaim.ErrHeld) {
					holder := ""
					if !held.Claim.Holder.IsZero() {
						holder = held.Claim.Holder.String()
					}
					problem := fmt.Sprintf("card_claimed: card %s is claimed by %s", cardKey, holder)
					if holder == "" {
						problem = fmt.Sprintf("card_claimed: card %s is already claimed", cardKey)
					}
					return Result{}, &Failure{
						Status:  409,
						Problem: problem,
						Outcome: "card_claimed",
						Err:     err,
						Refused: true,
					}
				}
				s.logErrorArgs("acquire card claim failed", err, "card_key", cardKey)
				return Result{}, &Failure{
					Status:  500,
					Problem: "could not acquire the card claim",
					Outcome: "error",
					Err:     err,
				}
			}
			directClaim = true
			claimToken = acquired.FencingToken
			if acquired.ClaimID != "" {
				req.ClaimID = acquired.ClaimID
			} else {
				req.ClaimID = cardKey
			}
			req.Requester = requester
		}
	}
	releaseDirectClaim := func(cleanupCtx context.Context) {
		if !directClaim || s.deps.Claims == nil || claimToken == 0 {
			return
		}
		claimID := req.ClaimID
		if claimID == "" {
			claimID = cardKey
		}
		_, _ = s.deps.Claims.Release(cleanupCtx, cardclaim.ReleaseRequest{
			CardKey:      cardKey,
			ClaimID:      claimID,
			Holder:       cardclaim.Holder{Kind: "run", ID: id},
			FencingToken: claimToken,
		})
	}

	run := runs.Run{
		ID:          id,
		WorkspaceID: req.WorkspaceID,
		Repository:  resolved.repository,
		ProjectID:   req.ProjectID,
		SpecID:      req.SpecID,
		Agent:       req.Agent,
		Model:       resolved.model,
		Status:      runs.StatusPending,
		KeyAlias:    "run-" + id,
		ExternalRef: req.ExternalRef,
		// The effective policy values travel with the run, so a read shows the
		// execution window and cap the run actually got.
		TimeoutSeconds: plan.TimeoutSeconds,
		BudgetUSD:      plan.BudgetUSD,
		// The resolved snapshot and the model decision travel with the run, so
		// a read shows which definition produced it and whether the request
		// overrode the agent's default.
		ConfigVersion: resolved.version,
		ConfigSource:  configSource(resolved.provenance),
		ModelSource:   resolved.modelSource,
		Compute:       resolved.compute,
		Definition:    resolved.definition,
		// The adapter names the Sandbox and its pod run-<id>.
		PodName:           "run-" + id,
		CreatedAt:         now,
		UpdatedAt:         now,
		Stage:             req.Stage,
		Role:              req.Role,
		Parent:            req.Parent,
		ClaimID:           req.ClaimID,
		Attempt:           req.Attempt,
		ApprovedBy:        req.ApprovedBy,
		RequestedBy:       req.RequestedBy,
		Lessons:           append([]lesson.LessonRef(nil), resolved.lessonRefs...),
		TargetRunID:       req.TargetRunID,
		TargetCommit:      req.TargetCommit,
		TargetPullRequest: clonePullRequest(req.TargetPullRequest),
		// Bounded plan context is stored in run metadata from P3; the fields
		// stay hidden from the public run read.
		PlanSummary: req.PlanSummary,
		TaskTitles:  append([]string(nil), req.TaskTitles...),
		BriefDigest: req.BriefDigest,
		TurnReason:  req.TurnReason,
		Branch:      req.Branch,
		PRUpdate:    req.PRUpdate,
		PRFeedback:  clonePRFeedback(req.PRFeedback),
		Feedback:    req.Feedback,
	}

	// The key is minted before the pod exists, so it gets the Sandbox lifetime
	// plus a minute for the revoke to authenticate after the pod's deadline. A
	// workspace approval gate holds the run before CreateRun, so the key's
	// lifetime also includes that window.
	keyDuration := runs.KeyLifetime(s.deps.StartupTimeout, plan.Timeout)
	if plan.ApprovalTimeout > 0 {
		keyDuration = runs.KeyLifetimeWithApproval(
			s.deps.StartupTimeout, plan.Timeout, plan.ApprovalTimeout,
		)
	}

	maxRuns, maxPerRepository, reservedVerify := resolved.policy.ConcurrencyLimits()
	createCtx := ctx
	if limits := (runs.ConcurrencyLimits{
		MaxRuns: maxRuns, MaxRunsPerRepository: maxPerRepository, ReservedVerifyRuns: reservedVerify,
	}); limits.Enabled() {
		createCtx = runs.WithConcurrencyLimits(ctx, limits)
	}

	var mintedKey string
	creation, err = s.deps.Store.Create(
		createCtx,
		run,
		idempotencyKey,
		requestHash,
		func(ctx context.Context) (string, error) {
			generated, err := s.deps.Keys.Generate(ctx, litellm.GenerateRequest{
				Alias:     run.KeyAlias,
				UserID:    run.RequestedBy.UserID(run.WorkspaceID),
				Models:    []string{run.Model},
				MaxBudget: run.BudgetUSD,
				Duration:  keyDuration,
			})
			if err != nil {
				return "", err
			}
			mintedKey = generated.Key
			return generated.Key, nil
		},
	)
	if errors.Is(err, runs.ErrIdempotencyConflict) {
		return Result{}, &Failure{
			Status:  409,
			Problem: "Idempotency-Key was already used with a different request body",
			Outcome: "conflict",
			Err:     err,
			// The store already held a different run under this id, so the
			// run it returned is not this request's: no id to report.
			Refused: true,
		}
	}
	var limitErr *runs.ConcurrencyLimitError
	if errors.As(err, &limitErr) {
		if mintedKey != "" && !creation.Stored {
			if deleteErr := s.deps.Keys.Delete(context.WithoutCancel(ctx), mintedKey); deleteErr != nil {
				s.logErrorArgs("revoke key after concurrency refusal failed", deleteErr, "run_id", run.ID)
			}
		}
		mintedKey = ""
		queueStore, queueOK := s.deps.Store.(runs.QueueStore)
		if !queueOK {
			releaseDirectClaim(context.WithoutCancel(ctx))
			return Result{}, &Failure{
				Status:   409,
				Problem:  limitErr.Error(),
				Outcome:  limitErr.Outcome(),
				Err:      err,
				Refused:  true,
				Recorded: false,
				Kept:     false,
			}
		}
		namespace := s.deps.SandboxNamespace
		if namespace == "" {
			namespace = defaultSandboxNamespace
		}
		queuedRun := run
		queuedRun.Status = runs.StatusQueued
		queuedRun.UpdatedAt = time.Now().UTC()
		queuedRun.Queued = &runs.QueuedDispatch{
			Namespace:       namespace,
			Timeout:         plan.Timeout,
			Board:           resolved.boardConfigPinned(req.Stage, req.FailureColumn, req.SuccessColumn),
			HumanColumns:    resolved.humanColumns(),
			RequiredChecks:  append([]string(nil), resolved.requiredChecks...),
			ApprovalTimeout: plan.ApprovalTimeout,
			SkillsConfigMap: resolved.skillsConfigMap,
			MCPServers:      resolved.mcpServers,
			Lessons:         append([]lesson.Selected(nil), resolved.lessons...),
			CardKey:         cardKey,
			FencingToken:    claimToken,
			KeyDuration:     keyDuration,
			Concurrency: runs.ConcurrencyLimits{
				MaxRuns: maxRuns, MaxRunsPerRepository: maxPerRepository, ReservedVerifyRuns: reservedVerify,
			},
		}
		creation, err = queueStore.Queue(ctx, queuedRun, idempotencyKey, requestHash)
		if err != nil {
			releaseDirectClaim(context.WithoutCancel(ctx))
			if errors.Is(err, runs.ErrIdempotencyConflict) {
				return Result{}, &Failure{
					Status:  409,
					Problem: "Idempotency-Key was already used with a different request body",
					Outcome: "conflict",
					Err:     err,
					Refused: true,
				}
			}
			s.logErrorArgs("queue run after concurrency limit failed", err, "run_id", run.ID)
			return Result{}, &Failure{
				Status:   500,
				Problem:  "could not queue the run",
				Outcome:  "error",
				Err:      err,
				Recorded: false,
				Kept:     false,
			}
		}
		run = creation.Run
	}
	if err != nil {
		if mintedKey != "" && !creation.Stored {
			if deleteErr := s.deps.Keys.Delete(context.WithoutCancel(ctx), mintedKey); deleteErr != nil {
				s.logErrorArgs("revoke key after failed run persistence failed", deleteErr, "run_id", run.ID)
			}
		}
		s.logErrorArgs("create run failed", err, "run_id", run.ID)
		releaseDirectClaim(context.WithoutCancel(ctx))
		return Result{}, &Failure{
			Status:  500,
			Problem: "could not create the run",
			Outcome: "error",
			Err:     err,
			// The id is reported for a log line, and Recorded is what the
			// caller acts on: the store says whether its write landed, and a
			// store that minted a key but failed the write left no run.
			RunID:    run.ID,
			Recorded: creation.Stored,
			Kept:     creation.Stored,
		}
	}

	// Link the run under the card claim. The claim transaction enforces the
	// card's live-run limit; a refusal cleans the run up before any workflow
	// starts, so no pod and no execution can spend it.
	if s.deps.Claims != nil && cardKey != "" {
		limit := 0
		if resolved.squad != nil {
			limit = resolved.squad.Limits.MaxConcurrency
		}
		linkClaimID := strings.TrimSpace(req.ClaimID)
		if linkClaimID == "" {
			linkClaimID = cardKey
		}
		if _, err := s.deps.Claims.LinkRun(ctx, cardclaim.RunLink{
			RunID:        creation.Run.ID,
			CardKey:      cardKey,
			ClaimID:      linkClaimID,
			FencingToken: claimToken,
			Stage:        req.Stage,
			Role:         req.Role,
			Kind:         resolved.kind,
		}, limit); err != nil {
			switch {
			case errors.Is(err, cardclaim.ErrConcurrency):
				if !creation.Replayed {
					_ = s.cleanupFailedStart(context.WithoutCancel(ctx), creation, idempotencyKey)
				}
				releaseDirectClaim(context.WithoutCancel(ctx))
				return Result{}, &Failure{
					Status:   409,
					Problem:  fmt.Sprintf("card_concurrency_limit: card %s already has its maximum of %d live runs", cardKey, limit),
					Outcome:  "card_concurrency_limit",
					Err:      err,
					Recorded: creation.Stored,
					Kept:     false,
					Refused:  true,
				}
			case errors.Is(err, cardclaim.ErrStale), errors.Is(err, cardclaim.ErrNotFound), errors.Is(err, cardclaim.ErrInvalid):
				if !creation.Replayed {
					_ = s.cleanupFailedStart(context.WithoutCancel(ctx), creation, idempotencyKey)
				}
				releaseDirectClaim(context.WithoutCancel(ctx))
				return Result{}, &Failure{
					Status:  409,
					Problem: "card_claim_stale: the card claim token is stale",
					Outcome: "card_claim_stale",
					Err:     err,
					Refused: true,
				}
			default:
				s.logErrorArgs("link run to card claim failed", err, "run_id", creation.Run.ID, "card_key", cardKey)
				if !creation.Replayed {
					_ = s.cleanupFailedStart(context.WithoutCancel(ctx), creation, idempotencyKey)
				}
				releaseDirectClaim(context.WithoutCancel(ctx))
				return Result{}, &Failure{
					Status:   500,
					Problem:  "could not link the run to its card claim",
					Outcome:  "error",
					Err:      err,
					Recorded: creation.Stored,
				}
			}
		}
	}

	// Every newly created run records its started decision, including a
	// direct API run with no card. The entry carries the authenticated
	// caller's actor fields when the create supplied a verified principal.
	if !creation.Replayed {
		if err := s.recordRunStarted(ctx, req, creation.Run, cardKey, resolved.kind); err != nil {
			kept := s.cleanupFailedStart(context.WithoutCancel(ctx), creation, idempotencyKey)
			s.endFailedClaimRun(context.WithoutCancel(ctx), creation.Run.ID)
			releaseDirectClaim(context.WithoutCancel(ctx))
			s.logErrorArgs("record run start decision failed", err, "run_id", creation.Run.ID)
			return Result{}, &Failure{
				Status:   500,
				Problem:  "could not record the run start decision",
				Outcome:  "start_failed",
				Err:      err,
				RunID:    creation.Run.ID,
				Recorded: true,
				Kept:     kept,
			}
		}
	}

	if creation.Replayed {
		// A store that decided the key was already handled (a race outside
		// this service's lock) still ensures the join record exists, but it
		// must never clean up the run the first create owns.
		if runNeedsMeta(creation.Run) {
			if err := s.ensureRunMeta(ctx, creation.Run, resolved.repository); err != nil {
				s.logErrorArgs("record replayed run metadata failed", err, "run_id", creation.Run.ID)
				return Result{}, &Failure{
					Status:   500,
					Problem:  "could not record the run metadata",
					Outcome:  "error",
					Err:      err,
					RunID:    creation.Run.ID,
					Recorded: true,
					Kept:     true,
				}
			}
		}
		return Result{Creation: creation, Outcome: "replayed"}, nil
	}

	if !creation.Replayed {
		// The durable join record is written after the store accepted the run
		// and before any workflow can start. A pull-request delivery can
		// therefore only ever join a run that exists, and a metadata failure
		// is cleaned up with the same facts as a failed start.
		if runNeedsMeta(creation.Run) {
			if err := s.ensureRunMeta(ctx, creation.Run, resolved.repository); err != nil {
				kept := s.cleanupFailedStart(context.WithoutCancel(ctx), creation, idempotencyKey)
				s.endFailedClaimRun(ctx, creation.Run.ID)
				releaseDirectClaim(context.WithoutCancel(ctx))
				s.logErrorArgs("record run metadata failed", err, "run_id", creation.Run.ID)
				return Result{}, &Failure{
					Status:   500,
					Problem:  "could not record the run metadata",
					Outcome:  "start_failed",
					Err:      err,
					RunID:    creation.Run.ID,
					Recorded: true,
					Kept:     kept,
				}
			}
		}
		namespace := s.deps.SandboxNamespace
		if namespace == "" {
			namespace = defaultSandboxNamespace
		}
		if creation.Run.Status != runs.StatusQueued {
			if err := s.deps.Workflow.Start(ctx, runs.StartRequest{
				Run:             creation.Run,
				Namespace:       namespace,
				Timeout:         plan.Timeout,
				ApprovalTimeout: plan.ApprovalTimeout,
				Board:           resolved.boardConfigPinned(req.Stage, req.FailureColumn, req.SuccessColumn),
				HumanColumns:    resolved.humanColumns(),
				RequiredChecks:  append([]string(nil), resolved.requiredChecks...),
				SkillsConfigMap: resolved.skillsConfigMap,
				MCPServers:      resolved.mcpServers,
				Repository:      resolved.repository,
				Lessons:         append([]lesson.Selected(nil), resolved.lessons...),
				CardKey:         cardKey,
				FencingToken:    claimToken,
				Branch:          req.Branch,
				PRUpdate:        req.PRUpdate,
				PRFeedback:      clonePRFeedback(req.PRFeedback),
				Feedback:        req.Feedback,
			}); err != nil {
				kept := s.cleanupFailedStart(context.WithoutCancel(ctx), creation, idempotencyKey)
				s.endFailedClaimRun(ctx, creation.Run.ID)
				releaseDirectClaim(context.WithoutCancel(ctx))
				s.logErrorArgs("start run workflow failed", err, "run_id", creation.Run.ID)
				return Result{}, &Failure{
					Status:   500,
					Problem:  "could not start the run workflow",
					Outcome:  "start_failed",
					Err:      err,
					RunID:    creation.Run.ID,
					Recorded: true,
					Kept:     kept,
					// A rejection the server answered before accepting the
					// execution proves nothing is running; a timeout or a lost
					// response does not, and the workflow may own the key.
					MayHaveStarted: !startRejected(err),
				}
			}
		}
	}

	outcome := "created"
	if creation.Replayed {
		outcome = "replayed"
	} else if creation.Run.Status == runs.StatusQueued {
		outcome = "queued"
	}
	return Result{Creation: creation, Outcome: outcome}, nil
}

// endFailedClaimRun marks the claim run ended on a failed start cleanup.
func (s *Service) endFailedClaimRun(ctx context.Context, runID string) {
	if s.deps.Claims == nil || runID == "" {
		return
	}
	_ = s.deps.Claims.EndRun(context.WithoutCancel(ctx), runID)
}

// recordRunStarted writes the deterministic stage_started and run_started
// decisions for a newly created run. A retried create is a no-op under the
// same ids and content.
func (s *Service) recordRunStarted(ctx context.Context, req Request, run runs.Run, cardKey, kind string) error {
	if s.deps.Decisions == nil {
		return nil
	}
	now := run.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	actor := req.Requester
	if req.RequestedBy.Kind != "" || req.RequestedBy.ID != "" {
		actor = cardclaim.Requester{
			Kind:       req.RequestedBy.Kind,
			ID:         req.RequestedBy.ID,
			Login:      req.RequestedBy.Login,
			ActorType:  req.RequestedBy.ActorType,
			Resolution: req.RequestedBy.Resolution,
		}
	}
	project, item := "", ""
	if run.ExternalRef != nil {
		project, item = run.ExternalRef.Board, run.ExternalRef.Item
	}
	if run.Stage != "" {
		stageID := fmt.Sprintf("stage:%s:%s:%d:started", cardKey, run.Stage, run.Attempt)
		if strings.TrimSpace(cardKey) == "" {
			// Cardless specialist runs share the stage name, so their identity
			// is the run id rather than an empty card key.
			stageID = fmt.Sprintf("stage:run:%s:started", run.ID)
		}
		if _, err := s.deps.Decisions.Append(ctx, ledger.Entry{
			ID:              stageID,
			Kind:            "stage_started",
			OccurredAt:      now,
			CardKey:         cardKey,
			CardProject:     project,
			CardItem:        item,
			RunID:           run.ID,
			ActorKind:       actor.Kind,
			ActorID:         actor.ID,
			ActorLogin:      actor.Login,
			ActorType:       actor.ActorType,
			ActorResolution: actor.Resolution,
			Outcome:         map[string]any{"stage": run.Stage, "role": run.Role, "attempt": run.Attempt, "kind": kind},
			SourceRunID:     run.ID,
		}); err != nil {
			return fmt.Errorf("record stage_started decision for run %s: %w", run.ID, err)
		}
	}
	if _, err := s.deps.Decisions.Append(ctx, ledger.Entry{
		ID:              fmt.Sprintf("run:%s:started", run.ID),
		Kind:            "run_started",
		OccurredAt:      now,
		CardKey:         cardKey,
		CardProject:     project,
		CardItem:        item,
		RunID:           run.ID,
		ActorKind:       actor.Kind,
		ActorID:         actor.ID,
		ActorLogin:      actor.Login,
		ActorType:       actor.ActorType,
		ActorResolution: actor.Resolution,
		Outcome:         map[string]any{"agent": run.Agent, "stage": run.Stage, "attempt": run.Attempt, "kind": kind},
		SourceRunID:     run.ID,
	}); err != nil {
		return fmt.Errorf("record run_started decision for run %s: %w", run.ID, err)
	}
	return nil
}

// cleanupFailedStart revokes the key of a stored run whose start could not
// finish. Only when the key is gone is the record discarded, so an
// unrecoverable key stays discoverable. The returned kept fact tells the
// caller whether a run or its durable join metadata remains that it must
// settle: if the coding run's metadata cannot be deleted, kept stays true even
// after the store record and key are gone, because a later pull delivery could
// still join the orphaned metadata.
func (s *Service) cleanupFailedStart(ctx context.Context, creation runs.Creation, idempotencyKey string) bool {
	// The failure is the response; a cleanup failure cannot be reported on
	// top of it, so the key's audit trail and the logs are the record.
	cleanupCtx := context.WithoutCancel(ctx)
	kept := true
	if creation.Key == "" {
		// A queued run was stored without a key, so there is nothing to
		// revoke before discarding its record.
		if discardErr := s.deps.Store.Discard(cleanupCtx, creation.Run.ID, idempotencyKey); discardErr != nil {
			s.logErrorArgs("discard queued run record after a failed create failed",
				discardErr, "run_id", creation.Run.ID)
			return true
		}
		kept = false
		if runNeedsMeta(creation.Run) {
			if deleter, ok := s.deps.RunMeta.(runMetaDeleter); ok {
				if deleteErr := deleter.Delete(cleanupCtx, creation.Run.ID); deleteErr != nil {
					kept = true
					s.logErrorArgs("delete run metadata after a failed create failed",
						deleteErr, "run_id", creation.Run.ID)
				}
			} else if s.deps.RunMeta != nil {
				kept = true
				s.logErrorArgs("delete run metadata after a failed create failed",
					errors.New("run metadata recorder does not support Delete"), "run_id", creation.Run.ID)
			}
		}
		return kept
	}
	if revokeErr := s.deps.Keys.Delete(cleanupCtx, creation.Key); revokeErr == nil {
		if discardErr := s.deps.Store.Discard(cleanupCtx, creation.Run.ID, idempotencyKey); discardErr == nil {
			kept = false
			if runNeedsMeta(creation.Run) {
				if deleter, ok := s.deps.RunMeta.(runMetaDeleter); ok {
					if deleteErr := deleter.Delete(cleanupCtx, creation.Run.ID); deleteErr != nil {
						kept = true
						s.logErrorArgs("delete run metadata after a failed start failed",
							deleteErr, "run_id", creation.Run.ID)
					}
				} else if s.deps.RunMeta != nil {
					kept = true
					s.logErrorArgs("delete run metadata after a failed start failed",
						errors.New("run metadata recorder does not support Delete"), "run_id", creation.Run.ID)
				}
			}
		} else {
			s.logErrorArgs("discard run record after a failed start failed",
				discardErr, "run_id", creation.Run.ID)
		}
	} else {
		_ = s.deps.Store.ReleaseIdempotency(cleanupCtx, creation.Run.ID, idempotencyKey)
	}
	return kept
}

type runMetaDeleter interface {
	Delete(ctx context.Context, runID string) error
}

// runNeedsMeta reports whether the run writes create-only metadata. Coding
// and verification runs both do: verification pins its target there.
func runNeedsMeta(run runs.Run) bool {
	return run.Definition.Coding() || run.Definition.Verify()
}

func clonePullRequest(pr *runs.PullRequest) *runs.PullRequest {
	if pr == nil {
		return nil
	}
	copied := *pr
	return &copied
}

func clonePRFeedback(feedback *runs.PRFeedback) *runs.PRFeedback {
	if feedback == nil {
		return nil
	}
	copied := *feedback
	return &copied
}

// ensureRunMeta writes the coding run's create-only metadata record. A record
// already present is a duplicate and not an error. repository is the resolved
// clone target on a first create; a replay falls back to the platform map,
// which is the only other source of the repository.
func (s *Service) ensureRunMeta(ctx context.Context, run runs.Run, repository string) error {
	if s.deps.RunMeta == nil {
		return errors.New("run metadata recorder is not configured")
	}
	if repository == "" {
		if allowed := s.deps.Repositories[run.WorkspaceID]; len(allowed) == 1 {
			repository = allowed[0]
		}
	}
	record := runMetaRecord(run, repository)
	if _, err := s.deps.RunMeta.Record(ctx, record); err != nil {
		return fmt.Errorf("runmeta: record run %q: %w", run.ID, err)
	}
	return nil
}

func runMetaRecord(run runs.Run, repository string) runmeta.Record {
	record := runmeta.Record{
		RunID:         run.ID,
		Workspace:     run.WorkspaceID,
		Repository:    repository,
		Agent:         run.Agent,
		Model:         run.Model,
		Stage:         run.Stage,
		Role:          run.Role,
		ClaimID:       run.ClaimID,
		Attempt:       run.Attempt,
		Parent:        run.Parent,
		ConfigVersion: run.ConfigVersion,
		Compute:       run.Compute,
		TargetRunID:   run.TargetRunID,
		TargetCommit:  run.TargetCommit,
		BudgetUSD:     run.BudgetUSD,
		PlanSummary:   boundText(run.PlanSummary, runmeta.MaxPlanSummaryChars),
		BriefDigest:   boundPlain(run.BriefDigest, runmeta.MaxBriefDigestChars),
		TurnReason:    boundText(run.TurnReason, runmeta.MaxTurnReasonChars),
		RequestedBy:   run.RequestedBy,
		Branch:        run.Branch,
		PRUpdate:      run.PRUpdate,
		CreatedAt:     run.CreatedAt,
	}
	if run.TargetPullRequest != nil {
		record.TargetPullRequest = &runmeta.PullRequestRef{
			URL:        run.TargetPullRequest.URL,
			Number:     run.TargetPullRequest.Number,
			Branch:     run.TargetPullRequest.Branch,
			HeadCommit: run.TargetPullRequest.HeadCommit,
		}
	}
	if run.ExternalRef != nil {
		// CardURL is intentionally not written here: create happens before
		// the card is read. P4 resolves URL/title/body through CardReader from
		// these refs and records them on its rejection/evidence records.
		record.CardProvider = run.ExternalRef.Provider
		record.CardProject = run.ExternalRef.Board
		record.CardItem = run.ExternalRef.Item
	}
	for _, title := range run.TaskTitles {
		if len(record.TaskTitles) >= runmeta.MaxTaskTitles {
			break
		}
		record.TaskTitles = append(record.TaskTitles, boundText(title, runmeta.MaxTaskTitleChars))
	}
	return record
}

// boundText cuts to at most max runes, keeping a trailing ellipsis when it
// cuts. The card workflow's own cut can exceed its cap by the ellipsis; the
// metadata record must fit the cap exactly.
func boundText(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return strings.TrimSpace(string(runes[:max-1])) + "…"
}

func boundPlain(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// startRejected reports a start the server refused before it could accept the
// execution. The client cannot see the cluster's state, so only the error types
// that are decided before acceptance count: a timeout, an unavailable service or
// any other error leaves the workflow possibly running and must never be read as
// a rejection.
func startRejected(err error) bool {
	var invalid *serviceerror.InvalidArgument
	if errors.As(err, &invalid) {
		return true
	}
	var missing *serviceerror.NotFound
	if errors.As(err, &missing) {
		return true
	}
	var denied *serviceerror.PermissionDenied
	if errors.As(err, &denied) {
		return true
	}
	var precondition *serviceerror.FailedPrecondition
	if errors.As(err, &precondition) {
		return true
	}
	var unimplemented *serviceerror.Unimplemented
	if errors.As(err, &unimplemented) {
		return true
	}
	return false
}

func (s *Service) logError(message string, err error) {
	if s.deps.Logger != nil {
		s.deps.Logger.Error(message, "error", err)
	}
}

func (s *Service) logErrorArgs(message string, err error, args ...any) {
	if s.deps.Logger != nil {
		s.deps.Logger.Error(message, append(args, "error", err)...)
	}
}

// newID returns a random RFC 4122 version 4 UUID.
// newID is a variable so a test can drive the allocation failure: it is the
// one create step whose fault cannot be injected through a dependency.
var newID = newRunID

func newRunID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}
