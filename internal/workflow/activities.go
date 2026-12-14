package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/agentarchdev/agentarch/internal/claims"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/metrics"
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
	// SpendSettle is the pause before re-reading spend when the first read
	// is below the budget. Phase 3 measured the spend accounting lag at about
	// one second. Zero disables the re-read.
	SpendSettle time.Duration
	// Metrics records attempt counters and latencies. A nil Metrics records
	// nothing.
	Metrics *metrics.Metrics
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
		RunID:       in.RunID,
		WorkspaceID: in.WorkspaceID,
		ProjectID:   in.ProjectID,
		SpecID:      in.SpecID,
		Agent:       in.Agent,
		IssuedAt:    now,
		ExpiresAt:   now.Add(lifetime),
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
	if in.Definition.Coding() {
		if a.GitTokens == nil {
			return sandbox.RunRef{}, temporal.NewNonRetryableApplicationError(
				"git access is not configured for coding runs", "GitTokenUnavailable", nil,
			)
		}
		token, err := a.GitTokens.Token(ctx, in.WorkspaceID, in.Repository)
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
	started := time.Now()
	ref, err := a.Runtime.Create(ctx, sandbox.RunRequest{
		RunID:           in.RunID,
		Namespace:       namespace,
		SecretName:      "run-" + in.RunID,
		Key:             key,
		Claims:          token,
		Model:           in.Model,
		KeyAlias:        in.KeyAlias,
		Runtime:         in.Definition.Runtime,
		ConfigVersion:   in.ConfigVersion,
		Instructions:    in.Definition.Instructions,
		Skills:          in.Definition.Skills,
		Env:             envVars(in.Definition.Env),
		Image:           in.Definition.Image,
		TeamImage:       in.Definition.TeamImage,
		Kind:            in.Definition.Kind,
		Resources:       sandboxResources(in.Definition.Resources),
		GitToken:        gitToken,
		Task:            in.CardBody,
		CardTitle:       in.CardTitle,
		CardURL:         in.CardURL,
		Repository:      in.Repository,
		SkillsConfigMap: in.SkillsConfigMap,
		MCPServers:      in.MCPServers,
		Lessons:         append([]lesson.Selected(nil), lessons...),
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

// WaitReady watches until the Sandbox is running or has already reached a
// terminal state. It is one activity per run, so the poll loop never adds
// workflow history.
func (a *Activities) WaitReady(ctx context.Context, ref sandbox.RunRef) (sandbox.RunState, error) {
	interval := a.pollInterval()
	for {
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
	for {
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

// ReadArtifact reads the wrapper's result and pull-request markers from the
// run pod's log. It is best effort: a missing pod log leaves the run's status
// and its card comment unchanged.
func (a *Activities) ReadArtifact(ctx context.Context, runID string) (handoff.Artifact, error) {
	if a.Logs == nil {
		return handoff.Artifact{Absent: "the run pod's log reader is not configured"}, nil
	}
	return handoff.ArtifactFromLogs(ctx, a.Logs, runID), nil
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
