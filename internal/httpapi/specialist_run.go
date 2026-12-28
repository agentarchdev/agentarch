package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/specialist"
	"github.com/agentarchdev/agentarch/internal/specialistworkflow"
)

type specialistRunRequest struct {
	Workspace         string `json:"workspace"`
	Workflow          string `json:"workflow"`
	Repository        string `json:"repository"`
	PullRequestNumber int    `json:"pull_request_number"`
	PullRequestURL    string `json:"pull_request_url"`
	HeadSHA           string `json:"head_sha"`
	Branch            string `json:"branch"`
	BaseSHA           string `json:"base_sha"`
}

// startSpecialistRun serves an authenticated on-request specialist workflow
// start for a workspace workflow that declares a manual trigger.
func (h *handlers) startSpecialistRun(w http.ResponseWriter, r *http.Request) {
	deps := h.deps
	if deps.SpecialistPullStarter == nil || deps.Factory == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "specialist workflow starts are not configured")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10+1))
	if err != nil || len(body) > 64<<10 {
		writeProblem(w, r, http.StatusBadRequest, "the request body could not be read or exceeds 64 KiB")
		return
	}
	var req specialistRunRequest
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "the request body is not valid JSON")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeProblem(w, r, http.StatusBadRequest, "the request body must contain exactly one JSON object")
		return
	}
	req.Workspace = strings.TrimSpace(req.Workspace)
	req.Workflow = strings.TrimSpace(req.Workflow)
	req.Repository = strings.ToLower(strings.TrimSpace(req.Repository))
	req.PullRequestURL = strings.TrimSpace(req.PullRequestURL)
	req.HeadSHA = strings.TrimSpace(req.HeadSHA)
	req.Branch = strings.TrimSpace(req.Branch)
	req.BaseSHA = strings.TrimSpace(req.BaseSHA)
	switch {
	case req.Workspace == "" || len(req.Workspace) > 128:
		writeProblem(w, r, http.StatusBadRequest, "workspace is required and must be at most 128 characters")
		return
	case req.Workflow == "" || len(req.Workflow) > 128:
		writeProblem(w, r, http.StatusBadRequest, "workflow is required and must be at most 128 characters")
		return
	case req.Repository == "" || len(req.Repository) > 300:
		writeProblem(w, r, http.StatusBadRequest, "repository is required and must be at most 300 characters")
		return
	case req.PullRequestNumber <= 0:
		writeProblem(w, r, http.StatusBadRequest, "pull_request_number must be positive")
		return
	case req.HeadSHA == "" || len(req.HeadSHA) > 128:
		writeProblem(w, r, http.StatusBadRequest, "head_sha is required and must be at most 128 characters")
		return
	case len(req.PullRequestURL) > 500 || len(req.Branch) > 256 || len(req.BaseSHA) > 128:
		writeProblem(w, r, http.StatusBadRequest, "pull request fields exceed their bounds")
		return
	}
	allowed := false
	for _, raw := range deps.Repositories[req.Workspace] {
		if strings.EqualFold(strings.TrimSpace(raw), req.Repository) {
			allowed = true
			break
		}
	}
	if !allowed {
		writeProblem(w, r, http.StatusUnprocessableEntity, "repository is not allow-listed for the workspace")
		return
	}
	snapshot, err := deps.Factory.Current(r.Context(), req.Workspace)
	if err != nil {
		if errors.Is(err, factory.ErrNotConfigured) {
			writeProblem(w, r, http.StatusUnprocessableEntity, "workspace is not configured")
			return
		}
		if h.deps.Logger != nil {
			h.deps.Logger.Error("read workspace snapshot failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read the workspace configuration")
		return
	}
	if snapshot.Workspace != "" && snapshot.Workspace != req.Workspace {
		writeProblem(w, r, http.StatusUnprocessableEntity, "workspace snapshot belongs to another workspace")
		return
	}
	definition, ok := snapshot.Workflows[req.Workflow]
	if !ok {
		writeProblem(w, r, http.StatusNotFound, "workflow is not defined in the workspace")
		return
	}
	if !definition.TriggersManually() {
		writeProblem(w, r, http.StatusUnprocessableEntity, "workflow does not declare an on: manual trigger")
		return
	}
	url := req.PullRequestURL
	if url == "" {
		url = fmt.Sprintf("https://github.com/%s/pull/%d", req.Repository, req.PullRequestNumber)
	}
	workflowID, err := deps.SpecialistPullStarter.StartPullRequest(r.Context(), specialistworkflow.PullRequestInput{
		Workspace:         req.Workspace,
		Workflow:          req.Workflow,
		WorkflowVersion:   snapshot.Version,
		Definition:        definition,
		Repository:        req.Repository,
		PullRequestNumber: req.PullRequestNumber,
		PullRequestURL:    url,
		HeadSHA:           req.HeadSHA,
		Branch:            req.Branch,
		BaseSHA:           req.BaseSHA,
		Action:            "manual",
		Trigger:           specialist.TriggerManual,
	})
	if err != nil {
		if h.deps.Logger != nil {
			h.deps.Logger.Error("start manual specialist workflow failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not start the specialist workflow")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status": "started", "workflow_id": workflowID, "workspace": req.Workspace, "workflow": req.Workflow,
	})
}
