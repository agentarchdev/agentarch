package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

// runtimeBuildCreate is the public POST /v1/runtime-builds body. Trigger is
// accepted only as the server-controlled read-only value "request"; a caller
// can never request a base_update build.
type runtimeBuildCreate struct {
	Repository string   `json:"repository"`
	Commit     string   `json:"commit"`
	Runtime    string   `json:"runtime"`
	RecipePath string   `json:"recipe_path"`
	Platforms  []string `json:"platforms"`
	Trigger    string   `json:"trigger"`
}

func (h *handlers) runtimeBuildService(w http.ResponseWriter, r *http.Request) *runtimebuild.Service {
	if h.deps.RuntimeBuilds == nil || !h.deps.RuntimeBuilds.Enabled() {
		writeProblem(w, r, http.StatusServiceUnavailable, "runtime builder is not enabled in this deployment")
		return nil
	}
	return h.deps.RuntimeBuilds
}

func runtimeBuildsAuthorized(svc *runtimebuild.Service, r *http.Request) bool {
	p := requestPrincipal(r)
	dev := p.IsZero()
	return runtimebuild.PrincipalAllowed(svc.Config.Normalize().AllowedPrincipals, dev, p.ID, p.Login)
}

func writeRuntimeBuildFailure(w http.ResponseWriter, r *http.Request, failure *runtimebuild.FailureError) {
	detail := strings.TrimSpace(failure.Message)
	if failure.Reason != "" {
		if detail == "" {
			detail = failure.Reason
		} else if !strings.HasPrefix(detail, failure.Reason) {
			detail = failure.Reason + ": " + detail
		}
	}
	if detail == "" {
		detail = "runtime build request failed"
	}
	writeProblem(w, r, failure.Status, detail)
}

func decodeRuntimeBuildBody(r *http.Request, into any, allowEmpty bool) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return errors.New("request body could not be read")
	}
	if len(body) > maxBodyBytes {
		return errors.New("request body exceeds 1 MiB")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return errors.New("request body is required")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain exactly one JSON object")
	}
	return nil
}

func (h *handlers) createRuntimeBuild(w http.ResponseWriter, r *http.Request) {
	svc := h.runtimeBuildService(w, r)
	if svc == nil {
		return
	}
	if !runtimeBuildsAuthorized(svc, r) {
		writeProblem(w, r, http.StatusForbidden, "caller is not allowed to create runtime builds")
		return
	}
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" || len(idempotencyKey) > maxHeaderVal {
		writeProblem(w, r, http.StatusUnprocessableEntity,
			"Idempotency-Key header is required and must be at most 255 characters")
		return
	}
	var body runtimeBuildCreate
	if err := decodeRuntimeBuildBody(r, &body, false); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "invalid request body: "+err.Error())
		return
	}
	if body.Trigger != "" && body.Trigger != runtimebuild.TriggerRequest {
		writeProblem(w, r, http.StatusUnprocessableEntity,
			"bad_request: trigger is server-controlled; users cannot set base_update")
		return
	}
	p := requestPrincipal(r)
	requestedBy := runtimebuild.RequestedPrincipal(p.ID, p.Login)
	build, failure := svc.Create(r.Context(), runtimebuild.CreateRequest{
		Repository: body.Repository,
		Commit:     body.Commit,
		Runtime:    body.Runtime,
		RecipePath: body.RecipePath,
		Platforms:  body.Platforms,
	}, requestedBy, idempotencyKey)
	if failure != nil {
		writeRuntimeBuildFailure(w, r, failure)
		return
	}
	w.Header().Set("Location", "/v1/runtime-builds/"+build.ID)
	writeJSON(w, http.StatusAccepted, build)
}

func (h *handlers) getRuntimeBuild(w http.ResponseWriter, r *http.Request) {
	svc := h.runtimeBuildService(w, r)
	if svc == nil {
		return
	}
	if !runtimeBuildsAuthorized(svc, r) {
		writeProblem(w, r, http.StatusForbidden, "caller is not allowed to read runtime builds")
		return
	}
	build, err := svc.Get(r.Context(), r.PathValue("build_id"))
	if errors.Is(err, runtimebuild.ErrDisabled) {
		writeProblem(w, r, http.StatusServiceUnavailable, "runtime builder is not enabled in this deployment")
		return
	}
	if errors.Is(err, runtimebuild.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "runtime build not found")
		return
	}
	if err != nil {
		if h.deps.Logger != nil {
			h.deps.Logger.Error("read runtime build failed", "build_id", r.PathValue("build_id"), "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read the runtime build")
		return
	}
	writeJSON(w, http.StatusOK, build)
}

func (h *handlers) listRuntimeBuilds(w http.ResponseWriter, r *http.Request) {
	svc := h.runtimeBuildService(w, r)
	if svc == nil {
		return
	}
	if !runtimeBuildsAuthorized(svc, r) {
		writeProblem(w, r, http.StatusForbidden, "caller is not allowed to read runtime builds")
		return
	}
	filter := runtimebuild.ListFilter{
		Runtime: r.URL.Query().Get("runtime"),
		Status:  r.URL.Query().Get("status"),
		Cursor:  r.URL.Query().Get("cursor"),
	}
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 {
			writeProblem(w, r, http.StatusUnprocessableEntity, "bad_request: limit must be a positive integer")
			return
		}
		filter.Limit = limit
	}
	list, failure := svc.List(r.Context(), filter)
	if failure != nil {
		writeRuntimeBuildFailure(w, r, failure)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) cancelRuntimeBuild(w http.ResponseWriter, r *http.Request) {
	svc := h.runtimeBuildService(w, r)
	if svc == nil {
		return
	}
	if !runtimeBuildsAuthorized(svc, r) {
		writeProblem(w, r, http.StatusForbidden, "caller is not allowed to cancel runtime builds")
		return
	}
	build, failure := svc.Cancel(r.Context(), r.PathValue("build_id"))
	if failure != nil {
		writeRuntimeBuildFailure(w, r, failure)
		return
	}
	writeJSON(w, http.StatusOK, build)
}

func (h *handlers) retryRuntimeBuildPin(w http.ResponseWriter, r *http.Request) {
	svc := h.runtimeBuildService(w, r)
	if svc == nil {
		return
	}
	if !runtimeBuildsAuthorized(svc, r) {
		writeProblem(w, r, http.StatusForbidden, "caller is not allowed to retry runtime build pins")
		return
	}
	build, failure := svc.RetryPin(r.Context(), r.PathValue("build_id"))
	if failure != nil {
		writeRuntimeBuildFailure(w, r, failure)
		return
	}
	writeJSON(w, http.StatusOK, build)
}

func (h *handlers) runtimeBuildBaseUpdates(w http.ResponseWriter, r *http.Request) {
	svc := h.runtimeBuildService(w, r)
	if svc == nil {
		return
	}
	var req runtimebuild.BaseUpdateRequest
	if err := decodeRuntimeBuildBody(r, &req, true); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "invalid request body: "+err.Error())
		return
	}
	report, failure := svc.BaseUpdate(r.Context(), req)
	if failure != nil {
		writeRuntimeBuildFailure(w, r, failure)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (h *handlers) pollRuntimeBuild(w http.ResponseWriter, r *http.Request) {
	svc := h.runtimeBuildService(w, r)
	if svc == nil {
		return
	}
	build, failure := svc.PollOnce(r.Context(), r.PathValue("build_id"))
	if failure != nil {
		writeRuntimeBuildFailure(w, r, failure)
		return
	}
	writeJSON(w, http.StatusOK, build)
}
