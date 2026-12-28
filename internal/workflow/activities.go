package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/claims"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/prmarker"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
)

// Activities are the side effects RunWorkflow is allowed to cause.
//
// Every activity reads the virtual key through Store rather than receiving it
// as an argument, so the key never enters workflow history. The worker runs
// in the control-plane process, which owns the store; a separate worker
// process would need the durable store that Phase 7 adds.
type Activities struct {
	Runtime sandbox.AgentRun
	Keys    litellm.Client
	Store   runs.Store
	Claims  claims.Signer
	// CardClaims is the durable card claim store. Nil keeps pre-claim runs
	// working with no fence check.
	CardClaims cardclaim.Store
	// Decisions is the append-only decision ledger. Nil discards decisions.
	Decisions DecisionStore
	// Handoff lands a finished run on its board card. Nil leaves board
	// handoffs off, which is what a deployment without a board runs.
	Handoff HandoffRunner
	// Cards reads a coding run's card after approval. Nil fails a coding run
	// before its pod.
	Cards CardReader
	// GitTokens mints a coding run's repository credential. Nil fails a
	// coding run before its pod.
	GitTokens GitTokens
	// Logs reads the run pod's log for the result and pull-request markers.
	// Nil records no artifact and still completes the run.
	Logs handoff.Logs
	// Namespace is where the run Sandboxes live.
	Namespace string
	// PollInterval is how often the watch activities read Sandbox state.
	// Zero uses DefaultPollInterval.
	PollInterval time.Duration
	// GitTokenRefreshInterval is how often a live coding/verify run refreshes
	// its repository token. Zero uses DefaultGitTokenRefreshInterval.
	GitTokenRefreshInterval time.Duration
	// Logger records best-effort token refresh failures. Nil discards them.
	Logger *slog.Logger
	// SpendSettle is the pause before re-reading spend when the first read
	// is below the budget. Phase 3 measured the spend accounting lag at about
	// one second. Zero disables the re-read.
	SpendSettle time.Duration
	// Metrics records attempt counters and latencies. A nil Metrics records
	// nothing.
	Metrics *metrics.Metrics
	// PRStops posts the marked card and PR comments for a follow-up run that
	// stopped without changes. Nil records the ledger stop without comments.
	PRStops PRStopWriter
	// Rejections and LessonStarter emit a verify-failure rejection signal and
	// start the lesson workflow when a verifier fails. Optional; nil leaves
	// verify lessons off.
	Rejections    VerifyRejectionRecorder
	LessonStarter LessonWorkflowStarter
}

// VerifyRejectionRecorder writes the create-only rejection signal for a
// verify failure. *rejection.K8s satisfies it in production.
type VerifyRejectionRecorder interface {
	RecordSignal(ctx context.Context, signal rejection.Signal) (bool, error)
}

// LessonWorkflowStarter starts LessonWorkflow by rejection id.
type LessonWorkflowStarter interface {
	StartLesson(ctx context.Context, rejectionID string) error
}

// PRStopWriter posts the marked comments for a stopped pull-request follow-up.
type PRStopWriter interface {
	CommentCard(ctx context.Context, workspace, project, item, body, marker string) error
	CommentPR(ctx context.Context, workspace, repository string, number int, body, marker string) error
}

// PRFeedbackStopRequest is one terminal follow-up stop a run reports.
type PRFeedbackStopRequest struct {
	RunID        string
	CardKey      string
	ClaimID      string
	FencingToken int64
	Workspace    string
	Project      string
	Item         string
	Feedback     runs.PRFeedback
	RequestedBy  principal.Principal
	OccurredAt   time.Time
	// Reason is the stop disposition: no_change, failed, canceled, timed_out,
	// budget_exhausted, or workflow_error. Empty keeps the no_change default
	// for older callers.
	Reason string
	// Detail is a bounded optional reason detail (for example the run error).
	Detail string
}

// RecordPRFeedbackStop records one terminal follow-up stop and posts one
// marked card comment and one marked PR comment. The deterministic id makes a
// retried activity a no-op.
func (a *Activities) RecordPRFeedbackStop(ctx context.Context, req PRFeedbackStopRequest) error {
	if err := a.verifyCardFence(ctx, req.CardKey, req.ClaimID, req.FencingToken); err != nil {
		return err
	}
	key := prmarker.Key(req.Feedback.Repository, req.Feedback.PullRequestNumber, req.Feedback.HeadSHA)
	occurred := req.OccurredAt.UTC()
	if occurred.IsZero() {
		occurred = time.Now().UTC()
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "no_change"
	}
	detail := strings.TrimSpace(req.Detail)
	if len([]rune(detail)) > 300 {
		detail = string([]rune(detail)[:299]) + "…"
	}
	outcome := map[string]any{
		"source":              req.Feedback.Source,
		"repository":          req.Feedback.Repository,
		"pull_request_number": req.Feedback.PullRequestNumber,
		"head_sha":            req.Feedback.HeadSHA,
		"branch":              req.Feedback.Branch,
		"stop_reason":         reason,
		"run_id":              req.RunID,
		"actor_kind":          req.RequestedBy.Kind,
		"actor_type":          req.RequestedBy.ActorType,
	}
	if detail != "" {
		outcome["detail"] = detail
	}
	if req.RequestedBy.Login != "" {
		outcome["actor"] = req.RequestedBy.Login
	}
	if req.Feedback.Actor != "" || req.Feedback.ActorType != "" {
		outcome["sender"] = map[string]any{"login": req.Feedback.Actor, "type": req.Feedback.ActorType}
	}
	if req.Feedback.CheckName != "" || req.Feedback.CheckConclusion != "" || req.Feedback.CheckAppID != 0 {
		check := map[string]any{
			"name": req.Feedback.CheckName, "conclusion": req.Feedback.CheckConclusion, "app": req.Feedback.CheckApp,
		}
		if req.Feedback.CheckAppID != 0 {
			check["app_id"] = req.Feedback.CheckAppID
		}
		if req.Feedback.CheckAppSlug != "" {
			check["app_slug"] = req.Feedback.CheckAppSlug
		}
		if req.Feedback.CheckAppName != "" {
			check["app_name"] = req.Feedback.CheckAppName
		}
		if req.Feedback.CheckSuiteAppID != 0 {
			check["suite_app_id"] = req.Feedback.CheckSuiteAppID
		}
		if req.Feedback.CheckSuiteAppSlug != "" {
			check["suite_app_slug"] = req.Feedback.CheckSuiteAppSlug
		}
		if req.Feedback.CheckSuiteAppName != "" {
			check["suite_app_name"] = req.Feedback.CheckSuiteAppName
		}
		outcome["check"] = check
	}
	if req.Feedback.ReviewID != 0 || req.Feedback.ReviewState != "" {
		outcome["review"] = map[string]any{
			"id": req.Feedback.ReviewID, "state": req.Feedback.ReviewState, "reviewer": req.Feedback.Reviewer,
		}
	}
	if a.Decisions != nil {
		cardProvider := "github"
		_, err := a.Decisions.Append(ctx, ledger.Entry{
			ID:                "pr-fix:" + key + ":stopped",
			Kind:              "pr_fix_stopped",
			OccurredAt:        occurred,
			CardKey:           req.CardKey,
			CardProvider:      cardProvider,
			CardProject:       req.Project,
			CardItem:          req.Item,
			RunID:             req.RunID,
			PullRequestRepo:   req.Feedback.Repository,
			PullRequestNumber: int64(req.Feedback.PullRequestNumber),
			ActorKind:         req.RequestedBy.Kind,
			ActorID:           req.RequestedBy.ID,
			ActorLogin:        req.RequestedBy.Login,
			ActorType:         req.RequestedBy.ActorType,
			ActorResolution:   req.RequestedBy.Resolution,
			Outcome:           outcome,
			Why:               "the follow-up run ended without a successful push; the existing branch and pull request were left unchanged",
			SourceRunID:       req.RunID,
		})
		if err != nil {
			return err
		}
	}
	if a.PRStops == nil {
		return nil
	}
	// The stop marker is scoped to this follow-up run, so a terminal stop
	// always posts after any earlier transient skip, started update, or stop
	// of another follow-up on the same head, while a retry of this activity
	// derives the same marker and stays deduped.
	marker := prmarker.RunStopped(key, req.RunID)
	body := prStopComment(req.Feedback, reason, detail)
	if err := a.PRStops.CommentCard(ctx, req.Workspace, req.Project, req.Item, body+"\n\n<!-- "+marker+" -->", marker); err != nil {
		return err
	}
	return a.PRStops.CommentPR(ctx, req.Workspace, req.Feedback.Repository, req.Feedback.PullRequestNumber, body, marker)
}

func prStopComment(feedback runs.PRFeedback, reason, detail string) string {
	subject := fmt.Sprintf("Pull-request auto-fix stopped for %s#%d", feedback.Repository, feedback.PullRequestNumber)
	if feedback.Source == runs.FeedbackSourceRework {
		subject = fmt.Sprintf("Rework follow-up stopped for %s#%d", feedback.Repository, feedback.PullRequestNumber)
	}
	context := fmt.Sprintf(
		"source: %s; head: %s; disposition: stopped %s",
		feedback.SourceLabel(), strings.TrimSpace(feedback.HeadSHA), reason,
	)
	var outcome string
	switch reason {
	case "no_change":
		outcome = "The follow-up run made no changes, so the existing branch and pull request were left unchanged"
	case "canceled":
		outcome = "The follow-up run was canceled before it completed, so the existing branch and pull request were left unchanged"
	case "budget_exhausted":
		outcome = "The follow-up run exhausted its budget before it completed, so the existing branch and pull request were left unchanged"
	case "timed_out":
		outcome = "The follow-up run timed out before it completed, so the existing branch and pull request were left unchanged"
	case "workflow_error":
		outcome = "The follow-up run ended with a workflow error, so the existing branch and pull request were left unchanged"
	default:
		outcome = "The follow-up run failed before it completed, so the existing branch and pull request were left unchanged"
	}
	if detail != "" {
		return fmt.Sprintf("%s: %s. %s (run detail: %s).", subject, context, outcome, detail)
	}
	return fmt.Sprintf("%s: %s. %s.", subject, context, outcome)
}

// DecisionStore is the ledger seam the run workflow uses.
type DecisionStore interface {
	Append(ctx context.Context, entry ledger.Entry) (ledger.AppendResult, error)
}

// verifyCardFence checks the claim token before a fenced side effect. A stale
// token is non-retryable: retrying cannot make the token current.
func (a *Activities) verifyCardFence(ctx context.Context, cardKey, claimID string, token int64) error {
	if a.CardClaims == nil || cardKey == "" || token == 0 {
		return nil
	}
	if claimID == "" {
		claimID = cardKey
	}
	// Holder identity is deliberately not required here: a card workflow
	// claim is held by card:<claimID>, while a direct run claim is held by
	// run:<runID>. The card, claim id, and fencing token still fence the write.
	if _, err := a.CardClaims.Verify(ctx, cardclaim.VerifyRequest{
		CardKey:      cardKey,
		ClaimID:      claimID,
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

// CreateRun creates the run's Sandbox. It signs the run claims here, so the
// token is minted inside the workflow's ownership rather than in the HTTP
// handler, and reads the key the handler minted from the store.
func (a *Activities) CreateRun(ctx context.Context, in Input) (sandbox.RunRef, error) {
	if a.Runtime == nil {
		return sandbox.RunRef{}, temporal.NewNonRetryableApplicationError(
			"run runtime is not configured", "RuntimeUnavailable", nil,
		)
	}
	key, err := a.key(ctx, in.RunID)
	if err != nil {
		return sandbox.RunRef{}, err
	}

	if in.Timeout <= 0 {
		in.Timeout = 24 * time.Hour
	}
	if in.StartupTimeout <= 0 {
		in.StartupTimeout = DefaultStartupTimeout
	}
	// The Sandbox and its claims exist from create, before the pod does, so
	// both get the startup budget plus the execution window. AwaitFinished
	// still measures execution from running with in.Timeout alone.
	lifetime := in.Lifetime()
	now := time.Now().UTC()
	token, err := a.Claims.Sign(claims.Claims{
		RunID:               in.RunID,
		WorkspaceID:         in.WorkspaceID,
		ProjectID:           in.ProjectID,
		SpecID:              in.SpecID,
		Agent:               in.Agent,
		RequesterKind:       in.RequestedBy.Kind,
		RequesterID:         in.RequestedBy.ID,
		RequesterLogin:      in.RequestedBy.Login,
		RequesterActorType:  in.RequestedBy.ActorType,
		RequesterResolution: in.RequestedBy.Resolution,
		IssuedAt:            now,
		ExpiresAt:           now.Add(lifetime),
	})
	if err != nil {
		return sandbox.RunRef{}, fmt.Errorf("sign claims for run %s: %w", in.RunID, err)
	}

	namespace := in.Namespace
	if namespace == "" {
		namespace = a.Namespace
	}
	// A coding run needs the repository credential only after approval, so
	// it is minted here rather than at create: an unapproved run never holds
	// one. The token goes into the run Secret, not workflow history.
	gitToken := ""
	if in.Definition.Coding() || in.Definition.Verify() {
		if a.GitTokens == nil {
			return sandbox.RunRef{}, temporal.NewNonRetryableApplicationError(
				"git access is not configured for repository runs", "GitTokenUnavailable", nil,
			)
		}
		mint := a.GitTokens.Token
		if in.Definition.Verify() {
			// A verifier only reads the target commit. It never gets the
			// coding token, whose write permission could push or open a PR.
			mint = a.GitTokens.ReadOnlyToken
		}
		token, err := mint(ctx, in.WorkspaceID, in.Repository)
		if err != nil {
			return sandbox.RunRef{}, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("mint git token for workspace %q: %v", in.WorkspaceID, err),
				"GitTokenUnavailable", err,
			)
		}
		gitToken = token
	}
	lessons := in.Lessons
	if len(lessons) == 0 {
		lessons = in.Definition.Lessons
	}
	if err := a.verifyCardFence(ctx, in.CardKey, in.ClaimID, in.FencingToken); err != nil {
		return sandbox.RunRef{}, err
	}
	started := time.Now()
	ref, err := a.Runtime.Create(ctx, sandbox.RunRequest{
		RunID:            in.RunID,
		Namespace:        namespace,
		SecretName:       "run-" + in.RunID,
		Key:              key,
		Claims:           token,
		Model:            in.Model,
		KeyAlias:         in.KeyAlias,
		Runtime:          in.Definition.Runtime,
		ConfigVersion:    in.ConfigVersion,
		Instructions:     in.Definition.Instructions,
		Skills:           in.Definition.Skills,
		Env:              envVars(in.Definition.Env),
		Image:            in.Definition.Image,
		TeamImage:        in.Definition.TeamImage,
		Kind:             in.Definition.Kind,
		Resources:        sandboxResources(in.Definition.Resources),
		GitToken:         gitToken,
		Task:             in.CardBody,
		CardTitle:        in.CardTitle,
		CardURL:          in.CardURL,
		Repository:       in.Repository,
		TargetRunID:      in.TargetRunID,
		TargetCommit:     in.TargetCommit,
		TargetPRURL:      targetPRURL(in.TargetPullRequest),
		TargetPRNumber:   targetPRNumber(in.TargetPullRequest),
		TargetBaseCommit: targetPRBaseCommit(in.TargetPullRequest),
		Branch:           in.Branch,
		Feedback:         combineFeedback(in.Feedback, formatPRFeedback(in.PRFeedback)),
		Checks:           append([]string(nil), in.Definition.Checks...),
		GateCommands:     append([]string(nil), in.Definition.GateCommands...),
		GateFixAttempts:  in.Definition.GateFixAttempts,
		SkillsConfigMap:  in.SkillsConfigMap,
		MCPServers:       in.MCPServers,
		Lessons:          append([]lesson.Selected(nil), lessons...),
		Attributes: sandbox.Attributes{
			WorkspaceID: in.WorkspaceID,
			ProjectID:   in.ProjectID,
			SpecID:      in.SpecID,
			Agent:       in.Agent,
		},
		Timeout: lifetime,
	})
	a.Metrics.SandboxCreate(time.Since(started))
	return ref, err
}

// envVars converts the run's resolved environment to the adapter's shape.
func envVars(env []runs.EnvVar) []sandbox.EnvVar {
	if len(env) == 0 {
		return nil
	}
	converted := make([]sandbox.EnvVar, 0, len(env))
	for _, entry := range env {
		converted = append(converted, sandbox.EnvVar{
			Name:       entry.Name,
			Value:      entry.Value,
			SecretName: entry.SecretName,
			SecretKey:  entry.SecretKey,
		})
	}
	return converted
}

// DefaultGitTokenRefreshInterval rotates a live run's repository token before
// the platform's 30-minute token policy can expire it.
const DefaultGitTokenRefreshInterval = 20 * time.Minute

// tokenRefreshAt returns the next refresh deadline after one attempt. A failed
// refresh is retried after a minute without failing the run; the pod still has
// the previous token while it is valid.
func (a *Activities) tokenRefreshAt(ctx context.Context, ref sandbox.RunRef) time.Time {
	interval := a.GitTokenRefreshInterval
	if interval <= 0 {
		interval = DefaultGitTokenRefreshInterval
	}
	if err := a.refreshGitTokenOnce(ctx, ref); err != nil {
		if a.Logger != nil {
			a.Logger.Error("refresh run git token failed", "run", ref.Name, "error", err)
		}
		return time.Now().Add(time.Minute)
	}
	return time.Now().Add(interval)
}

func (a *Activities) refreshGitTokenOnce(ctx context.Context, ref sandbox.RunRef) error {
	if a.Store == nil || a.GitTokens == nil || a.Runtime == nil {
		return nil
	}
	refresher, ok := a.Runtime.(sandbox.GitTokenRefresher)
	if !ok {
		return nil
	}
	runID := strings.TrimPrefix(ref.Name, "run-")
	if runID == "" || runID == ref.Name {
		return nil
	}
	run, err := a.Store.Get(ctx, runID)
	if err != nil {
		return err
	}
	if !run.Definition.Coding() && !run.Definition.Verify() {
		return nil
	}
	repository := strings.TrimSpace(run.Repository)
	if repository == "" {
		return nil
	}
	readOnly := run.Definition.Verify()
	mint := a.GitTokens.Token
	if readOnly {
		mint = a.GitTokens.ReadOnlyToken
	}
	if fresh, ok := a.GitTokens.(interface {
		RefreshToken(context.Context, string, string, bool) (string, error)
	}); ok {
		token, err := fresh.RefreshToken(ctx, run.WorkspaceID, repository, readOnly)
		if err != nil {
			return err
		}
		return refresher.RefreshGitToken(ctx, ref, token)
	}
	token, err := mint(ctx, run.WorkspaceID, repository)
	if err != nil {
		return err
	}
	return refresher.RefreshGitToken(ctx, ref, token)
}

// WaitReady watches until the Sandbox is running or has already reached a
// terminal state. It is one activity per run, so the poll loop never adds
// workflow history.
func (a *Activities) WaitReady(ctx context.Context, ref sandbox.RunRef) (sandbox.RunState, error) {
	interval := a.pollInterval()
	nextTokenRefresh := time.Now().Add(a.gitTokenRefreshInterval())
	for {
		if !time.Now().Before(nextTokenRefresh) {
			nextTokenRefresh = a.tokenRefreshAt(ctx, ref)
		}
		activity.RecordHeartbeat(ctx, ref.Name)

		state, err := a.Runtime.Status(ctx, ref)
		if err != nil {
			if errors.Is(err, sandbox.ErrRunNotFound) {
				return sandbox.RunFailed, fmt.Errorf("sandbox %s disappeared before becoming ready: %w", ref.Name, err)
			}
			// A bad image reference cannot be fixed by waiting. Surface the
			// adapter's diagnosis as non-retryable so the readiness budget is
			// not spent on a pull that will never succeed.
			var pullErr *sandbox.ImagePullError
			if errors.As(err, &pullErr) {
				return sandbox.RunFailed, temporal.NewNonRetryableApplicationError(
					pullErr.Error(), sandbox.ImagePullErrorType, pullErr,
				)
			}
			return "", err
		}
		switch state {
		case sandbox.RunRunning, sandbox.RunSucceeded, sandbox.RunFailed, sandbox.RunCanceled:
			return state, nil
		}

		if err := sleepContext(ctx, interval); err != nil {
			return "", err
		}
	}
}

// AwaitFinished watches until the Sandbox reports a terminal condition. It
// heartbeats on every poll, so a worker restart retries the activity and
// re-watches without growing workflow history.
func (a *Activities) AwaitFinished(ctx context.Context, ref sandbox.RunRef) (sandbox.RunState, error) {
	interval := a.pollInterval()
	last := sandbox.RunPending
	nextTokenRefresh := time.Now().Add(a.gitTokenRefreshInterval())
	for {
		if !time.Now().Before(nextTokenRefresh) {
			nextTokenRefresh = a.tokenRefreshAt(ctx, ref)
		}
		activity.RecordHeartbeat(ctx, ref.Name, string(last))

		state, err := a.Runtime.Status(ctx, ref)
		if err != nil {
			if errors.Is(err, sandbox.ErrRunNotFound) {
				// shutdownPolicy: Delete can remove the Sandbox before a poll
				// sees Finished. Without a terminal condition the run cannot
				// be proven successful, so report failure rather than guess.
				return sandbox.RunFailed, nil
			}
			return "", err
		}
		switch state {
		case sandbox.RunSucceeded, sandbox.RunFailed, sandbox.RunCanceled:
			return state, nil
		case sandbox.RunRunning:
			last = state
		}

		if err := sleepContext(ctx, interval); err != nil {
			return "", err
		}
	}
}

// CancelRun suspends the Sandbox after a canceled workflow. It is
// best-effort: a missing Sandbox means the pod is already gone.
func (a *Activities) CancelRun(ctx context.Context, ref sandbox.RunRef) error {
	if a.Runtime == nil {
		return nil
	}
	err := a.Runtime.Cancel(ctx, ref)
	if errors.Is(err, sandbox.ErrRunNotFound) {
		return nil
	}
	return err
}

// RevokeKey deletes the run's virtual key. Delete is idempotent, so a replay
// after a partially completed revoke succeeds without a second effect.
//
// A missing key record is non-retryable: the in-memory store lost it on a
// control-plane restart, and no number of retries can recover it. The
// workflow ends with this error instead of retrying for the retention window.
func (a *Activities) RevokeKey(ctx context.Context, runID string) error {
	started := time.Now()
	key, err := a.key(ctx, runID)
	if err != nil {
		a.Metrics.KeyRevoke("missing_key", time.Since(started))
		return err
	}
	if err := a.Keys.Delete(ctx, key); err != nil {
		a.Metrics.KeyRevoke("error", time.Since(started))
		return fmt.Errorf("revoke key for run %s: %w", runID, err)
	}
	a.Metrics.KeyRevoke("revoked", time.Since(started))
	return nil
}

// ClassifyBudget reports whether the run spent its whole budget. A missing
// key is treated as "cannot classify": revocation reports that failure.
func (a *Activities) ClassifyBudget(ctx context.Context, runID string, budgetUSD float64) (bool, error) {
	key, err := a.key(ctx, runID)
	if err != nil {
		return false, nil
	}

	info, err := a.Keys.Info(ctx, key)
	if errors.Is(err, litellm.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read spend for run %s: %w", runID, err)
	}

	limit := info.MaxBudget
	if limit <= 0 {
		limit = budgetUSD
	}
	if limit <= 0 {
		return false, nil
	}
	if info.Spend >= limit {
		a.Metrics.RunSpend(info.Spend)
		return true, nil
	}

	if a.SpendSettle > 0 {
		if err := sleepContext(ctx, a.SpendSettle); err != nil {
			return false, err
		}
		// Spend accounting lags the request by about a second. If the first
		// read was below the cap, read once more before deciding.
		settled, err := a.Keys.Info(ctx, key)
		if err == nil && settled.MaxBudget > 0 {
			info = settled
		}
	}
	a.Metrics.RunSpend(info.Spend)
	return info.Spend >= limit, nil
}

// HandoffBoard lands the run on its card. It is a thin adapter over the
// handoff service so the workflow only sees plain values.
//
// A nil runner is non-retryable: a deployment without a board should not burn
// twenty attempts proving it. A permanent failure is non-retryable too, so the
// run records why its card did not move instead of retrying a configuration
// mistake or a board that already answered.
func (a *Activities) HandoffBoard(ctx context.Context, req HandoffRequest) (HandoffOutcome, error) {
	if a.Handoff == nil {
		a.Metrics.BoardHandoff("not_configured")
		return HandoffOutcome{}, temporal.NewNonRetryableApplicationError(
			"board handoff is not configured", "BoardUnavailable", nil,
		)
	}
	outcome, err := a.Handoff.Handoff(ctx, req.toHandoff())
	result := HandoffOutcome{
		Column:    outcome.Column,
		Moved:     outcome.Moved,
		Commented: outcome.Commented,
		// Kept, KeptAtHuman and Found are the whole answer when the handoff left
		// the card where it found it: the workflow logs them and a reader of the
		// log needs to see that the move was declined, why, and where the card was.
		Kept:        outcome.Kept,
		KeptAtHuman: outcome.KeptAtHuman,
		Found:       outcome.Found,
	}
	if err != nil {
		if errors.Is(err, handoff.ErrPermanent) {
			a.Metrics.BoardHandoff("unconfirmed")
			// No cause: the message already carries the reason, and a cause
			// chain would only have to survive Temporal's serialization to
			// say the same thing.
			return result, temporal.NewNonRetryableApplicationError(err.Error(), "BoardHandoffPermanent", nil)
		}
		a.Metrics.BoardHandoff("error")
		return result, err
	}
	if outcome.Moved {
		a.Metrics.BoardHandoff("moved")
	} else {
		// The handoff succeeded without needing a move: the card was already
		// in the target column.
		a.Metrics.BoardHandoff("unchanged")
	}
	return result, nil
}

// sandboxResources converts the run's resolved profile to the adapter's shape.
func sandboxResources(resources *runs.Resources) *sandbox.Resources {
	if resources == nil {
		return nil
	}
	return &sandbox.Resources{
		Requests: sandbox.ResourceList{
			CPU:              resources.Requests.CPU,
			Memory:           resources.Requests.Memory,
			EphemeralStorage: resources.Requests.EphemeralStorage,
		},
		Limits: sandbox.ResourceList{
			CPU:              resources.Limits.CPU,
			Memory:           resources.Limits.Memory,
			EphemeralStorage: resources.Limits.EphemeralStorage,
		},
	}
}

// ReadCard reads the card a coding run implements. It runs after approval and
// before the Sandbox, so a card the board credential cannot read fails the run
// with no pod and no spend.
func (a *Activities) ReadCard(ctx context.Context, req CardRequest) (Card, error) {
	if a.Cards == nil {
		return Card{}, temporal.NewNonRetryableApplicationError(
			"the board card reader is not configured", "CardReaderUnavailable", nil,
		)
	}
	card, err := a.Cards.Read(ctx, req)
	if err != nil {
		return Card{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("read card %s: %v", req.Item, err), "CardReadFailed", err,
		)
	}
	if card.Title == "" && card.Body == "" {
		return Card{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("card %s has no body or title to implement", req.Item), "CardEmpty", nil,
		)
	}
	if len(card.Body) > MaxCardBytes {
		return Card{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("card %s body is %d bytes, at most %d", req.Item, len(card.Body), MaxCardBytes),
			"CardTooLarge", nil,
		)
	}
	return card, nil
}

// MaxCardBytes bounds the card body the platform copies into a run. It matches
// the instructions cap: a truncated task would hide part of the request.
const MaxCardBytes = 64 * 1024

// LinkPullRequestRequest asks for one pull request to be linked under the
// run's card claim. HeadCommit may be empty when the wrapper printed no
// head-commit marker; an empty value is never fabricated.
type LinkPullRequestRequest struct {
	RunID        string
	CardKey      string
	ClaimID      string
	FencingToken int64
	Repo         string
	Number       int64
	URL          string
	HeadCommit   string
	// Branch and OriginalRunID identify the server-generated run branch and
	// the run that opened it. A follow-up keeps both while moving the linked
	// run and head commit forward.
	Branch        string
	OriginalRunID string
	// FollowUp marks a same-card follow-up run updating the linked PR head.
	FollowUp bool
}

// LinkPullRequest verifies the claim fence, then inserts the pull-request link
// idempotently. A stale token refuses the link and records nothing.
func (a *Activities) LinkPullRequest(ctx context.Context, req LinkPullRequestRequest) error {
	if req.CardKey == "" || req.FencingToken == 0 || a.CardClaims == nil {
		return nil
	}
	if req.Repo == "" || req.Number <= 0 || req.URL == "" {
		return nil
	}
	if err := a.verifyCardFence(ctx, req.CardKey, req.ClaimID, req.FencingToken); err != nil {
		return err
	}
	return a.CardClaims.LinkPullRequest(ctx, cardclaim.PullRequestLink{
		CardKey:       req.CardKey,
		ClaimID:       req.ClaimID,
		FencingToken:  req.FencingToken,
		RunID:         req.RunID,
		Repo:          req.Repo,
		Number:        req.Number,
		URL:           req.URL,
		HeadCommit:    req.HeadCommit,
		Branch:        req.Branch,
		OriginalRunID: req.OriginalRunID,
		FollowUp:      req.FollowUp,
	})
}

// EndClaimRun marks the run ended in claim_runs on every terminal path. It is
// idempotent and best effort; an unknown run is left alone.
func (a *Activities) EndClaimRun(ctx context.Context, runID string) error {
	if a.CardClaims == nil || runID == "" {
		return nil
	}
	return a.CardClaims.EndRun(ctx, runID)
}

func targetPRURL(pr *runs.PullRequest) string {
	if pr == nil {
		return ""
	}
	return pr.URL
}

func targetPRNumber(pr *runs.PullRequest) int {
	if pr == nil {
		return 0
	}
	return pr.Number
}

func targetPRBaseCommit(pr *runs.PullRequest) string {
	if pr == nil {
		return ""
	}
	return strings.TrimSpace(pr.BaseCommit)
}

// combineFeedback joins a rework note and pull-request feedback without
// dropping either; the wrapper bounds the final value again.
func combineFeedback(parts ...string) string {
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if text := strings.TrimSpace(part); text != "" {
			cleaned = append(cleaned, text)
		}
	}
	return strings.Join(cleaned, "\n\n")
}

// formatPRFeedback renders bounded feedback facts for the wrapper. The wrapper
// treats the value as untrusted input and keeps it out of its rules.
func formatPRFeedback(feedback *runs.PRFeedback) string {
	if feedback == nil {
		return ""
	}
	var b strings.Builder
	if source := strings.TrimSpace(feedback.Source); source != "" {
		fmt.Fprintf(&b, "Source: %s\n", source)
	}
	if feedback.Repository != "" || feedback.PullRequestNumber > 0 {
		fmt.Fprintf(&b, "Pull request: %s#%d\n", feedback.Repository, feedback.PullRequestNumber)
	}
	if feedback.HeadSHA != "" {
		fmt.Fprintf(&b, "Head: %s\n", feedback.HeadSHA)
	}
	if feedback.Branch != "" {
		fmt.Fprintf(&b, "Branch: %s\n", feedback.Branch)
	}
	if feedback.CheckName != "" || feedback.CheckConclusion != "" {
		fmt.Fprintf(&b, "Check: %s (%s) by %s\n", feedback.CheckName, feedback.CheckConclusion, feedback.CheckApp)
	}
	if feedback.ReviewState != "" && feedback.Reviewer != "" {
		fmt.Fprintf(&b, "Review: %s by %s\n", feedback.ReviewState, feedback.Reviewer)
	} else if feedback.Reviewer != "" {
		fmt.Fprintf(&b, "Reviewer: %s\n", feedback.Reviewer)
	}
	if text := strings.TrimSpace(feedback.Text); text != "" {
		fmt.Fprintf(&b, "Details:\n%s\n", text)
	}
	return strings.TrimSpace(b.String())
}

// VerificationRecordRequest is the structured verification ledger write.
type VerificationRecordRequest struct {
	OccurredAt        time.Time
	RunID             string
	CardKey           string
	ClaimID           string
	FencingToken      int64
	CardProject       string
	CardItem          string
	TargetRunID       string
	TargetCommit      string
	PullRequestURL    string
	PullRequestNumber int64
	PullRequestRepo   string
	Workspace         string
	Repository        string
	VerifierAgent     string
	VerifierModel     string
	VerifierImage     string
	Result            string
	Findings          []byte
	Reason            string
	// Advisory marks a read-only specialist analysis run: its verification is
	// recorded but it emits no rejection or lesson signal for the target run.
	Advisory bool
}

// RecordVerification appends verification_recorded with both implementer and
// verifier identity, the exact checked commit, result and findings.
func (a *Activities) RecordVerification(ctx context.Context, req VerificationRecordRequest) error {
	if req.FencingToken != 0 {
		if err := a.verifyCardFence(ctx, req.CardKey, req.ClaimID, req.FencingToken); err != nil {
			return err
		}
	}
	if a.Decisions == nil {
		a.recordVerifyLesson(ctx, req)
		return nil
	}
	implementerModel, implementerImage := "", ""
	if a.Store != nil && req.TargetRunID != "" {
		if target, err := a.Store.Get(ctx, req.TargetRunID); err == nil {
			implementerModel = target.Model
			implementerImage = target.Definition.Image
			if implementerModel == "" {
				implementerModel = target.Definition.Model
			}
		}
	}
	outcome := map[string]any{
		"target_run_id":     req.TargetRunID,
		"verify_run_id":     req.RunID,
		"target_commit":     req.TargetCommit,
		"head_commit":       req.TargetCommit,
		"implementer_model": implementerModel,
		"implementer_image": implementerImage,
		"verifier_agent":    req.VerifierAgent,
		"verifier_model":    req.VerifierModel,
		"verifier_image":    req.VerifierImage,
		"result":            req.Result,
	}
	if len(req.Findings) > 0 {
		outcome["findings"] = json.RawMessage(req.Findings)
	}
	occurred := req.OccurredAt.UTC()
	if occurred.IsZero() {
		occurred = time.Now().UTC()
	}
	_, err := a.Decisions.Append(ctx, ledger.Entry{
		ID:                "verification:" + req.RunID,
		Kind:              "verification_recorded",
		OccurredAt:        occurred,
		CardKey:           req.CardKey,
		CardProvider:      "github",
		CardProject:       req.CardProject,
		CardItem:          req.CardItem,
		RunID:             req.RunID,
		SourceRunID:       req.TargetRunID,
		PullRequestURL:    req.PullRequestURL,
		PullRequestNumber: req.PullRequestNumber,
		PullRequestRepo:   req.PullRequestRepo,
		Outcome:           outcome,
	})
	if err != nil {
		return err
	}
	a.recordVerifyLesson(ctx, req)
	return nil
}

// recordVerifyLesson turns a failed independent verification into a bounded
// rejection signal and starts the lesson workflow. It is best effort: the
// verification ledger remains the authoritative result and a lesson-store
// outage must not turn a recorded verify failure into an unrecorded one.
func (a *Activities) recordVerifyLesson(ctx context.Context, req VerificationRecordRequest) {
	if req.Advisory || a.Rejections == nil || a.LessonStarter == nil || !strings.EqualFold(strings.TrimSpace(req.Result), "fail") {
		return
	}
	workspace := strings.TrimSpace(req.Workspace)
	repository := strings.TrimSpace(req.PullRequestRepo)
	if repository == "" {
		repository = strings.TrimSpace(req.Repository)
	}
	if workspace == "" || repository == "" || req.PullRequestNumber <= 0 || strings.TrimSpace(req.RunID) == "" {
		return
	}
	runID := strings.TrimSpace(req.TargetRunID)
	if runID == "" {
		runID = strings.TrimSpace(req.RunID)
	}
	reason := verificationFailureReason(req)
	reviewer := sanitizeReviewer(req.VerifierAgent)
	occurred := req.OccurredAt.UTC()
	if occurred.IsZero() {
		occurred = time.Now().UTC()
	}
	eventKey := strings.ToLower(repository) + "#verify-" + strings.TrimSpace(req.RunID)
	signal := rejection.Signal{
		RejectionID:      rejection.ID(rejection.SourceVerify, eventKey),
		Source:           rejection.SourceVerify,
		ProviderEventKey: eventKey,
		DeliveryID:       "verify-" + strings.TrimSpace(req.RunID),
		Workspace:        workspace,
		RunID:            runID,
		Repository:       repository,
		PullRequest:      int(req.PullRequestNumber),
		PullRequestURL:   strings.TrimSpace(req.PullRequestURL),
		Reviewer:         reviewer,
		ReceivedAt:       occurred,
		Disposition:      rejection.DispositionVerifyFailed,
		Reason:           reason,
	}
	if _, err := a.Rejections.RecordSignal(ctx, signal); err != nil {
		if a.Logger != nil {
			a.Logger.Warn("record verify rejection signal failed", "verify_run", req.RunID, "error", err)
		}
		return
	}
	if err := a.LessonStarter.StartLesson(ctx, signal.RejectionID); err != nil && a.Logger != nil {
		a.Logger.Warn("start verify lesson workflow failed", "verify_run", req.RunID, "error", err)
	}
}

// verificationFailureReason extracts a bounded single-line reason from the
// failed verification findings, falling back to the wrapper's outcome reason.
func verificationFailureReason(req VerificationRecordRequest) string {
	var findings struct {
		Issues []string `json:"issues"`
		Review string   `json:"review"`
	}
	if len(req.Findings) > 0 {
		_ = json.Unmarshal(req.Findings, &findings)
	}
	parts := make([]string, 0, 2)
	if len(findings.Issues) > 0 {
		parts = append(parts, strings.Join(findings.Issues, "; "))
	} else if reason := strings.TrimSpace(req.Reason); reason != "" {
		parts = append(parts, reason)
	}
	if review := strings.TrimSpace(findings.Review); review != "" {
		parts = append(parts, "review: "+review)
	}
	if len(parts) == 0 {
		parts = append(parts, "verification failed")
	}
	text := strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
	if len([]rune(text)) > rejection.MaxReasonChars {
		runes := []rune(text)
		text = strings.TrimSpace(string(runes[:rejection.MaxReasonChars-3])) + "..."
	}
	return text
}

func sanitizeReviewer(raw string) string {
	var b strings.Builder
	lastHyphen := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastHyphen = false
		case r == '-' || r == '_' || r == ' ':
			if b.Len() > 0 && !lastHyphen {
				b.WriteByte('-')
				lastHyphen = true
			}
		}
	}
	value := strings.Trim(b.String(), "-")
	if len(value) > 39 {
		value = strings.Trim(value[:39], "-")
	}
	if value == "" {
		return "verifier"
	}
	return value
}

// RecordDecisionRequest is the serializable ledger write a run makes.
type RecordDecisionRequest struct {
	ID                string
	Kind              string
	OccurredAt        time.Time
	CardKey           string
	ClaimID           string
	FencingToken      int64
	CardProject       string
	CardItem          string
	RunID             string
	PullRequestRepo   string
	PullRequestNumber int64
	PullRequestURL    string
	HeadCommit        string
	Outcome           any
	Why               string
	SourceRunID       string
	// Actor fields identify the authenticated caller behind the decision when
	// one is known (for example an OIDC approver).
	ActorKind       string
	ActorID         string
	ActorLogin      string
	ActorType       string
	ActorResolution string
}

// RecordDecision appends one immutable decision. The deterministic id makes a
// retried activity a no-op.
func (a *Activities) RecordDecision(ctx context.Context, req RecordDecisionRequest) error {
	if a.Decisions == nil {
		return nil
	}
	if req.FencingToken != 0 {
		if err := a.verifyCardFence(ctx, req.CardKey, req.ClaimID, req.FencingToken); err != nil {
			return err
		}
	}
	occurred := req.OccurredAt
	if occurred.IsZero() {
		occurred = time.Now().UTC()
	}
	outcome := req.Outcome
	if req.HeadCommit != "" {
		if existing, ok := outcome.(map[string]any); ok {
			copied := make(map[string]any, len(existing)+1)
			for k, v := range existing {
				copied[k] = v
			}
			copied["head_commit"] = req.HeadCommit
			outcome = copied
		}
	}
	_, err := a.Decisions.Append(ctx, ledger.Entry{
		ID:                req.ID,
		Kind:              req.Kind,
		OccurredAt:        occurred,
		CardKey:           req.CardKey,
		CardProvider:      "github",
		CardProject:       req.CardProject,
		CardItem:          req.CardItem,
		RunID:             req.RunID,
		PullRequestRepo:   req.PullRequestRepo,
		PullRequestNumber: req.PullRequestNumber,
		PullRequestURL:    req.PullRequestURL,
		ActorKind:         req.ActorKind,
		ActorID:           req.ActorID,
		ActorLogin:        req.ActorLogin,
		ActorType:         req.ActorType,
		ActorResolution:   req.ActorResolution,
		Outcome:           outcome,
		Why:               req.Why,
		SourceRunID:       req.SourceRunID,
	})
	return err
}

// ReadArtifact reads the wrapper's result and pull-request markers from the
// run pod's log. It is best effort: a missing pod log leaves the run's status
// and its card comment unchanged.
func (a *Activities) ReadArtifact(ctx context.Context, runID string) (handoff.Artifact, error) {
	if a.Logs == nil {
		return handoff.Artifact{Absent: "the run pod's log reader is not configured"}, nil
	}
	return handoff.ArtifactFromLogs(ctx, a.Logs, runID), nil
}

// SpendObservation is what one run key reports about spend. Known is false
// when the key is missing or the proxy has no priced reading yet; callers
// record the unknown rather than treating it as zero.
type SpendObservation struct {
	SpendUSD float64
	Known    bool
	Source   string
}

// ObserveRunSpend reads the run key's total spend before revocation deletes it.
// A missing or already deleted key is an unknown reading, not an error: the
// report surfaces that row as spend not yet reported.
func (a *Activities) ObserveRunSpend(ctx context.Context, runID string) (SpendObservation, error) {
	if a == nil || a.Store == nil || a.Keys == nil {
		return SpendObservation{Source: "unavailable"}, nil
	}
	key, err := a.Store.Key(ctx, runID)
	if errors.Is(err, runs.ErrNotFound) {
		return SpendObservation{Source: "missing_key"}, nil
	}
	if err != nil {
		return SpendObservation{}, err
	}
	if strings.TrimSpace(key) == "" {
		return SpendObservation{Source: "missing_key"}, nil
	}
	info, err := a.Keys.Info(ctx, key)
	if errors.Is(err, litellm.ErrKeyNotFound) {
		return SpendObservation{Source: "key_deleted"}, nil
	}
	if err != nil {
		return SpendObservation{}, err
	}
	return SpendObservation{SpendUSD: info.Spend, Known: true, Source: "key"}, nil
}

func (a *Activities) key(ctx context.Context, runID string) (string, error) {
	if a.Store == nil {
		return "", temporal.NewNonRetryableApplicationError(
			"run store is not configured", "KeyUnavailable", nil,
		)
	}
	key, err := a.Store.Key(ctx, runID)
	if errors.Is(err, runs.ErrNotFound) {
		return "", temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("run %s has no key record; the control-plane in-memory store lost it", runID),
			"KeyUnavailable", err,
		)
	}
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("run %s has an empty key record", runID), "KeyUnavailable", nil,
		)
	}
	return key, nil
}

func (a *Activities) gitTokenRefreshInterval() time.Duration {
	if a.GitTokenRefreshInterval > 0 {
		return a.GitTokenRefreshInterval
	}
	return DefaultGitTokenRefreshInterval
}

func (a *Activities) pollInterval() time.Duration {
	if a.PollInterval > 0 {
		return a.PollInterval
	}
	return DefaultPollInterval
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
