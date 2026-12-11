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
	"time"

	"github.com/bolacha/agento/internal/litellm"
	"github.com/bolacha/agento/internal/runs"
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
	Model          string            `json:"model"`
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
	case req.Model == "":
		return errors.New("model is required")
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

// runCreated is Run plus the key that is returned exactly once.
type runCreated struct {
	runs.Run
	Key string `json:"key"`
}

func (h *handlers) createRun(w http.ResponseWriter, r *http.Request) {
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
		Model:       req.Model,
		Status:      runs.StatusPending,
		KeyAlias:    "run-" + id,
		ExternalRef: req.ExternalRef,
		// The adapter names the Sandbox and its pod run-<id>. Setting it here
		// keeps the create response unchanged now that the workflow creates
		// the Sandbox.
		PodName:   "run-" + id,
		CreatedAt: now,
		UpdatedAt: now,
	}
	var timeout time.Duration
	if req.BudgetUSD != nil {
		run.BudgetUSD = *req.BudgetUSD
	}
	if req.TimeoutSeconds != nil {
		timeout = time.Duration(*req.TimeoutSeconds) * time.Second
	}

	if timeout <= 0 {
		timeout = h.deps.KeyTTL
	}
	if timeout <= 0 {
		// A run with neither a timeout nor a configured TTL still needs a
		// bounded pod and token. The chart always sets RUN_KEY_TTL.
		timeout = 24 * time.Hour
	}

	// Serialize the create and start of one Idempotency-Key. A replay that
	// read the outcome while the first attempt was still inside Start could
	// otherwise answer 201 for a run no workflow owns.
	unlock := h.locks.lock(idempotencyKey)
	defer unlock()

	// The key is minted before the pod exists, so its lifetime covers the
	// platform's readiness budget and the run's execution window. The extra
	// minute belongs to scheduling, not to the agent's budget: timeout_seconds
	// still measures execution from running, and the workflow revokes the key
	// at the terminal state, so the longer lifetime costs nothing afterwards.
	keyDuration := keyLifetime(h.deps.StartupTimeout, timeout)

	requestHash := hashRequest(body)
	creation, err := h.deps.Store.Create(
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
		writeProblem(w, r, http.StatusConflict, "Idempotency-Key was already used with a different request body")
		return
	}
	if err != nil {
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
			Run:       creation.Run,
			Namespace: namespace,
			Timeout:   timeout,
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
			return
		}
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

func hashRequest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// keyLifetime is the virtual key's lifetime. The key is minted before the pod
// exists: startup covers scheduling, image pulls, and node provisioning;
// execution is the run's own timeout, counted from running; the minute is
// scheduling slack, not agent budget. The workflow revokes the key at the
// terminal state, so the longer lifetime costs nothing after the run ends.
func keyLifetime(startup, execution time.Duration) time.Duration {
	return startup + execution + time.Minute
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
