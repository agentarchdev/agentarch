package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/agentarchdev/agentarch/internal/runs"
)

type runListResponse struct {
	Runs []runs.RunView `json:"runs"`
}

// parseRunListFilter reads the read-only runs list query. It is shared by the
// HTTP handler and the MCP tool so both enforce the same bounds.
func parseRunListFilter(values url.Values) (runs.ListFilter, error) {
	filter := runs.ListFilter{
		WorkspaceID: strings.TrimSpace(values.Get("workspace")),
		Status:      runs.Status(strings.TrimSpace(values.Get("status"))),
		Kind:        strings.TrimSpace(values.Get("kind")),
		Repository:  strings.ToLower(strings.TrimSpace(values.Get("repository"))),
		CardKey:     strings.TrimSpace(values.Get("card")),
		Limit:       50,
	}
	if len(filter.WorkspaceID) > 128 {
		return runs.ListFilter{}, errors.New("workspace must be at most 128 characters")
	}
	switch filter.Status {
	case "", runs.StatusQueued, runs.StatusPending, runs.StatusRunning,
		runs.StatusWaitingForApproval, runs.StatusSucceeded, runs.StatusFailed,
		runs.StatusCanceled, runs.StatusBudgetExhausted:
	default:
		return runs.ListFilter{}, errors.New("status must be one of queued, pending, running, waiting_for_approval, succeeded, failed, canceled, budget_exhausted")
	}
	if len(filter.Kind) > 64 {
		return runs.ListFilter{}, errors.New("kind must be at most 64 characters")
	}
	if len(filter.Repository) > 300 {
		return runs.ListFilter{}, errors.New("repository must be at most 300 characters")
	}
	if len(filter.CardKey) > 512 {
		return runs.ListFilter{}, errors.New("card must be at most 512 characters")
	}
	if raw := strings.TrimSpace(values.Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			return runs.ListFilter{}, errors.New("limit must be an integer between 1 and 200")
		}
		filter.Limit = parsed
	}
	return filter, nil
}

func (h *handlers) listRunsFor(ctx context.Context, filter runs.ListFilter) ([]runs.RunView, error) {
	var (
		list []runs.Run
		err  error
	)
	if lister, ok := h.deps.Store.(runs.Lister); ok {
		list, err = lister.List(ctx, filter)
	} else {
		var all []runs.Run
		all, err = h.deps.Store.All(ctx)
		list = runs.FilterRuns(all, filter)
	}
	if err != nil {
		return nil, err
	}
	views := make([]runs.RunView, 0, len(list))
	for _, run := range list {
		views = append(views, runs.ViewOf(run))
	}
	return views, nil
}

// listRuns serves the read-only newest-first runs list.
func (h *handlers) listRuns(w http.ResponseWriter, r *http.Request) {
	filter, err := parseRunListFilter(r.URL.Query())
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, err.Error())
		return
	}
	views, err := h.listRunsFor(r.Context(), filter)
	if err != nil {
		if h.deps.Logger != nil {
			h.deps.Logger.Error("list runs failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not list runs")
		return
	}
	writeJSON(w, http.StatusOK, runListResponse{Runs: views})
}
