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
	if card == "" {
		writeProblem(w, r, http.StatusBadRequest, "card is required")
		return
	}
	if len(card) > 512 {
		writeProblem(w, r, http.StatusBadRequest, "card must be at most 512 characters")
		return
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
	results, err := h.deps.Specialists.ListForCard(r.Context(), card, limit)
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
