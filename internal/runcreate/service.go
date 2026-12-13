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
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/litellm"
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
	// Repositories is the platform-owned workspace-to-repository map.
	Repositories map[string]string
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
	Logger                  *slog.Logger
}

// Service owns run creation. It is safe for concurrent use: creates that share
// an Idempotency-Key serialize on that key, then replay.
type Service struct {
	deps  Deps
	locks *keyLocks
}

// New returns a service. A nil Logger discards failures the client cannot see.
func New(d Deps) *Service {
	return &Service{deps: d, locks: newKeyLocks()}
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
}

// Result is a created or replayed run and the metric label for it.
type Result struct {
	Creation runs.Creation
	Outcome  string
}

// Failure is a create the platform refused or could not finish. Status and
// Problem are the client-facing answer; Outcome is the metric label; Err is
// the cause a handler logs instead of showing.
type Failure struct {
	Status  int
	Problem string
	Outcome string
	Err     error
	// RunID is the run the failure may have left behind. It is set when the
	// create failed after the run was minted, so a caller that holds a
	// reservation can settle that run instead of guessing.
	RunID string
}

// MayHaveCreated reports whether a create failure may have left a run behind,
// and the run id to settle when it knows one.
//
// A refusal happens before anything is minted: an invalid request, a policy
// refusal, a busy coding queue, or an idempotency key used with another body.
// A store or workflow failure can happen after the run record exists, so a
// caller holding budget must settle that id rather than hand the money back.
func MayHaveCreated(err error) (bool, string) {
	var failure *Failure
	if !errors.As(err, &failure) {
		return false, ""
	}
	switch failure.Outcome {
	case "invalid", "policy_rejected", "coding_busy", "conflict":
		return false, ""
	}
	return true, failure.RunID
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return f.Err.Error()
	}
	return f.Problem
}

// Unwrap exposes the cause so a caller can test it with errors.Is.
func (f *Failure) Unwrap() error { return f.Err }

// Create makes the idempotency decision, resolves the definition, applies the
// policy, mints the key, stores the record, and starts the workflow. A
// replayed creation starts nothing.
func (s *Service) Create(ctx context.Context, req Request, idempotencyKey, requestHash string) (Result, error) {
	// Serialize the create and start of one Idempotency-Key, then answer a
	// replay before anything reads the factory. A replay is not a new create:
	// the stored body must come back even if the agent it named has since been
	// removed or renamed by its team.
	unlock := s.locks.lock(idempotencyKey)
	defer unlock()

	creation, found, err := s.deps.Store.Replay(ctx, idempotencyKey, requestHash)
	if err != nil {
		if errors.Is(err, runs.ErrIdempotencyConflict) {
			return Result{}, &Failure{
				Status:  409,
				Problem: "Idempotency-Key was already used with a different request body",
				Outcome: "conflict",
				Err:     err,
			}
		}
		s.logError("read idempotency outcome failed", err)
		return Result{}, &Failure{
			Status:  500,
			Problem: "could not create the run",
			Outcome: "error",
			Err:     err,
		}
	}
	if found {
		return Result{Creation: creation, Outcome: "replayed"}, nil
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
			return Result{}, &Failure{Status: 422, Problem: err.Error(), Outcome: "invalid", Err: err}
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
		return Result{}, &Failure{Status: 422, Problem: refused.problem, Outcome: "policy_rejected", Err: err}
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
			}
		case resolved.board.ProjectNumber != req.ExternalRef.Board:
			return Result{}, &Failure{
				Status: 422,
				Problem: fmt.Sprintf(
					"card %s belongs to project %s, but workspace %q is configured for project %s",
					req.ExternalRef.Item, req.ExternalRef.Board, req.WorkspaceID, resolved.board.ProjectNumber,
				),
				Outcome: "invalid",
			}
		}
	}

	// One coding run per workspace. Two runs on one repository race on
	// branches and pull requests, double the spend, and both need review.
	// There is no queue, so a second create is refused with the active run.
	if resolved.kind == factory.KindCoding {
		activeID, activeErr := s.activeCodingRun(ctx, req.WorkspaceID)
		if activeErr != nil {
			s.logErrorArgs("read active coding run failed", activeErr, "workspace_id", req.WorkspaceID)
			return Result{}, &Failure{
				Status:  500,
				Problem: "could not check for an active coding run",
				Outcome: "error",
				Err:     activeErr,
			}
		}
		if activeID != "" {
			return Result{}, &Failure{
				Status: 429,
				Problem: fmt.Sprintf(
					"workspace %q already has an active coding run run-%s; wait for it or cancel it",
					req.WorkspaceID, activeID,
				),
				Outcome: "coding_busy",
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
	run := runs.Run{
		ID:          id,
		WorkspaceID: req.WorkspaceID,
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
		Definition:    resolved.definition,
		// The adapter names the Sandbox and its pod run-<id>.
		PodName:   "run-" + id,
		CreatedAt: now,
		UpdatedAt: now,
		Stage:     req.Stage,
		Role:      req.Role,
		Parent:    req.Parent,
		ClaimID:   req.ClaimID,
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

	creation, err = s.deps.Store.Create(
		ctx,
		run,
		idempotencyKey,
		requestHash,
		func(ctx context.Context) (string, error) {
			generated, err := s.deps.Keys.Generate(ctx, litellm.GenerateRequest{
				Alias:     run.KeyAlias,
				Models:    []string{run.Model},
				MaxBudget: run.BudgetUSD,
				Duration:  keyDuration,
			})
			if err != nil {
				return "", err
			}
			return generated.Key, nil
		},
	)
	if errors.Is(err, runs.ErrIdempotencyConflict) {
		return Result{}, &Failure{
			Status:  409,
			Problem: "Idempotency-Key was already used with a different request body",
			Outcome: "conflict",
			Err:     err,
		}
	}
	if err != nil {
		s.logErrorArgs("create run failed", err, "run_id", run.ID)
		return Result{}, &Failure{
			Status:  500,
			Problem: "could not create the run",
			Outcome: "error",
			Err:     err,
			// The write may have landed before the error: the id is the one
			// the platform allocated, so a caller can look for it.
			RunID: run.ID,
		}
	}

	if !creation.Replayed {
		namespace := s.deps.SandboxNamespace
		if namespace == "" {
			namespace = defaultSandboxNamespace
		}
		if err := s.deps.Workflow.Start(ctx, runs.StartRequest{
			Run:             creation.Run,
			Namespace:       namespace,
			Timeout:         plan.Timeout,
			ApprovalTimeout: plan.ApprovalTimeout,
			Board:           resolved.boardConfig(),
			SkillsConfigMap: resolved.skillsConfigMap,
			MCPServers:      resolved.mcpServers,
			Repository:      resolved.repository,
		}); err != nil {
			// No workflow will own this key, so revoke it now. Only drop the
			// record once the key is gone: an unrecovered key must stay
			// discoverable, even though a replay would then look like a
			// successful creation. A successful revoke lets a retry with the
			// same Idempotency-Key start a fresh run.
			cleanupCtx := context.WithoutCancel(ctx)
			// The start failure is the response; a cleanup failure cannot be
			// reported on top of it, so the key's audit trail and the logs are
			// the record.
			if revokeErr := s.deps.Keys.Delete(cleanupCtx, creation.Key); revokeErr == nil {
				_ = s.deps.Store.Discard(cleanupCtx, creation.Run.ID, idempotencyKey)
			} else {
				_ = s.deps.Store.ReleaseIdempotency(cleanupCtx, creation.Run.ID, idempotencyKey)
			}
			s.logErrorArgs("start run workflow failed", err, "run_id", creation.Run.ID)
			return Result{}, &Failure{
				Status:  500,
				Problem: "could not start the run workflow",
				Outcome: "start_failed",
				Err:     err,
				// The record is discarded when the key could be revoked, but a
				// failed revoke keeps it: the id is what a caller settles.
				RunID: creation.Run.ID,
			}
		}
	}

	outcome := "created"
	if creation.Replayed {
		outcome = "replayed"
	}
	return Result{Creation: creation, Outcome: outcome}, nil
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

// activeCodingRun returns the id of a coding run in workspace that has not
// reached a terminal state. The store holds the record written at create; the
// projection holds the workflow's current status. A run the projection no
// longer knows is treated as gone, so a control-plane restart does not wedge
// the workspace forever.
func (s *Service) activeCodingRun(ctx context.Context, workspace string) (string, error) {
	all, err := s.deps.Store.All(ctx)
	if err != nil {
		return "", err
	}
	for _, stored := range all {
		if stored.WorkspaceID != workspace || !stored.Definition.Coding() {
			continue
		}
		status := stored.Status
		if s.deps.Projection != nil {
			current, readErr := s.deps.Projection.Get(ctx, stored.ID)
			switch {
			case readErr == nil:
				status = current.Status
			case errors.Is(readErr, runs.ErrNotFound):
				// The workflow record is gone; nothing is running.
				continue
			default:
				return "", readErr
			}
		}
		if !status.Terminal() {
			return stored.ID, nil
		}
	}
	return "", nil
}

// newID returns a random RFC 4122 version 4 UUID.
func newID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}
