package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
)

const (
	maxBodyBytes = 1 << 20
	maxHeaderVal = 255
	// defaultSandboxNamespace is where the chart places run Sandboxes.
	defaultSandboxNamespace = "control-plane"
)

type handlers struct {
	deps Deps
	// create is the platform's one run-creation path. The handler shapes and
	// authenticates; the service owns every rule.
	create *runcreate.Service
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
	Repository     *string           `json:"repository"`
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
	case req.Repository != nil && strings.TrimSpace(*req.Repository) == "":
		return errors.New("repository must not be empty when provided")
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

// runCreateRequest carries the validated body into the creation service. The
// public contract fields stay explicit; the service's internal request may grow
// without widening this one. The requested_by principal comes only from the
// verified request context, never from the body.
func (req createRequest) runCreateRequest(caller principal.Principal) runcreate.Request {
	return runcreate.Request{
		WorkspaceID:    req.WorkspaceID,
		ProjectID:      req.ProjectID,
		SpecID:         req.SpecID,
		Agent:          req.Agent,
		Model:          req.Model,
		BudgetUSD:      req.BudgetUSD,
		TimeoutSeconds: req.TimeoutSeconds,
		Repository:     derefString(req.Repository),
		ExternalRef:    req.ExternalRef,
		RequestedBy:    caller,
	}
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

	// The request hash covers the caller's bytes, so the same Idempotency-Key
	// with a different body is a conflict rather than a replay.
	requestHash := hashRequest(body)

	result, err := h.create.Create(r.Context(), req.runCreateRequest(requestPrincipal(r)), idempotencyKey, requestHash)
	if err != nil {
		var failure *runcreate.Failure
		if errors.As(err, &failure) {
			outcome = failure.Outcome
			writeProblem(w, r, failure.Status, failure.Problem)
			return
		}
		outcome = "error"
		if h.deps.Logger != nil {
			h.deps.Logger.Error("create run failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not create the run")
		return
	}

	outcome = result.Outcome
	w.Header().Set("Location", "/v1/runs/"+result.Creation.Run.ID)
	if result.Creation.Run.Status == runs.StatusQueued {
		writeJSON(w, http.StatusAccepted, result.Creation.Run)
		return
	}
	writeJSON(w, http.StatusCreated, runCreated{Run: result.Creation.Run, Key: result.Creation.Key})
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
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
	if run.Status == runs.StatusQueued {
		if run.Queued == nil {
			run.Queued = &runs.QueuedDispatch{}
		}
		run.Status = runs.StatusCanceled
		run.UpdatedAt = time.Now().UTC()
		message := "canceled before queue dispatch"
		run.Error = &message
		if err := h.deps.Store.Update(r.Context(), run); err != nil {
			writeProblem(w, r, http.StatusInternalServerError, "could not cancel the queued run")
			return
		}
		if h.deps.Claims != nil {
			if err := h.deps.Claims.EndRun(r.Context(), run.ID); err != nil && h.deps.Logger != nil {
				h.deps.Logger.Warn("end claim run for cancelled queued run failed", "run_id", run.ID, "error", err)
			}
		}
		writeJSON(w, http.StatusAccepted, run)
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

// approveRun signals an approval decision to a run waiting for one. When the
// user verifier knows an identity (OIDC/JWT), the verified principal is
// carried into the workflow signal so approved_by and the decision ledger name
// the approver. The dev bearer has no subject, so it records no approver.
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
	// only delivers the decision. A verified caller identity travels with the
	// signal so the run and decision ledger attribute the approval.
	approver := requestPrincipal(r)
	if !approver.IsZero() {
		if as, ok := h.deps.Workflow.(principalApprover); ok {
			err = as.ApproveAs(r.Context(), run.ID, req.Decision, req.Reason, approver)
		} else {
			err = h.deps.Workflow.Approve(r.Context(), run.ID, req.Decision, req.Reason)
		}
	} else {
		err = h.deps.Workflow.Approve(r.Context(), run.ID, req.Decision, req.Reason)
	}
	if errors.Is(err, runs.ErrNotFound) {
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
		if stored, getErr := h.deps.Store.Get(r.Context(), r.PathValue("run_id")); getErr == nil && stored.Status == runs.StatusQueued {
			writeProblem(w, r, http.StatusConflict, "run is queued and has no key yet")
			return
		}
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

func hashRequest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
