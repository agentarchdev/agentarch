package httpapi

import (
	"context"
	"errors"
	"strings"

	"github.com/agentarchdev/agentarch/internal/checkstatus"
)

type checkReadinessResponse struct {
	Workspace      string              `json:"workspace"`
	Repository     string              `json:"repository"`
	HeadSHA        string              `json:"head_sha"`
	RequiredChecks []string            `json:"required_checks,omitempty"`
	Ready          bool                `json:"ready"`
	Missing        []string            `json:"missing,omitempty"`
	Pending        []string            `json:"pending,omitempty"`
	Skipped        []string            `json:"skipped,omitempty"`
	Failed         []string            `json:"failed,omitempty"`
	Note           string              `json:"note,omitempty"`
	Checks         []checkstatus.Check `json:"checks"`
}

func (h *handlers) checkReadinessFor(ctx context.Context, workspace, repository, headSHA string) (checkReadinessResponse, error) {
	workspace = strings.TrimSpace(workspace)
	repository = strings.ToLower(strings.TrimSpace(repository))
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	if workspace == "" {
		return checkReadinessResponse{}, errors.New("workspace is required")
	}
	if repository == "" || len(repository) > 300 || !strings.Contains(repository, "/") {
		return checkReadinessResponse{}, errors.New("repository must be owner/name and at most 300 characters")
	}
	if headSHA == "" || len(headSHA) > 128 {
		return checkReadinessResponse{}, errors.New("head_sha is required and must be at most 128 characters")
	}
	snapshot, err := h.currentSnapshot(ctx, workspace)
	if err != nil {
		return checkReadinessResponse{}, err
	}
	reader, ok := h.deps.Checks.(checkstatus.Reader)
	if !ok || h.deps.Checks == nil {
		return checkReadinessResponse{}, errors.New("check status reader is not configured")
	}
	checks, err := reader.List(ctx, repository, headSHA)
	if err != nil {
		return checkReadinessResponse{}, err
	}
	required := snapshot.Settings.RequiredChecks()
	readiness := checkstatus.Evaluate(required, checks)
	response := checkReadinessResponse{
		Workspace:      snapshot.Workspace,
		Repository:     repository,
		HeadSHA:        headSHA,
		RequiredChecks: readiness.Required,
		Ready:          readiness.Ready,
		Missing:        readiness.Missing,
		Pending:        readiness.Pending,
		Skipped:        readiness.Skipped,
		Failed:         readiness.Failed,
		Note:           readiness.Note,
		Checks:         checks,
	}
	if len(required) == 0 {
		response.Note = "workspace declares no required_checks; observed checks are listed"
	}
	if response.Checks == nil {
		response.Checks = []checkstatus.Check{}
	}
	return response, nil
}
