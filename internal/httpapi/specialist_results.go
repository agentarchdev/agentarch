package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/agentarchdev/agentarch/internal/specialist"
)

// listSpecialistResults serves recent stored specialist workflow results for
// one card, newest first.
func (h *handlers) listSpecialistResults(w http.ResponseWriter, r *http.Request) {
	card := strings.TrimSpace(r.URL.Query().Get("card"))
	repository := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("repository")))
	head := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("head")))
	rawPullRequest := strings.TrimSpace(r.URL.Query().Get("pull_request"))
	prFilter := card == "" || repository != "" || head != "" || rawPullRequest != ""
	if card == "" && (repository == "" || head == "" || rawPullRequest == "") {
		writeProblem(w, r, http.StatusBadRequest, "card, or repository with pull_request and head, is required")
		return
	}
	if card != "" && (repository != "" || head != "" || rawPullRequest != "") {
		writeProblem(w, r, http.StatusBadRequest, "use either card or repository/pull_request/head, not both")
		return
	}
	if len(card) > 512 {
		writeProblem(w, r, http.StatusBadRequest, "card must be at most 512 characters")
		return
	}
	pullRequest := 0
	if prFilter {
		if len(repository) > 300 || len(head) > 128 {
			writeProblem(w, r, http.StatusBadRequest, "repository must be at most 300 characters and head at most 128")
			return
		}
		parsed, err := strconv.Atoi(rawPullRequest)
		if err != nil || parsed < 1 {
			writeProblem(w, r, http.StatusBadRequest, "pull_request must be a positive integer")
			return
		}
		pullRequest = parsed
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			writeProblem(w, r, http.StatusBadRequest, "limit must be an integer between 1 and 200")
			return
		}
		limit = parsed
	}
	if h.deps.Specialists == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "specialist results are not configured")
		return
	}
	var (
		results []specialist.Record
		err     error
	)
	if card != "" {
		results, err = h.deps.Specialists.ListForCard(r.Context(), card, limit)
	} else {
		results, err = h.deps.Specialists.ListForHead(r.Context(), repository, pullRequest, head)
		if len(results) > limit {
			results = results[:limit]
		}
	}
	if err != nil {
		if h.deps.Logger != nil {
			h.deps.Logger.Error("list specialist results failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read specialist results")
		return
	}
	if results == nil {
		results = []specialist.Record{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
