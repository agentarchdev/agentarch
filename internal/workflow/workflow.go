// Package workflow owns the run lifecycle.
//
// RunWorkflow is the only writer of a run's status. It creates the Sandbox,
// watches it through two long-running activities, classifies an exhausted
// budget, and revokes the virtual key on a disconnected context after every
// outcome, including cancellation.
package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/mcpconfig"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
)

const (
	// DefaultPollInterval is how often a watch activity reads Sandbox state.
	// One activity loops, so this interval never adds workflow history.
	DefaultPollInterval = 2 * time.Second

	// HeartbeatTimeout lets a worker crash be noticed while a watch activity
	// is blocked. A heartbeat is recorded every poll.
	HeartbeatTimeout = 30 * time.Second

	// RevokeTimeout bounds one attempt of the revoke activity. A transient
	// failure retries without a total-attempt limit, so revocation keeps
	// trying until the key is gone.
	RevokeTimeout = time.Minute

	// DefaultStartupTimeout is the readiness budget used when the input
	// carries none: 15 minutes, matching the control plane's
	// RUN_STARTUP_TIMEOUT default. It is separate from a run's timeout.
	DefaultStartupTimeout = 15 * time.Minute

	// CreateRunTimeout bounds the CreateRun activity. A slow adapter create
	// is the gap runs.LifetimeMargin absorbs; TestLifetimeMarginCoversCreateActivity
	// keeps the two from drifting.
	CreateRunTimeout = 2 * time.Minute

	// patchRunSpend gates recording the run's observed spend. A history
	// recorded before this patch replays without the extra activity and
	// ledger entry.
	patchRunSpend = "run-spend-accounting"
)

// Input is the workflow's serializable input.
//
// It repeats the run fields with JSON tags because runs.Run hides its
// identifiers from the public contract. The virtual key is not part of the
// input; the activities read it from the store by run id.
type Input struct {
	RunID       string            `json:"run_id"`
	WorkspaceID string            `json:"workspace_id"`
	ProjectID   string            `json:"project_id"`
	SpecID      string            `json:"spec_id"`
	Agent       string            `json:"agent"`
	Model       string            `json:"model"`
	KeyAlias    string            `json:"key_alias"`
	PodName     string            `json:"pod_name"`
	BudgetUSD   float64           `json:"budget_usd"`
	ExternalRef *runs.ExternalRef `json:"external_ref,omitempty"`
	// Board is the workspace's board mapping pinned at create. The handoff
	// reads it from workflow history, so a merge during the run cannot change
	// where the card lands.
	Board *runs.BoardConfig `json:"board,omitempty"`
	// HumanColumns are the squad's human stage columns pinned at create. The
	// handoff reads them from history so a run never moves a card out of a
	// human stage, whatever the run was created with.
	HumanColumns []string `json:"human_columns,omitempty"`
	// RequiredChecks are the workspace's declared GitHub check names pinned at
	// create; the handoff reports readiness for them on the card.
	RequiredChecks []string      `json:"required_checks,omitempty"`
	CreatedAt      time.Time     `json:"created_at"`
	Namespace      string        `json:"namespace"`
	Timeout        time.Duration `json:"timeout"`
	// TimeoutSeconds is the execution window as the run record reports it.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// ApprovalTimeout is the approval window pinned at create. Zero means
	// the workspace has no approval gate.
	ApprovalTimeout time.Duration `json:"approval_timeout,omitempty"`
	// ConfigSource is the checkout the snapshot came from, copied at create.
	ConfigSource *runs.ConfigSource `json:"config_source,omitempty"`
	// ApprovedBy names the approver once the platform can identify a person.
	// It stays empty today.
	ApprovedBy string `json:"approved_by,omitempty"`
	// RequestedBy is the resolved principal that asked for this run.
	RequestedBy principal.Principal `json:"requested_by,omitzero"`
	// ConfigVersion is the factory snapshot the create resolved.
	ConfigVersion string `json:"config_version,omitempty"`
	// ModelSource records whether the agent's default or the request chose
	// the model.
	ModelSource string `json:"model_source,omitempty"`
	// Compute is the resolved compute mode pinned at create.
	Compute string `json:"compute,omitempty"`
	// Verification target fields pin the implementing run, exact commit and
	// pull request a verifier checks.
	TargetRunID       string            `json:"target_run_id,omitempty"`
	TargetCommit      string            `json:"target_commit,omitempty"`
	TargetPullRequest *runs.PullRequest `json:"target_pull_request,omitempty"`
	// Definition is the resolved agent pinned at create. It is copied into
	// workflow state, so a later snapshot cannot change this run.
	Definition runs.AgentConfig `json:"definition,omitempty"`
	// SkillsConfigMap is the immutable ConfigMap the run mounts at /skills.
	// The name embeds the snapshot digest, so mounting it pins the content.
	SkillsConfigMap string `json:"skills_configmap,omitempty"`
	// MCPServers are declared endpoints and credential slots. The adapter
	// resolves the slots to Secrets and renders mcp.json, so no credential
	// enters workflow history.
	MCPServers map[string]mcpconfig.Server `json:"mcp_servers,omitempty"`
	// StartupTimeout is how long the Sandbox may take to become ready. It is
	// platform configuration, so it is not part of the run's public timeout.
	StartupTimeout time.Duration `json:"startup_timeout"`
	// Repository is the owner/name a coding run clones. It is platform
	// configuration pinned at create, so a team file cannot aim a run at
	// another repository.
	Repository string `json:"repository,omitempty"`
	// Stage, Role, ClaimID and Parent are set when a card started the run.
	// They are the run's provenance: which column asked for it, under which
	// squad role, for which claim.
	Stage        string `json:"stage,omitempty"`
	Role         string `json:"role,omitempty"`
	ClaimID      string `json:"claim_id,omitempty"`
	Parent       string `json:"parent,omitempty"`
	CardKey      string `json:"card_key,omitempty"`
	FencingToken int64  `json:"fencing_token,omitempty"`
	// Attempt is the card attempt the run serves. The first round of work is 1.
	Attempt int `json:"attempt,omitempty"`
	// CardTitle, CardBody and CardURL are the card read after approval. The
	// body is untrusted run input; it is never part of the public run read.
	CardTitle string `json:"card_title,omitempty"`
	CardBody  string `json:"card_body,omitempty"`
	CardURL   string `json:"card_url,omitempty"`
	// Lessons are the full lessons selected at create, carried to CreateRun and
	// the coding wrapper's AGENTARCH_LESSONS. LessonRefs are the traceability
	// refs the public run read and handoff carry.
	Lessons    []lesson.Selected  `json:"lessons,omitempty"`
	LessonRefs []lesson.LessonRef `json:"lesson_refs,omitempty"`
	// Branch, PRUpdate and PRFeedback describe a follow-up run a card started
	// for pull-request feedback or a board rework that reuses the linked pull
	// request. Branch is restricted to the linked run branch; PRFeedback and
	// Feedback are bounded untrusted input, never rules.
	Branch     string           `json:"branch,omitempty"`
	PRUpdate   bool             `json:"pr_update,omitempty"`
	PRFeedback *runs.PRFeedback `json:"pr_feedback,omitempty"`
	Feedback   string           `json:"feedback,omitempty"`
}

// InputFromRequest builds the workflow input from the control plane's start
// request.
func InputFromRequest(req runs.StartRequest) Input {
	lessons := req.Lessons
	if len(lessons) == 0 {
		lessons = req.Run.Definition.Lessons
	}
	refs := req.Run.Lessons
	if len(refs) == 0 {
		refs = lessonRefs(lessons)
	}
	return Input{
		RunID:             req.Run.ID,
		WorkspaceID:       req.Run.WorkspaceID,
		ProjectID:         req.Run.ProjectID,
		SpecID:            req.Run.SpecID,
		Agent:             req.Run.Agent,
		Model:             req.Run.Model,
		KeyAlias:          req.Run.KeyAlias,
		PodName:           req.Run.PodName,
		BudgetUSD:         req.Run.BudgetUSD,
		ExternalRef:       req.Run.ExternalRef,
		Board:             req.Board,
		HumanColumns:      req.HumanColumns,
		RequiredChecks:    append([]string(nil), req.RequiredChecks...),
		CreatedAt:         req.Run.CreatedAt,
		Namespace:         req.Namespace,
		Timeout:           req.Timeout,
		TimeoutSeconds:    req.Run.TimeoutSeconds,
		ApprovalTimeout:   req.ApprovalTimeout,
		ConfigSource:      req.Run.ConfigSource,
		ApprovedBy:        req.Run.ApprovedBy,
		RequestedBy:       req.Run.RequestedBy,
		ConfigVersion:     req.Run.ConfigVersion,
		ModelSource:       req.Run.ModelSource,
		Compute:           req.Run.Compute,
		TargetRunID:       req.Run.TargetRunID,
		TargetCommit:      req.Run.TargetCommit,
		TargetPullRequest: cloneRunPullRequest(req.Run.TargetPullRequest),
		Definition:        req.Run.Definition,
		SkillsConfigMap:   req.SkillsConfigMap,
		MCPServers:        req.MCPServers,
		Repository:        req.Repository,
		Stage:             req.Run.Stage,
		Role:              req.Run.Role,
		ClaimID:           req.Run.ClaimID,
		Parent:            req.Run.Parent,
		CardKey:           req.CardKey,
		FencingToken:      req.FencingToken,
		Attempt:           req.Run.Attempt,
		Lessons:           append([]lesson.Selected(nil), lessons...),
		LessonRefs:        append([]lesson.LessonRef(nil), refs...),
		Branch:            firstNonEmpty(req.Branch, req.Run.Branch),
		PRUpdate:          req.PRUpdate || req.Run.PRUpdate,
		PRFeedback:        cloneInputPRFeedback(req.PRFeedback, req.Run.PRFeedback),
		Feedback:          firstNonEmpty(req.Feedback, req.Run.Feedback),
	}
}

// lessonRefs extracts the refs from selected lessons in selection order.
func lessonRefs(lessons []lesson.Selected) []lesson.LessonRef {
	if len(lessons) == 0 {
		return nil
	}
	refs := make([]lesson.LessonRef, 0, len(lessons))
	for _, selected := range lessons {
		refs = append(refs, selected.Ref)
	}
	return refs
}

// Lifetime bounds the Sandbox's life and its claims. The Sandbox and claims
// exist from create, before the pod does, so their lifetime is the readiness
// budget plus the execution window plus the margin shared with the key. The
// execution window alone would let a slow start delete the pod or expire its
// claims before the agent's first call.
func (in Input) Lifetime() time.Duration {
	return runs.SandboxLifetime(in.StartupTimeout, in.Timeout)
}

func (in Input) run() runs.Run {
	refs := in.LessonRefs
	if len(refs) == 0 {
		refs = lessonRefs(in.Lessons)
	}
	return runs.Run{
		ID:                in.RunID,
		WorkspaceID:       in.WorkspaceID,
		Repository:        in.Repository,
		ProjectID:         in.ProjectID,
		SpecID:            in.SpecID,
		Agent:             in.Agent,
		Model:             in.Model,
		Status:            runs.StatusPending,
		KeyAlias:          in.KeyAlias,
		PodName:           in.PodName,
		BudgetUSD:         in.BudgetUSD,
		ExternalRef:       in.ExternalRef,
		TimeoutSeconds:    in.TimeoutSeconds,
		ConfigSource:      in.ConfigSource,
		ApprovedBy:        in.ApprovedBy,
		RequestedBy:       in.RequestedBy,
		ConfigVersion:     in.ConfigVersion,
		ModelSource:       in.ModelSource,
		Compute:           in.Compute,
		TargetRunID:       in.TargetRunID,
		TargetCommit:      in.TargetCommit,
		TargetPullRequest: cloneRunPullRequest(in.TargetPullRequest),
		Definition:        in.Definition,
		CreatedAt:         in.CreatedAt,
		UpdatedAt:         in.CreatedAt,
		Stage:             in.Stage,
		Role:              in.Role,
		ClaimID:           in.ClaimID,
		Parent:            in.Parent,
		Attempt:           in.Attempt,
		Lessons:           append([]lesson.LessonRef(nil), refs...),
		Branch:            in.Branch,
		PRUpdate:          in.PRUpdate,
		PRFeedback:        cloneInputPRFeedback(in.PRFeedback, nil),
		Feedback:          in.Feedback,
	}
}

func cloneRunPullRequest(pr *runs.PullRequest) *runs.PullRequest {
	if pr == nil {
		return nil
	}
	copied := *pr
	return &copied
}

func cloneInputPRFeedback(primary, fallback *runs.PRFeedback) *runs.PRFeedback {
	if primary != nil {
		copied := *primary
		return &copied
	}
	if fallback != nil {
		copied := *fallback
		return &copied
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// RunWorkflow is the run state machine. It returns its final view, so tests
// and operators can read the status sequence without replaying history.
func RunWorkflow(ctx sdkworkflow.Context, in Input) (view runs.View, err error) {
	if in.Timeout <= 0 {
		// The handler always sets a timeout; this keeps a direct start or an
		// older caller bounded too.
		in.Timeout = 24 * time.Hour
	}
	if in.StartupTimeout <= 0 {
		// The starter always sets the platform's startup budget; this keeps a
		// direct start or an older caller bounded too.
		in.StartupTimeout = DefaultStartupTimeout
	}

	view = runs.View{
		Run:           in.run(),
		StatusHistory: []runs.Status{runs.StatusPending},
	}
	view.Run.Status = runs.StatusPending
	view.Run.UpdatedAt = sdkworkflow.Now(ctx)
	view.Run.Error = nil
	spendPatch := sdkworkflow.GetVersion(ctx, patchRunSpend, sdkworkflow.DefaultVersion, 1) >= 1

	if err := sdkworkflow.SetQueryHandler(ctx, runs.QueryName, func() (runs.View, error) {
		return view, nil
	}); err != nil {
		return view, fmt.Errorf("register run query: %w", err)
	}

	// A pull-request follow-up records its terminal stop before the terminal
	// status becomes visible to the card's run query. Otherwise a card poll
	// could see the terminal status, release its claim lease, and make the
	// follow-up's fenced stop activity stale. The pending status is applied
	// immediately after the stop activity finishes.
	followUp := in.PRUpdate && in.PRFeedback != nil
	pendingTerminal := false
	var pendingStatus runs.Status
	var pendingUpdatedAt time.Time
	applyStatus := func(status runs.Status, at time.Time) {
		if view.Run.Status == status {
			return
		}
		view.Run.Status = status
		view.Run.UpdatedAt = at
		view.StatusHistory = append(view.StatusHistory, status)
	}
	setStatus := func(status runs.Status) {
		if followUp && status.Terminal() {
			if !pendingTerminal || pendingStatus != status {
				pendingStatus = status
				pendingUpdatedAt = sdkworkflow.Now(ctx)
				pendingTerminal = true
			}
			return
		}
		applyStatus(status, sdkworkflow.Now(ctx))
	}
	flushPendingTerminal := func() {
		if !pendingTerminal {
			return
		}
		status := pendingStatus
		pendingTerminal = false
		applyStatus(status, pendingUpdatedAt)
	}

	// readArtifact fills the trace id and any pull request from the pod log.
	// It is called before every terminal status that can have a pod, so a
	// client that observes a terminal run also observes the id the runner
	// printed. artifactRead records a successful read so the deferred cleanup
	// does not repeat it.
	artifactRead := false
	verificationRejectedReason := ""
	var runArtifact handoff.Artifact
	readArtifact := func(readCtx sdkworkflow.Context) error {
		artifactCtx := sdkworkflow.WithActivityOptions(readCtx, sdkworkflow.ActivityOptions{
			StartToCloseTimeout: 30 * time.Second,
			RetryPolicy: &temporal.RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 2,
				MaximumInterval:    10 * time.Second,
				MaximumAttempts:    3,
			},
		})
		var artifact handoff.Artifact
		if artifactErr := sdkworkflow.ExecuteActivity(
			artifactCtx, (*Activities).ReadArtifact, in.RunID,
		).Get(artifactCtx, &artifact); artifactErr != nil {
			sdkworkflow.GetLogger(ctx).Warn("read run artifact", "error", artifactErr)
			return nil
		}
		artifactRead = true
		runArtifact = artifact
		view.Run.TraceID = artifact.TraceID
		if artifact.Verification != nil {
			view.Run.Verification = &runs.VerificationResult{
				Result:   artifact.Verification.Result,
				Findings: artifact.Verification.Findings,
			}
		}
		if in.Definition.Verify() && artifact.Verification != nil {
			recordCtx := sdkworkflow.WithActivityOptions(readCtx, sdkworkflow.ActivityOptions{
				StartToCloseTimeout: 30 * time.Second,
				RetryPolicy: &temporal.RetryPolicy{
					InitialInterval:    time.Second,
					BackoffCoefficient: 2,
					MaximumInterval:    10 * time.Second,
					MaximumAttempts:    3,
				},
			})
			verificationResult := strings.TrimSpace(artifact.Verification.Result)
			if issue := verificationEvidenceIssue(in.TargetCommit, artifact, verificationResult); issue != "" {
				verificationRejectedReason = issue
				verificationResult = "fail"
				view.Run.Verification.Result = "fail"
				view.Run.Verification.Findings = appendVerificationIssue(view.Run.Verification.Findings, issue)
			}
			// Target commit is the exact requested commit; if the runner
			// reported a checked commit, use that as the head_commit fact.
			checkedCommit := in.TargetCommit
			if artifact.HeadCommit != "" {
				checkedCommit = artifact.HeadCommit
			}
			outcomeReason := ""
			if artifact.Outcome != nil && artifact.Outcome.Result == "failed" {
				outcomeReason = artifact.Outcome.Reason
			}
			req := VerificationRecordRequest{
				OccurredAt:    sdkworkflow.Now(ctx),
				RunID:         in.RunID,
				CardKey:       in.CardKey,
				ClaimID:       in.ClaimID,
				FencingToken:  in.FencingToken,
				Workspace:     in.WorkspaceID,
				Repository:    in.Repository,
				TargetRunID:   in.TargetRunID,
				TargetCommit:  checkedCommit,
				VerifierAgent: in.Agent,
				VerifierModel: in.Model,
				VerifierImage: in.Definition.Image,
				Result:        verificationResult,
				Findings:      view.Run.Verification.Findings,
				Reason:        outcomeReason,
				Advisory:      strings.HasPrefix(strings.TrimSpace(in.Stage), "specialist/"),
				CardProject:   "",
				CardItem:      "",
			}
			if in.ExternalRef != nil {
				req.CardProject = in.ExternalRef.Board
				req.CardItem = in.ExternalRef.Item
			}
			if in.TargetPullRequest != nil {
				req.PullRequestURL = in.TargetPullRequest.URL
				req.PullRequestNumber = int64(in.TargetPullRequest.Number)
				req.PullRequestRepo = repoFromPullURL(in.TargetPullRequest.URL)
				if req.PullRequestRepo == "" {
					req.PullRequestRepo = in.Repository
				}
			}
			var ignored any
			if recordErr := sdkworkflow.ExecuteActivity(
				recordCtx, (*Activities).RecordVerification, req,
			).Get(recordCtx, &ignored); recordErr != nil {
				sdkworkflow.GetLogger(ctx).Error("record verification decision", "error", recordErr)
				return fmt.Errorf("record verification decision: %w", recordErr)
			}
		}
		if artifact.PullRequest != nil {
			view.Run.PullRequest = &runs.PullRequest{
				URL:        artifact.PullRequest.URL,
				Number:     artifact.PullRequest.Number,
				Branch:     artifact.PullRequest.Branch,
				BaseCommit: artifact.PullRequest.BaseCommit,
				HeadCommit: artifact.PullRequest.HeadCommit,
			}
			if in.CardKey != "" && in.FencingToken != 0 {
				repo := in.Repository
				if parsed := repoFromPullURL(artifact.PullRequest.URL); parsed != "" {
					repo = parsed
				}
				linkCtx := sdkworkflow.WithActivityOptions(readCtx, sdkworkflow.ActivityOptions{
					StartToCloseTimeout: 30 * time.Second,
					RetryPolicy: &temporal.RetryPolicy{
						InitialInterval:    time.Second,
						BackoffCoefficient: 2,
						MaximumAttempts:    3,
					},
				})
				branch := strings.TrimSpace(artifact.PullRequest.Branch)
				if branch == "" {
					branch = strings.TrimSpace(in.Branch)
				}
				originalRunID := ""
				if in.PRFeedback != nil {
					originalRunID = strings.TrimSpace(in.PRFeedback.OriginalRunID)
				}
				if originalRunID == "" && strings.HasPrefix(branch, runs.RunBranchPrefix) {
					originalRunID = strings.TrimPrefix(branch, runs.RunBranchPrefix)
				}
				if originalRunID == "" {
					originalRunID = in.RunID
				}
				var linked any
				if linkErr := sdkworkflow.ExecuteActivity(linkCtx, (*Activities).LinkPullRequest, LinkPullRequestRequest{
					RunID:         in.RunID,
					CardKey:       in.CardKey,
					ClaimID:       in.ClaimID,
					FencingToken:  in.FencingToken,
					Repo:          repo,
					Number:        int64(artifact.PullRequest.Number),
					URL:           artifact.PullRequest.URL,
					HeadCommit:    artifact.PullRequest.HeadCommit,
					Branch:        branch,
					OriginalRunID: originalRunID,
					FollowUp:      in.PRUpdate,
				}).Get(linkCtx, &linked); linkErr != nil {
					sdkworkflow.GetLogger(ctx).Warn("link pull request", "error", linkErr)
				}
			}
		}
		return nil
	}

	var ref sandbox.RunRef
	var canceled bool

	defer func() {
		returnedErr := err
		if temporal.IsCanceledError(ctx.Err()) {
			// A canceled workflow jumps here without reaching the normal
			// artifact read. Read it with a disconnected context first so the
			// canceled status is never published without a trace id the pod
			// already printed.
			if !artifactRead {
				readCtx, cancelRead := sdkworkflow.NewDisconnectedContext(ctx)
				if artifactErr := readArtifact(readCtx); artifactErr != nil {
					view.Run.Error = appendError(view.Run.Error, "verification decision not recorded: "+artifactErr.Error())
				}
				cancelRead()
			}
			setStatus(runs.StatusCanceled)
			canceled = true
		}

		if canceled {
			// Suspend the Sandbox so it stops consuming resources before its
			// shutdownTime. The name is deterministic, so this still reaches
			// a Sandbox created by a CreateRun that was canceled before it
			// could return its ref. A failure here cannot block revocation.
			cancelRef := ref
			if cancelRef.Name == "" {
				cancelRef = sandbox.RunRef{Namespace: in.Namespace, Name: "run-" + in.RunID}
			}
			suspendCtx, cancelSuspend := sdkworkflow.NewDisconnectedContext(ctx)
			defer cancelSuspend()
			suspendCtx = sdkworkflow.WithActivityOptions(suspendCtx, sdkworkflow.ActivityOptions{
				StartToCloseTimeout: 30 * time.Second,
				RetryPolicy: &temporal.RetryPolicy{
					InitialInterval:    time.Second,
					BackoffCoefficient: 2,
					MaximumInterval:    5 * time.Second,
					MaximumAttempts:    3,
				},
			})
			var suspended any
			if suspendErr := sdkworkflow.ExecuteActivity(
				suspendCtx, (*Activities).CancelRun, cancelRef,
			).Get(suspendCtx, &suspended); suspendErr != nil {
				sdkworkflow.GetLogger(ctx).Warn("suspend canceled run", "error", suspendErr)
			}
		}

		var spendObserved SpendObservation
		if spendPatch && in.RunID != "" {
			spendCtx, cancelSpend := sdkworkflow.NewDisconnectedContext(ctx)
			spendCtx = sdkworkflow.WithActivityOptions(spendCtx, sdkworkflow.ActivityOptions{
				StartToCloseTimeout: 15 * time.Second,
				RetryPolicy: &temporal.RetryPolicy{
					InitialInterval: time.Second,
					MaximumAttempts: 2,
				},
			})
			var observed SpendObservation
			if observeErr := sdkworkflow.ExecuteActivity(
				spendCtx, (*Activities).ObserveRunSpend, in.RunID,
			).Get(spendCtx, &observed); observeErr != nil {
				sdkworkflow.GetLogger(ctx).Warn("observe run spend", "error", observeErr)
				spendObserved = SpendObservation{Source: "unavailable"}
			} else {
				spendObserved = observed
			}
			cancelSpend()
		}

		// No MaximumAttempts: a transient LiteLLM failure keeps retrying
		// until the key is gone. A missing key is non-retryable and ends the
		// workflow instead of burning attempts for the retention window.
		// The disconnected context means cancellation cannot skip this work.
		revokeCtx, cancelRevoke := sdkworkflow.NewDisconnectedContext(ctx)
		defer cancelRevoke()
		revokeCtx = sdkworkflow.WithActivityOptions(revokeCtx, sdkworkflow.ActivityOptions{
			StartToCloseTimeout: RevokeTimeout,
			RetryPolicy: &temporal.RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 2,
				MaximumInterval:    30 * time.Second,
			},
		})
		if revokeErr := sdkworkflow.ExecuteActivity(
			revokeCtx, (*Activities).RevokeKey, in.RunID,
		).Get(revokeCtx, nil); revokeErr != nil {
			err = errors.Join(err, fmt.Errorf("revoke run key: %w", revokeErr))
		}

		// The handoff runs after the revoke on purpose: a stalled board must
		// never keep a key alive. Attempts are bounded because a card that
		// cannot be reached is a fact to record, not a reason to retry for the
		// retention window. The disconnected context means a canceled run
		// still lands its card.
		if in.ExternalRef != nil && !in.PRUpdate {
			handoffCtx, cancelHandoff := sdkworkflow.NewDisconnectedContext(ctx)
			defer cancelHandoff()
			handoffCtx = sdkworkflow.WithActivityOptions(handoffCtx, sdkworkflow.ActivityOptions{
				StartToCloseTimeout: time.Minute,
				RetryPolicy: &temporal.RetryPolicy{
					InitialInterval:    2 * time.Second,
					BackoffCoefficient: 2,
					MaximumInterval:    30 * time.Second,
					MaximumAttempts:    20,
				},
			})
			var outcome HandoffOutcome
			handoffErr := sdkworkflow.ExecuteActivity(
				handoffCtx, (*Activities).HandoffBoard, handoffRequest(in, view.Run, runArtifact.Outcome),
			).Get(handoffCtx, &outcome)
			if handoffErr != nil {
				view.Run.Error = appendError(view.Run.Error,
					"board_move_unconfirmed: "+handoffReason(handoffErr))
				sdkworkflow.GetLogger(ctx).Error("board handoff", "error", handoffErr)
			} else {
				sdkworkflow.GetLogger(ctx).Info("board handoff",
					"column", outcome.Column, "moved", outcome.Moved, "commented", outcome.Commented,
					"kept", outcome.Kept, "kept_at_human", outcome.KeptAtHuman, "found", outcome.Found)
			}
		}

		// A follow-up ends in exactly one of two ways: a successful push and
		// link, or a terminal stop. Every other terminal outcome records one
		// deterministic pr_fix_stopped entry and one marked card and PR comment
		// before the terminal status becomes visible to the card query.
		workflowError := false
		if followUp && !pendingTerminal && !view.Run.Status.Terminal() {
			workflowError = true
			pendingStatus = runs.StatusFailed
			pendingUpdatedAt = sdkworkflow.Now(ctx)
			pendingTerminal = true
			if returnedErr != nil {
				view.Run.Error = appendError(view.Run.Error, "workflow error: "+returnedErr.Error())
			} else if view.Run.Error == nil {
				view.Run.Error = errorPtr("workflow ended without a terminal status")
			}
		}
		if followUp {
			status := view.Run.Status
			updatedAt := view.Run.UpdatedAt
			if pendingTerminal {
				status = pendingStatus
				updatedAt = pendingUpdatedAt
			}
			stopReason, stopDetail := prFollowUpStopReason(status, view.Run, runArtifact, workflowError)
			if stopReason == "failed" && (view.Run.Error == nil || strings.TrimSpace(*view.Run.Error) == "") && stopDetail != "" {
				// A succeeded status without a pull request or a valid no-change
				// stop is a failed follow-up. Publish that as the run error so
				// the card's terminal outcome matches the stop ledger and comment.
				view.Run.Error = errorPtr(stopDetail)
			}
			if stopReason != "" {
				stopCtx, cancelStop := sdkworkflow.NewDisconnectedContext(ctx)
				defer cancelStop()
				stopCtx = sdkworkflow.WithActivityOptions(stopCtx, sdkworkflow.ActivityOptions{
					StartToCloseTimeout: time.Minute,
					RetryPolicy: &temporal.RetryPolicy{
						InitialInterval:    time.Second,
						BackoffCoefficient: 2,
						MaximumInterval:    10 * time.Second,
						MaximumAttempts:    3,
					},
				})
				req := PRFeedbackStopRequest{
					RunID:        in.RunID,
					CardKey:      in.CardKey,
					ClaimID:      in.ClaimID,
					FencingToken: in.FencingToken,
					Workspace:    in.WorkspaceID,
					Feedback:     *in.PRFeedback,
					RequestedBy:  in.RequestedBy,
					OccurredAt:   updatedAt,
					Reason:       stopReason,
					Detail:       stopDetail,
				}
				if in.ExternalRef != nil {
					req.Project, req.Item = in.ExternalRef.Board, in.ExternalRef.Item
				}
				var ignored any
				if stopErr := sdkworkflow.ExecuteActivity(
					stopCtx, (*Activities).RecordPRFeedbackStop, req,
				).Get(stopCtx, &ignored); stopErr != nil {
					view.Run.Error = appendError(view.Run.Error, "pr_feedback_stop_unrecorded: "+handoffReason(stopErr))
				}
			}
		}

		// The follow-up's stop is recorded under the live claim fence. Only
		// now does the terminal status become visible, so a card poll cannot
		// release the lease before the stop is written.
		flushPendingTerminal()

		// The run is terminal by now on every path, so this is the one place
		// the terminal observation is recorded.
		recordTerminal(ctx, in, view)

		if in.RunID != "" {
			decideCtx, cancelDecide := sdkworkflow.NewDisconnectedContext(ctx)
			defer cancelDecide()
			decideCtx = sdkworkflow.WithActivityOptions(decideCtx, sdkworkflow.ActivityOptions{
				StartToCloseTimeout: 30 * time.Second,
				RetryPolicy: &temporal.RetryPolicy{
					InitialInterval:    time.Second,
					BackoffCoefficient: 2,
					MaximumAttempts:    3,
				},
			})
			if in.CardKey != "" {
				req := RecordDecisionRequest{
					ID:           "run:" + in.RunID + ":finished",
					Kind:         "run_finished",
					OccurredAt:   sdkworkflow.Now(ctx),
					CardKey:      in.CardKey,
					ClaimID:      in.ClaimID,
					FencingToken: in.FencingToken,
					RunID:        in.RunID,
					Outcome:      map[string]any{"status": string(view.Run.Status)},
					Why:          "",
					SourceRunID:  in.RunID,
				}
				if in.ExternalRef != nil {
					req.CardProject = in.ExternalRef.Board
					req.CardItem = in.ExternalRef.Item
				}
				if view.Run.Error != nil {
					req.Why = *view.Run.Error
				}
				if pr := view.Run.PullRequest; pr != nil {
					req.PullRequestURL = pr.URL
					req.PullRequestNumber = int64(pr.Number)
					req.PullRequestRepo = repoFromPullURL(pr.URL)
					req.HeadCommit = pr.HeadCommit
					if req.PullRequestRepo == "" {
						req.PullRequestRepo = in.Repository
					}
				}
				var ignored any
				if err := sdkworkflow.ExecuteActivity(decideCtx, (*Activities).RecordDecision, req).Get(decideCtx, &ignored); err != nil {
					sdkworkflow.GetLogger(ctx).Warn("record run_finished decision", "error", err)
				}
			}
			if spendPatch {
				req := RecordDecisionRequest{
					ID:           "run:" + in.RunID + ":spend",
					Kind:         "run_spend_recorded",
					OccurredAt:   sdkworkflow.Now(ctx),
					CardKey:      in.CardKey,
					ClaimID:      in.ClaimID,
					FencingToken: in.FencingToken,
					RunID:        in.RunID,
					Outcome: map[string]any{
						"status":       string(view.Run.Status),
						"spend_usd":    spendObserved.SpendUSD,
						"spend_known":  spendObserved.Known,
						"spend_source": spendObserved.Source,
						"budget_usd":   in.BudgetUSD,
					},
					SourceRunID: in.RunID,
				}
				if in.ExternalRef != nil {
					req.CardProject = in.ExternalRef.Board
					req.CardItem = in.ExternalRef.Item
				}
				if pr := view.Run.PullRequest; pr != nil {
					req.PullRequestURL = pr.URL
					req.PullRequestNumber = int64(pr.Number)
					req.PullRequestRepo = repoFromPullURL(pr.URL)
					if req.PullRequestRepo == "" {
						req.PullRequestRepo = in.Repository
					}
				}
				var ignored any
				if err := sdkworkflow.ExecuteActivity(decideCtx, (*Activities).RecordDecision, req).Get(decideCtx, &ignored); err != nil {
					sdkworkflow.GetLogger(ctx).Warn("record run spend decision", "error", err)
				}
			}
			if in.CardKey != "" {
				var ended any
				if err := sdkworkflow.ExecuteActivity(decideCtx, (*Activities).EndClaimRun, in.RunID).Get(decideCtx, &ended); err != nil {
					sdkworkflow.GetLogger(ctx).Warn("end claim run", "error", err)
				}
			}
		}
	}()

	// Creation belongs to the workflow. The handler has already minted the
	// key and stored the run; CreateRun reads the key, signs the claims, and
	// asks the adapter for the Sandbox.
	//
	// A workspace that requires approval waits here before anything is
	// created. The window is pinned at create, so a mid-run merge cannot
	// lengthen or shorten it. A reject or an expired window ends the run
	// canceled, and the deferred revoke and handoff still run as for cancel.
	if in.ApprovalTimeout > 0 {
		setStatus(runs.StatusWaitingForApproval)
		outcome := awaitApproval(ctx, in.ApprovalTimeout)
		if temporal.IsCanceledError(ctx.Err()) {
			return view, nil
		}
		if outcome.Decided {
			if outcome.Decision == runs.ApprovalApprove {
				// The stable subject is the authoritative approver identity.
				// Fall back to a supplied login only for principals with no
				// stable id, such as older signals.
				approvedBy := outcome.ApprovedBy
				if !outcome.Approver.IsZero() {
					approvedBy = outcome.Approver.ID
					if approvedBy == "" {
						approvedBy = outcome.Approver.Login
					}
				}
				if approvedBy != "" {
					view.Run.ApprovedBy = approvedBy
				}
			}
			recordApprovalDecision(ctx, in, outcome)
		}
		switch {
		case outcome.Decided && outcome.Decision == runs.ApprovalReject:
			setStatus(runs.StatusCanceled)
			view.Run.Error = errorPtr(approvalRejectionError(outcome.Reason))
			sdkworkflow.GetLogger(ctx).Info("run rejected by an approver", "reason", outcome.Reason)
			return view, nil
		case outcome.TimedOut:
			setStatus(runs.StatusCanceled)
			view.Run.Error = errorPtr(approvalTimeoutError(in.ApprovalTimeout))
			sdkworkflow.GetLogger(ctx).Info("run approval timed out", "window", in.ApprovalTimeout)
			return view, nil
		}
	}

	// A coding run implements a card, so the card is run input. Reading it
	// after approval means an unapproved run costs nothing, and reading it
	// before the Sandbox means a card the board credential cannot see fails
	// the run with no pod.
	if in.Definition.Coding() {
		if in.ExternalRef == nil {
			setStatus(runs.StatusFailed)
			view.Run.Error = errorPtr("a coding run needs a card; external_ref is required")
			return view, nil
		}
		cardCtx := sdkworkflow.WithActivityOptions(ctx, sdkworkflow.ActivityOptions{
			StartToCloseTimeout: time.Minute,
			RetryPolicy: &temporal.RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 2,
				MaximumInterval:    10 * time.Second,
				MaximumAttempts:    3,
			},
		})
		var card Card
		cardErr := sdkworkflow.ExecuteActivity(cardCtx, (*Activities).ReadCard, CardRequest{
			WorkspaceID: in.WorkspaceID,
			Provider:    in.ExternalRef.Provider,
			Board:       in.ExternalRef.Board,
			Item:        in.ExternalRef.Item,
		}).Get(cardCtx, &card)
		if cardErr != nil {
			if temporal.IsCanceledError(ctx.Err()) {
				return view, nil
			}
			setStatus(runs.StatusFailed)
			view.Run.Error = errorPtr(cardFailure(cardErr))
			sdkworkflow.GetLogger(ctx).Error("read run card", "error", cardErr)
			return view, nil
		}
		in.CardTitle, in.CardBody, in.CardURL = card.Title, card.Body, card.URL
	}

	createCtx := sdkworkflow.WithActivityOptions(ctx, sdkworkflow.ActivityOptions{
		StartToCloseTimeout: CreateRunTimeout,
		// The adapter's Create is not idempotent at the API-server level.
		// Retrying it could leave a second Sandbox, so one attempt and a
		// failed run is safer than a duplicate.
		RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	if createErr := sdkworkflow.ExecuteActivity(createCtx, (*Activities).CreateRun, in).Get(createCtx, &ref); createErr != nil {
		if temporal.IsCanceledError(ctx.Err()) {
			return view, nil
		}
		setStatus(runs.StatusFailed)
		recordStartup(ctx, "create_failed")
		view.Run.Error = errorPtr(createFailure(createErr))
		sdkworkflow.GetLogger(ctx).Error("create run sandbox", "error", createErr)
		return view, nil
	}
	if ref.Name != "" {
		view.Run.PodName = ref.Name
	}

	watchRetry := &temporal.RetryPolicy{
		InitialInterval:    time.Second,
		BackoffCoefficient: 2,
		MaximumInterval:    30 * time.Second,
	}

	// The startup budget is the readiness budget: WaitReady polls until this
	// activity times out. ScheduleToClose also caps retries, so a worker
	// restart cannot extend the budget. The run's execution timeout does not
	// apply here; scheduling and image pulls are not the agent's execution.
	startupCtx := sdkworkflow.WithActivityOptions(ctx, sdkworkflow.ActivityOptions{
		StartToCloseTimeout:    in.StartupTimeout,
		ScheduleToCloseTimeout: in.StartupTimeout,
		HeartbeatTimeout:       HeartbeatTimeout,
		RetryPolicy:            watchRetry,
	})

	var readyState sandbox.RunState
	if readyErr := sdkworkflow.ExecuteActivity(startupCtx, (*Activities).WaitReady, ref).Get(startupCtx, &readyState); readyErr != nil {
		if temporal.IsCanceledError(ctx.Err()) {
			return view, nil
		}
		// The pod exists even though it never became ready; read whatever it
		// printed before the failure becomes public.
		if artifactErr := readArtifact(ctx); artifactErr != nil {
			view.Run.Error = appendError(view.Run.Error, "verification decision not recorded: "+artifactErr.Error())
		}
		setStatus(runs.StatusFailed)
		if startupTimedOut(readyErr) {
			recordStartup(ctx, "startup_timeout")
		} else {
			recordStartup(ctx, "observe_failed")
		}
		view.Run.Error = errorPtr(startupFailure(readyErr, in.StartupTimeout))
		sdkworkflow.GetLogger(ctx).Error("wait for run sandbox", "error", readyErr)
		return view, nil
	}
	recordStartup(ctx, "ready")

	// A very short run can finish before Ready. Record running first so the
	// public sequence is still pending, running, terminal.
	setStatus(runs.StatusRunning)

	// Execution counts from Ready: the run's timeout plus the existing
	// observation margin bounds AwaitFinished from here, not from create.
	execCtx := sdkworkflow.WithActivityOptions(ctx, sdkworkflow.ActivityOptions{
		StartToCloseTimeout: in.Timeout + time.Minute,
		HeartbeatTimeout:    HeartbeatTimeout,
		RetryPolicy:         watchRetry,
	})

	final := readyState
	if !final.Terminal() {
		if finalErr := sdkworkflow.ExecuteActivity(execCtx, (*Activities).AwaitFinished, ref).Get(execCtx, &final); finalErr != nil {
			if temporal.IsCanceledError(ctx.Err()) {
				return view, nil
			}
			// The pod ran even though its state could not be read; report the
			// trace id it printed before publishing the failure.
			if artifactErr := readArtifact(ctx); artifactErr != nil {
				view.Run.Error = appendError(view.Run.Error, "verification decision not recorded: "+artifactErr.Error())
			}
			setStatus(runs.StatusFailed)
			view.Run.Error = errorPtr("could not observe the agent sandbox")
			sdkworkflow.GetLogger(ctx).Error("await run sandbox", "error", finalErr)
			return view, nil
		}
	}

	// The wrapper's markers are the only source of the pull request and the
	// result. Reading them before the terminal status means a client that sees
	// a terminal run already has the trace id and any pull request; the
	// deferred handoff reuses the same read for the card comment. A failed run
	// that still opened a pull request keeps it: the PR is the evidence. The
	// read supplies the trace id on the run response, so a reader without the
	// card still has a route to the trace; a coding harness prints no trace
	// line and gets no id.
	if artifactErr := readArtifact(ctx); artifactErr != nil {
		final = sandbox.RunFailed
		view.Run.Error = errorPtr("verification decision could not be recorded: " + artifactErr.Error())
	}

	if in.Definition.Verify() {
		switch {
		case verificationRejectedReason != "":
			final = sandbox.RunFailed
			view.Run.Error = appendError(view.Run.Error, "verification failed")
			view.Run.Error = appendError(view.Run.Error, verificationRejectedReason)
		case view.Run.Verification != nil && view.Run.Verification.Result != "pass":
			// The verifier exits non-zero when verification fails, so the pod
			// status alone would only say "exited unsuccessfully". The
			// structured result names the cause for the run read and handoff.
			// Append rather than replace so a ledger write failure stays visible.
			final = sandbox.RunFailed
			view.Run.Error = appendError(view.Run.Error, "verification failed")
			if runArtifact.Outcome != nil && runArtifact.Outcome.Result == "failed" {
				view.Run.Error = appendError(view.Run.Error, runArtifact.Outcome.ErrorMessage())
			}
		case view.Run.Verification == nil && final == sandbox.RunSucceeded:
			final = sandbox.RunFailed
			view.Run.Error = errorPtr("verification result missing from the runner log")
		}
	}

	switch final {
	case sandbox.RunSucceeded:
		setStatus(runs.StatusSucceeded)
	case sandbox.RunCanceled:
		setStatus(runs.StatusCanceled)
	case sandbox.RunFailed:
		// Classify before writing the terminal status so a client never sees
		// a transient "failed" for a run that exhausted its budget.
		exhausted := classifyBudget(ctx, in.RunID, in.BudgetUSD)
		if exhausted {
			setStatus(runs.StatusBudgetExhausted)
			view.Run.Error = errorPtr("run exhausted its budget")
		} else {
			setStatus(runs.StatusFailed)
			if view.Run.Error == nil {
				if runArtifact.Outcome != nil && runArtifact.Outcome.Result == "failed" {
					view.Run.Error = errorPtr(runArtifact.Outcome.ErrorMessage())
				} else {
					view.Run.Error = errorPtr("agent pod exited unsuccessfully")
				}
			}
		}
	default:
		setStatus(runs.StatusFailed)
		view.Run.Error = errorPtr("agent sandbox ended in an unknown state")
	}

	return view, nil
}

// cardFailure turns a card-read activity error into the run's message. A
// non-retryable failure already names the card and the reason; Temporal's
// wrapper text is noise to the person reading the run.
func cardFailure(err error) string {
	var applicationErr *temporal.ApplicationError
	if errors.As(err, &applicationErr) {
		return applicationErr.Message()
	}
	return err.Error()
}

// createFailure turns a sandbox-create error into the run's message. Every
// failure stays generic except a missing repository credential: that one is
// an operator action, and the run has to name the Secret to create.
func createFailure(err error) string {
	var applicationErr *temporal.ApplicationError
	if errors.As(err, &applicationErr) && applicationErr.Type() == "GitTokenUnavailable" {
		return applicationErr.Message()
	}
	return "could not create the agent sandbox"
}

func classifyBudget(ctx sdkworkflow.Context, runID string, budgetUSD float64) bool {
	ctx = sdkworkflow.WithActivityOptions(ctx, sdkworkflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    5 * time.Second,
			MaximumAttempts:    3,
		},
	})
	var exhausted bool
	if err := sdkworkflow.ExecuteActivity(
		ctx, (*Activities).ClassifyBudget, runID, budgetUSD,
	).Get(ctx, &exhausted); err != nil {
		// Classification is best-effort: a failure leaves the run failed.
		recordBudget(ctx, "error")
		sdkworkflow.GetLogger(ctx).Warn("classify run budget", "error", err)
		return false
	}
	if exhausted {
		recordBudget(ctx, "exhausted")
		return true
	}
	recordBudget(ctx, "within_budget")
	return false
}

// recordStartup, recordBudget, and recordTerminal publish one observation per
// workflow execution through the replay-aware metrics handler. A retried
// activity or workflow task cannot duplicate them, which is why per-run
// counters do not live in activity code.
func recordStartup(ctx sdkworkflow.Context, result string) {
	sdkworkflow.GetMetricsHandler(ctx).
		WithTags(map[string]string{"result": result}).
		Counter(metrics.StartupCounterName).
		Inc(1)
}

func recordBudget(ctx sdkworkflow.Context, result string) {
	sdkworkflow.GetMetricsHandler(ctx).
		WithTags(map[string]string{"result": result}).
		Counter(metrics.BudgetCounterName).
		Inc(1)
}

// recordTerminal records a run's final status and wall-clock duration. Every
// exit path from RunWorkflow reaches it through the deferred cleanup, and it
// skips a run that somehow ended without a terminal status.
func recordTerminal(ctx sdkworkflow.Context, in Input, view runs.View) {
	status := view.Run.Status
	if !status.Terminal() {
		return
	}
	handler := sdkworkflow.GetMetricsHandler(ctx).
		WithTags(map[string]string{"status": string(status)})
	handler.Counter(metrics.TerminalCounterName).Inc(1)
	if d := view.Run.UpdatedAt.Sub(in.CreatedAt); d > 0 {
		handler.Timer(metrics.RunDurationName).Record(d)
	}
}

// prFollowUpStopReason classifies a terminal follow-up run. A successful
// follow-up that linked or pushed a pull request has no stop; every other
// terminal outcome is one explicit stop disposition. A no-change stop is
// accepted only for a succeeded run with no pull request and no new head
// commit, so a harness-printed no-change marker cannot mask a push.
func prFollowUpStopReason(
	status runs.Status, run runs.Run, artifact handoff.Artifact, workflowError bool,
) (string, string) {
	detail := ""
	if run.Error != nil {
		detail = strings.TrimSpace(*run.Error)
		if len([]rune(detail)) > 300 {
			detail = string([]rune(detail)[:299]) + "…"
		}
	}
	if workflowError {
		return "workflow_error", detail
	}
	switch status {
	case runs.StatusSucceeded:
		if run.PullRequest != nil {
			return "", ""
		}
		if artifact.Stopped != "no_change" {
			return "failed", "the follow-up succeeded without a pull request or a no-change stop"
		}
		if artifact.BaseCommit != "" && artifact.HeadCommit != "" &&
			!strings.EqualFold(strings.TrimSpace(artifact.BaseCommit), strings.TrimSpace(artifact.HeadCommit)) {
			return "failed", "the follow-up reported no_change after a new head commit"
		}
		return "no_change", ""
	case runs.StatusCanceled:
		return "canceled", detail
	case runs.StatusBudgetExhausted:
		return "budget_exhausted", detail
	case runs.StatusFailed:
		if runErrorTimedOut(run.Error) {
			return "timed_out", detail
		}
		return "failed", detail
	default:
		return "", ""
	}
}

func runErrorTimedOut(message *string) bool {
	if message == nil {
		return false
	}
	lower := strings.ToLower(*message)
	return strings.Contains(lower, "timed out") || strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "deadline exceeded")
}

// repoFromPullURL returns owner/repo from a GitHub pull request URL.
func repoFromPullURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "https://")
	trimmed = strings.TrimPrefix(trimmed, "http://")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 5 || !strings.Contains(parts[0], "github") || parts[3] != "pull" {
		return ""
	}
	return parts[1] + "/" + parts[2]
}

func errorPtr(message string) *string {
	return &message
}

// startupFailure describes a WaitReady failure. A startup-budget timeout is
// its own outcome: the node or image never came up, which a reader must be
// able to tell apart from the agent crashing. Other observation failures
// keep the generic message.
func startupFailure(err error, budget time.Duration) string {
	if startupTimedOut(err) {
		return fmt.Sprintf(
			"agent sandbox did not become ready within the %s startup budget", budget,
		)
	}
	// An unpullable image is diagnosed by the adapter and made non-retryable,
	// so the run fails at once with the reason instead of spending the
	// readiness budget on a pull that cannot succeed.
	var pullErr *temporal.ApplicationError
	if errors.As(err, &pullErr) && pullErr.Type() == sandbox.ImagePullErrorType {
		return pullErr.Message()
	}
	return "could not observe the agent sandbox"
}

// startupTimedOut reports whether a WaitReady failure consumed the readiness
// budget rather than failing to observe the Sandbox.
func startupTimedOut(err error) bool {
	var timeoutErr *temporal.TimeoutError
	if errors.As(err, &timeoutErr) {
		switch timeoutErr.TimeoutType() {
		case enumspb.TIMEOUT_TYPE_START_TO_CLOSE, enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE:
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// recordApprovalDecision writes one append-only approval record with the
// authenticated approver's actor fields. The deterministic id makes a retried
// activity a no-op. A ledger failure is logged and does not undo the decision.
func recordApprovalDecision(ctx sdkworkflow.Context, in Input, outcome approvalOutcome) {
	if in.RunID == "" || !outcome.Decided {
		return
	}
	decideCtx, cancel := sdkworkflow.NewDisconnectedContext(ctx)
	defer cancel()
	decideCtx = sdkworkflow.WithActivityOptions(decideCtx, sdkworkflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    3,
		},
	})
	req := RecordDecisionRequest{
		ID:              "run:" + in.RunID + ":approval",
		Kind:            "approval_recorded",
		OccurredAt:      sdkworkflow.Now(ctx),
		CardKey:         in.CardKey,
		ClaimID:         in.ClaimID,
		FencingToken:    in.FencingToken,
		RunID:           in.RunID,
		Outcome:         map[string]any{"decision": string(outcome.Decision), "channel": "api"},
		SourceRunID:     in.RunID,
		ActorKind:       outcome.Approver.Kind,
		ActorID:         outcome.Approver.ID,
		ActorLogin:      outcome.Approver.Login,
		ActorType:       outcome.Approver.ActorType,
		ActorResolution: outcome.Approver.Resolution,
	}
	if in.ExternalRef != nil {
		req.CardProject = in.ExternalRef.Board
		req.CardItem = in.ExternalRef.Item
	}
	var ignored any
	if err := sdkworkflow.ExecuteActivity(
		decideCtx, (*Activities).RecordDecision, req,
	).Get(decideCtx, &ignored); err != nil {
		sdkworkflow.GetLogger(ctx).Warn("record approval decision", "error", err)
	}
}

// Starter starts and cancels run workflows through Temporal.
type Starter struct {
	client         client.Client
	taskQueue      string
	startupTimeout time.Duration
}

var _ runs.Workflow = (*Starter)(nil)

// NewStarter returns a workflow starter on taskQueue. startupTimeout is the
// platform's readiness budget and must be positive; zero uses the default.
func NewStarter(client client.Client, taskQueue string, startupTimeout time.Duration) *Starter {
	if startupTimeout <= 0 {
		startupTimeout = DefaultStartupTimeout
	}
	return &Starter{client: client, taskQueue: taskQueue, startupTimeout: startupTimeout}
}

// Start implements runs.Workflow.
func (s *Starter) Start(ctx context.Context, req runs.StartRequest) error {
	if s == nil || s.client == nil {
		return errors.New("workflow: starter has no Temporal client")
	}
	if req.Run.ID == "" {
		return errors.New("workflow: run id is required")
	}
	if s.taskQueue == "" {
		return errors.New("workflow: task queue is required")
	}

	options := client.StartWorkflowOptions{
		ID:                       req.Run.ID,
		TaskQueue:                s.taskQueue,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowExecutionTimeout: 0,
		// A run's memo carries the fields an operator lists without a query.
		Memo: map[string]any{
			"pod_name":   req.Run.PodName,
			"budget_usd": req.Run.BudgetUSD,
		},
	}
	input := InputFromRequest(req)
	input.StartupTimeout = s.startupTimeout
	if _, err := s.client.ExecuteWorkflow(ctx, options, RunWorkflow, input); err != nil {
		var started *serviceerror.WorkflowExecutionAlreadyStarted
		if errors.As(err, &started) {
			// The workflow id is the run id, so a repeated start is a retry,
			// not a second run.
			return nil
		}
		return fmt.Errorf("workflow: start run %q: %w", req.Run.ID, err)
	}
	return nil
}

// Cancel implements runs.Workflow.
func (s *Starter) Cancel(ctx context.Context, runID string) error {
	if s == nil || s.client == nil {
		return errors.New("workflow: starter has no Temporal client")
	}
	if err := s.client.CancelWorkflow(ctx, runID, ""); err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return runs.ErrNotFound
		}
		return fmt.Errorf("workflow: cancel run %q: %w", runID, err)
	}
	return nil
}

// Approve implements runs.Workflow. The signal is buffered by Temporal, so a
// decision sent before the workflow starts waiting is not lost. A workflow
// with no approval gate ignores it.
func (s *Starter) Approve(
	ctx context.Context, runID string, decision runs.ApprovalDecision, reason string,
) error {
	return s.ApproveAs(ctx, runID, decision, reason, principal.Principal{})
}

// ApproveAs is Approve with the verified approver identity attached, so the
// run's approved_by and the decision ledger name the authenticated caller.
func (s *Starter) ApproveAs(
	ctx context.Context, runID string, decision runs.ApprovalDecision, reason string,
	approver principal.Principal,
) error {
	if s == nil || s.client == nil {
		return errors.New("workflow: starter has no Temporal client")
	}
	if !decision.Valid() {
		return fmt.Errorf("workflow: invalid approval decision %q", decision)
	}
	approvedBy := ""
	if !approver.IsZero() {
		// Prefer the stable subject over provider-asserted display claims.
		approvedBy = approver.ID
		if approvedBy == "" {
			approvedBy = approver.Login
		}
	}
	err := s.client.SignalWorkflow(ctx, runID, "", runs.ApprovalSignalName, ApprovalSignal{
		Decision:   decision,
		Reason:     reason,
		ApprovedBy: approvedBy,
		Approver:   approver,
	})
	if err == nil {
		return nil
	}
	var notFound *serviceerror.NotFound
	if errors.As(err, &notFound) {
		return runs.ErrNotFound
	}
	return fmt.Errorf("workflow: signal approval for run %q: %w", runID, err)
}
