package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/mcpconfig"
	"github.com/agentarchdev/agentarch/internal/runs"
)

const (
	maxBodyBytes = 1 << 20
	maxHeaderVal = 255
	// defaultSandboxNamespace is where the chart places run Sandboxes.
	defaultSandboxNamespace = "control-plane"
)

type handlers struct {
	deps  Deps
	locks *keyLocks
}

// createRequest mirrors the contract's RunCreate. Pointers distinguish an
// omitted optional field from an explicit zero.
type createRequest struct {
	WorkspaceID    string            `json:"workspace_id"`
	ProjectID      string            `json:"project_id"`
	SpecID         string            `json:"spec_id"`
	Agent          string            `json:"agent"`
	Model          *string           `json:"model"`
	BudgetUSD      *float64          `json:"budget_usd"`
	TimeoutSeconds *int              `json:"timeout_seconds"`
	ExternalRef    *runs.ExternalRef `json:"external_ref"`
}

func (req createRequest) validate() error {
	switch {
	case req.WorkspaceID == "":
		return errors.New("workspace_id is required")
	case req.ProjectID == "":
		return errors.New("project_id is required")
	case req.SpecID == "":
		return errors.New("spec_id is required")
	case req.Agent == "":
		return errors.New("agent is required")
	case req.Model != nil && strings.TrimSpace(*req.Model) == "":
		return errors.New("model must not be empty when provided")
	case req.BudgetUSD != nil && *req.BudgetUSD <= 0:
		return errors.New("budget_usd must be greater than 0")
	case req.TimeoutSeconds != nil && *req.TimeoutSeconds < 1:
		return errors.New("timeout_seconds must be at least 1")
	case req.ExternalRef != nil && req.ExternalRef.Provider != "github":
		return errors.New("external_ref.provider must be github")
	case req.ExternalRef != nil && req.ExternalRef.Board == "":
		return errors.New("external_ref.board is required")
	case req.ExternalRef != nil && req.ExternalRef.Item == "":
		return errors.New("external_ref.item is required")
	default:
		return nil
	}
}

// resolvedAgent is what a create pinned: the agent definition, the model the
// run will ask for, the workspace policy, the board mapping, the provenance,
// and the version that produced it.
type resolvedAgent struct {
	definition  runs.AgentConfig
	model       string
	modelSource string
	version     string
	board       *factory.BoardSettings
	policy      *factory.Policy
	provenance  factory.Provenance
	// skillsConfigMap is the immutable ConfigMap this run mounts. A later
	// publish writes a different name, so the run keeps what it started with.
	skillsConfigMap string
	// mcpServers are the workspace's declared endpoints. Only the slot names
	// travel; the adapter resolves them to Secrets and renders mcp.json.
	mcpServers map[string]mcpconfig.Server
	// kind, maxExecutionSeconds and resources are the resolved bundle's
	// platform-owned run shape.
	kind                string
	maxExecutionSeconds int
	resources           *runs.Resources
	// repository is the platform-owned clone target for a coding run.
	repository string
}

// boardConfig copies the workspace's board mapping into the run's start
// request. Nil when the workspace declares no board.
func (r resolvedAgent) boardConfig() *runs.BoardConfig {
	if r.board == nil {
		return nil
	}
	return &runs.BoardConfig{
		Provider:      r.board.Provider,
		ProjectNumber: r.board.ProjectNumber,
		SuccessColumn: r.board.SuccessColumn,
		FailureColumn: r.board.FailureColumn,
	}
}

// rejection marks a create the platform refuses before any work, with a
// message that names what is wrong.
type rejection struct{ problem string }

func (r *rejection) Error() string { return r.problem }

// resolveAgent reads the workspace's current snapshot and copies one agent out
// of it. The read happens once, here: the workflow never consults the snapshot,
// so a later change cannot alter an in-flight run.
func (h *handlers) resolveAgent(ctx context.Context, req createRequest) (resolvedAgent, error) {
	if h.deps.Factory == nil {
		return resolvedAgent{}, errors.New("agent definitions are not configured")
	}
	snapshot, err := h.deps.Factory.Current(ctx, req.WorkspaceID)
	if err != nil {
		return resolvedAgent{}, err
	}
	agent, ok := snapshot.Agent(req.Agent)
	if !ok {
		return resolvedAgent{}, &rejection{problem: fmt.Sprintf(
			"agent %q is not defined in factory snapshot %s (version %s)",
			req.Agent, snapshot.Name, snapshot.Version,
		)}
	}

	resolved := resolvedAgent{
		definition: runs.AgentConfig{
			Name:                agent.Name,
			Runtime:             agent.Runtime,
			Image:               agent.Image,
			Model:               agent.Model,
			Skills:              agent.Skills,
			Instructions:        agent.Instructions,
			TeamImage:           agent.TeamImage,
			Env:                 envFromFactory(agent.Env),
			Kind:                agent.Kind,
			MaxExecutionSeconds: agent.MaxExecutionSeconds,
			Resources:           resourcesFromFactory(agent.Resources),
		},
		model:               agent.Model,
		modelSource:         "agent",
		version:             snapshot.Version,
		board:               snapshot.Settings.Board,
		policy:              snapshot.Settings.Policy,
		provenance:          snapshot.Provenance,
		skillsConfigMap:     snapshot.SkillsConfigMap,
		mcpServers:          snapshot.MCPServers,
		kind:                agent.Kind,
		maxExecutionSeconds: agent.MaxExecutionSeconds,
		resources:           resourcesFromFactory(agent.Resources),
	}
	if agent.Coding() {
		// The repository is platform configuration. A coding workspace with
		// no entry is refused before a key is minted: a run that cannot
		// clone has nothing to do.
		repository := strings.TrimSpace(h.deps.Repositories[req.WorkspaceID])
		if repository == "" {
			return resolvedAgent{}, &rejection{problem: fmt.Sprintf(
				"workspace %q runs a coding bundle but has no repository configured; add it to the control plane's repository map",
				req.WorkspaceID,
			)}
		}
		resolved.repository = repository
	}
	if req.Model != nil {
		resolved.model = *req.Model
		resolved.modelSource = "request"
	}
	return resolved, nil
}

// resourcesFromFactory copies a bundle's resource profile into the run's
// shape. Nil stays nil so the template's profile applies.
func resourcesFromFactory(resources *factory.Resources) *runs.Resources {
	if resources == nil {
		return nil
	}
	return &runs.Resources{
		Requests: runs.ResourceList{
			CPU:              resources.Requests.CPU,
			Memory:           resources.Requests.Memory,
			EphemeralStorage: resources.Requests.EphemeralStorage,
		},
		Limits: runs.ResourceList{
			CPU:              resources.Limits.CPU,
			Memory:           resources.Limits.Memory,
			EphemeralStorage: resources.Limits.EphemeralStorage,
		},
	}
}

func envFromFactory(entries []factory.EnvVar) []runs.EnvVar {
	if len(entries) == 0 {
		return nil
	}
	converted := make([]runs.EnvVar, 0, len(entries))
	for _, entry := range entries {
		converted = append(converted, runs.EnvVar{Name: entry.Name, Value: entry.Value})
		if entry.SecretKeyRef != nil {
			converted[len(converted)-1].SecretName = entry.SecretKeyRef.Name
			converted[len(converted)-1].SecretKey = entry.SecretKeyRef.Key
		}
	}
	return converted
}

// runCreated is Run plus the key that is returned exactly once.
type runCreated struct {
	runs.Run
	Key string `json:"key"`
}

func (h *handlers) createRun(w http.ResponseWriter, r *http.Request) {
	// invalid is the outcome unless a branch reaches further: every early
	// return below is a rejected request. The deferred call records exactly
	// one create attempt per request, whatever the exit.
	started := time.Now()
	outcome := "invalid"
	defer func() { h.deps.Metrics.CreateOutcome(outcome, time.Since(started)) }()

	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" || len(idempotencyKey) > maxHeaderVal {
		writeProblem(w, r, http.StatusUnprocessableEntity, "Idempotency-Key header is required and must be at most 255 characters")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body could not be read")
		return
	}
	if len(body) > maxBodyBytes {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body exceeds 1 MiB")
		return
	}

	var req createRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body must contain exactly one JSON object")
		return
	}
	if err := req.validate(); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}

	requestHash := hashRequest(body)

	// Serialize the create and start of one Idempotency-Key, then answer a
	// replay before anything reads the factory. A replay is not a new create:
	// the stored body must come back even if the agent it named has since been
	// removed or renamed by its team.
	unlock := h.locks.lock(idempotencyKey)
	defer unlock()

	creation, found, err := h.deps.Store.Replay(r.Context(), idempotencyKey, requestHash)
	if err != nil {
		if errors.Is(err, runs.ErrIdempotencyConflict) {
			outcome = "conflict"
			writeProblem(w, r, http.StatusConflict, "Idempotency-Key was already used with a different request body")
			return
		}
		outcome = "error"
		if h.deps.Logger != nil {
			h.deps.Logger.Error("read idempotency outcome failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not create the run")
		return
	}
	if found {
		outcome = "replayed"
		w.Header().Set("Location", "/v1/runs/"+creation.Run.ID)
		writeJSON(w, http.StatusCreated, runCreated{Run: creation.Run, Key: creation.Key})
		return
	}

	// A genuinely new create resolves the agent before a key is minted or a
	// run is stored: a missing snapshot or an unknown agent rejects the create
	// with the object and name in the problem, and no pod is ever created.
	resolved, err := h.resolveAgent(r.Context(), req)
	if err != nil {
		var declined *rejection
		var missing *factory.PreflightError
		switch {
		case errors.As(err, &declined), errors.As(err, &missing), errors.Is(err, factory.ErrNotConfigured):
			writeProblem(w, r, http.StatusUnprocessableEntity, err.Error())
		default:
			outcome = "error"
			if h.deps.Logger != nil {
				h.deps.Logger.Error("resolve run agent failed",
					"workspace_id", req.WorkspaceID, "agent", req.Agent, "error", err)
			}
			writeProblem(w, r, http.StatusInternalServerError, "could not resolve the agent definition")
		}
		return
	}

	// The workspace policy bounds this run. The effective values are computed
	// once, here, so the record, the start request, and the key's cap cannot
	// disagree. A refusal creates no run, mints no key, and starts no
	// workflow: there is no run id to look up, so the outcome metric and this
	// log line are the record.
	plan, err := computePolicy(
		req.WorkspaceID, resolved.policy, req, h.deps.KeyTTL,
		policyCeilings{
			TimeoutSeconds: h.deps.PolicyMaxTimeoutSeconds,
			BudgetUSD:      h.deps.PolicyMaxBudgetUSD,
		},
		resolved.maxExecutionSeconds,
	)
	if err != nil {
		var refused *policyRefusal
		if !errors.As(err, &refused) {
			outcome = "error"
			if h.deps.Logger != nil {
				h.deps.Logger.Error("resolve run policy failed",
					"workspace_id", req.WorkspaceID, "error", err)
			}
			writeProblem(w, r, http.StatusInternalServerError, "could not resolve the workspace policy")
			return
		}
		outcome = "policy_rejected"
		if h.deps.Logger != nil {
			h.deps.Logger.Warn("run create refused by workspace policy",
				"workspace_id", req.WorkspaceID,
				"field", refused.field,
				"requested", refused.requested,
				"allowed", refused.allowed,
			)
		}
		writeProblem(w, r, http.StatusUnprocessableEntity, refused.problem)
		return
	}

	// A run's card must belong to the project the workspace is configured for.
	// Checking here, before a key is minted and before any pod exists, turns a
	// handoff-time surprise into a create-time refusal. The workspace's
	// mapping is pinned into the start request so a merge during the run
	// cannot change it.
	if req.ExternalRef != nil {
		switch {
		case resolved.board == nil:
			writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf(
				"workspace %q has no board configuration; add board: to factory.yaml or omit external_ref",
				req.WorkspaceID,
			))
			return
		case resolved.board.ProjectNumber != req.ExternalRef.Board:
			writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf(
				"card %s belongs to project %s, but workspace %q is configured for project %s",
				req.ExternalRef.Item, req.ExternalRef.Board, req.WorkspaceID, resolved.board.ProjectNumber,
			))
			return
		}
	}

	// One coding run per workspace. Two runs on one repository race on
	// branches and pull requests, double the spend, and both need review.
	// There is no queue, so a second create is refused with the active run.
	if resolved.kind == factory.KindCoding {
		activeID, activeErr := h.activeCodingRun(r.Context(), req.WorkspaceID)
		if activeErr != nil {
			outcome = "error"
			if h.deps.Logger != nil {
				h.deps.Logger.Error("read active coding run failed",
					"workspace_id", req.WorkspaceID, "error", activeErr)
			}
			writeProblem(w, r, http.StatusInternalServerError, "could not check for an active coding run")
			return
		}
		if activeID != "" {
			outcome = "coding_busy"
			writeProblem(w, r, http.StatusTooManyRequests, fmt.Sprintf(
				"workspace %q already has an active coding run run-%s; wait for it or cancel it",
				req.WorkspaceID, activeID,
			))
			return
		}
	}

	id, err := newID()
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "could not allocate a run id")
		return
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
		// The resolved snapshot and the model decision travel with the run,
		// so a read shows which definition produced it and whether the
		// request overrode the agent's default. ConfigSource keeps a run
		// auditable after its snapshot is pruned.
		ConfigVersion: resolved.version,
		ConfigSource:  configSource(resolved.provenance),
		ModelSource:   resolved.modelSource,
		Definition:    resolved.definition,
		// The adapter names the Sandbox and its pod run-<id>. Setting it here
		// keeps the create response unchanged now that the workflow creates
		// the Sandbox.
		PodName:   "run-" + id,
		CreatedAt: now,
		UpdatedAt: now,
	}

	// The key is minted before the pod exists, so it gets the Sandbox
	// lifetime plus a minute for the revoke to authenticate after the pod's
	// deadline. A workspace approval gate holds the run before CreateRun, so
	// the key's lifetime also includes that window; otherwise a long approval
	// would expire the key before the pod ever starts. timeout_seconds still
	// measures execution from running.
	keyDuration := runs.KeyLifetime(h.deps.StartupTimeout, plan.Timeout)
	if plan.ApprovalTimeout > 0 {
		keyDuration = runs.KeyLifetimeWithApproval(
			h.deps.StartupTimeout, plan.Timeout, plan.ApprovalTimeout,
		)
	}

	creation, err = h.deps.Store.Create(
		r.Context(),
		run,
		idempotencyKey,
		requestHash,
		func(ctx context.Context) (string, error) {
			generated, err := h.deps.Keys.Generate(ctx, litellm.GenerateRequest{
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
		outcome = "conflict"
		writeProblem(w, r, http.StatusConflict, "Idempotency-Key was already used with a different request body")
		return
	}
	if err != nil {
		outcome = "error"
		if h.deps.Logger != nil {
			h.deps.Logger.Error("create run failed", "run_id", run.ID, "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not create the run")
		return
	}

	if !creation.Replayed {
		namespace := h.deps.SandboxNamespace
		if namespace == "" {
			namespace = defaultSandboxNamespace
		}
		if err := h.deps.Workflow.Start(r.Context(), runs.StartRequest{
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
			cleanupCtx := context.WithoutCancel(r.Context())
			// The start failure is the response; a cleanup failure cannot be
			// reported on top of it, so the key's audit trail and the logs
			// are the record.
			if revokeErr := h.deps.Keys.Delete(cleanupCtx, creation.Key); revokeErr == nil {
				_ = h.deps.Store.Discard(cleanupCtx, creation.Run.ID, idempotencyKey)
			} else {
				// The key outlives the failed start. Keep the run record so
				// the key stays discoverable, but drop the idempotency
				// outcome: a replay must start a fresh run, not report a
				// creation that no workflow owns as a success.
				_ = h.deps.Store.ReleaseIdempotency(cleanupCtx, creation.Run.ID, idempotencyKey)
			}
			writeProblem(w, r, http.StatusInternalServerError, "could not start the run workflow")
			outcome = "start_failed"
			return
		}
	}

	outcome = "created"
	if creation.Replayed {
		outcome = "replayed"
	}
	w.Header().Set("Location", "/v1/runs/"+creation.Run.ID)
	writeJSON(w, http.StatusCreated, runCreated{Run: creation.Run, Key: creation.Key})
}

func (h *handlers) getRun(w http.ResponseWriter, r *http.Request) {
	run, err := h.deps.Projection.Get(r.Context(), r.PathValue("run_id"))
	if errors.Is(err, runs.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		// A 500 must say why in the log; the body stays the generic problem.
		if h.deps.Logger != nil {
			h.deps.Logger.Error("read run failed", "run_id", r.PathValue("run_id"), "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read the run")
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (h *handlers) cancelRun(w http.ResponseWriter, r *http.Request) {
	run, err := h.deps.Projection.Get(r.Context(), r.PathValue("run_id"))
	if errors.Is(err, runs.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "could not read the run")
		return
	}
	if run.Status.Terminal() {
		writeProblem(w, r, http.StatusConflict, "run already reached a terminal state")
		return
	}
	// The workflow is the only status writer. Cancellation reaches it as a
	// Temporal cancel; the deferred cleanup revokes the key and records the
	// canceled status.
	if err := h.deps.Workflow.Cancel(r.Context(), run.ID); errors.Is(err, runs.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "run not found")
		return
	} else if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "could not cancel the run")
		return
	}
	writeJSON(w, http.StatusAccepted, run)
}

// approvalRequest mirrors the contract's RunApproval. The reason is the
// caller's own words and is only recorded in the run's terminal error.
type approvalRequest struct {
	Decision runs.ApprovalDecision `json:"decision"`
	Reason   string                `json:"reason"`
}

func (req approvalRequest) validate() error {
	switch {
	case req.Decision == "":
		return errors.New("decision is required")
	case !req.Decision.Valid():
		return fmt.Errorf("decision must be approve or reject, got %q", req.Decision)
	default:
		return nil
	}
}

// approveRun signals an approval decision to a run waiting for one.
//
// The user verifier is a static bearer token with no subject, so the platform
// cannot say who approved: any holder of the user token can answer, and the
// run records approved_by as empty. The endpoint is the platform's; the tree
// only decides whether a gate exists and how long it waits.
func (h *handlers) approveRun(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body could not be read")
		return
	}
	if len(body) > maxBodyBytes {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body exceeds 1 MiB")
		return
	}

	var req approvalRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body must contain exactly one JSON object")
		return
	}
	if err := req.validate(); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}

	run, err := h.deps.Projection.Get(r.Context(), r.PathValue("run_id"))
	if errors.Is(err, runs.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		if h.deps.Logger != nil {
			h.deps.Logger.Error("read run failed", "run_id", r.PathValue("run_id"), "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read the run")
		return
	}
	if run.Status.Terminal() {
		writeProblem(w, r, http.StatusConflict, "run already reached a terminal state")
		return
	}
	// Pending covers the short window before the workflow's first task sets
	// waiting_for_approval; Temporal buffers the signal. A running run has
	// already passed the gate, and a signal would be ignored, so say so.
	switch run.Status {
	case runs.StatusPending, runs.StatusWaitingForApproval:
	default:
		writeProblem(w, r, http.StatusConflict, "run is not waiting for approval")
		return
	}

	// The workflow is the only writer of the terminal state; this endpoint
	// only delivers the decision.
	if err := h.deps.Workflow.Approve(r.Context(), run.ID, req.Decision, req.Reason); errors.Is(err, runs.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "run not found")
		return
	} else if err != nil {
		if h.deps.Logger != nil {
			h.deps.Logger.Error("signal approval failed", "run_id", run.ID, "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not signal the approval")
		return
	}
	if h.deps.Logger != nil {
		h.deps.Logger.Info("run approval signalled",
			"run_id", run.ID, "decision", req.Decision)
	}
	writeJSON(w, http.StatusAccepted, run)
}

func (h *handlers) revokeRun(w http.ResponseWriter, r *http.Request) {
	key, err := h.deps.Store.Key(r.Context(), r.PathValue("run_id"))
	if errors.Is(err, runs.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "could not read the run")
		return
	}
	// Delete is idempotent: a second revoke of the same run answers 204 and
	// changes nothing. This endpoint never writes run state.
	if err := h.deps.Keys.Delete(r.Context(), key); err != nil {
		// The workflow's own revoke can delete the key between the read and
		// this call, and LiteLLM can answer a transient error for a key that
		// is already gone. Confirm before failing an idempotent replay.
		if _, infoErr := h.deps.Keys.Info(r.Context(), key); errors.Is(infoErr, litellm.ErrKeyNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not revoke the key")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// activeCodingRun returns the id of a coding run in workspace that has not
// reached a terminal state. The store holds the record written at create; the
// projection holds the workflow's current status. A run the projection no
// longer knows is treated as gone, so a control-plane restart does not wedge
// the workspace forever.
func (h *handlers) activeCodingRun(ctx context.Context, workspace string) (string, error) {
	all, err := h.deps.Store.All(ctx)
	if err != nil {
		return "", err
	}
	for _, stored := range all {
		if stored.WorkspaceID != workspace || !stored.Definition.Coding() {
			continue
		}
		status := stored.Status
		if h.deps.Projection != nil {
			current, readErr := h.deps.Projection.Get(ctx, stored.ID)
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

func hashRequest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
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
