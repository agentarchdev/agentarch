package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factoryreport"
)

// factoryReport serves the read-only factory outcome scoreboard. The window
// defaults to the last seven days when since/until are omitted.
func (h *handlers) factoryReport(w http.ResponseWriter, r *http.Request) {
	query := factoryreport.Query{
		Workspace: strings.TrimSpace(r.URL.Query().Get("workspace")),
	}
	if len(query.Workspace) > 128 {
		writeProblem(w, r, http.StatusBadRequest, "workspace must be at most 128 characters")
		return
	}
	now := time.Now().UTC()
	query.Until = now
	if raw := strings.TrimSpace(r.URL.Query().Get("until")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "until must be an RFC 3339 timestamp")
			return
		}
		query.Until = parsed
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "since must be an RFC 3339 timestamp")
			return
		}
		query.Since = parsed
	}
	normalized, err := query.Normalize(now)
	if err != nil {
		if errors.Is(err, factoryreport.ErrInvalidWindow) {
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
		writeProblem(w, r, http.StatusBadRequest, "invalid report window")
		return
	}
	if h.deps.FactoryReports == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "the factory report is not configured")
		return
	}
	report, err := h.deps.FactoryReports.Report(r.Context(), normalized)
	if err != nil {
		if errors.Is(err, factoryreport.ErrInvalidWindow) {
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
		if h.deps.Logger != nil {
			h.deps.Logger.Error("factory report failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not compute the factory report")
		return
	}
	writeJSON(w, http.StatusOK, report)
}
