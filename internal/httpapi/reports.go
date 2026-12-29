package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factoryreport"
)

// parseFactoryReportQuery reads the shared report window query for the HTTP
// route and the MCP tool.
func parseFactoryReportQuery(values url.Values, now time.Time) (factoryreport.Query, error) {
	query := factoryreport.Query{
		Workspace: strings.TrimSpace(values.Get("workspace")),
	}
	if len(query.Workspace) > 128 {
		return factoryreport.Query{}, errors.New("workspace must be at most 128 characters")
	}
	now = now.UTC()
	query.Until = now
	if raw := strings.TrimSpace(values.Get("until")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return factoryreport.Query{}, errors.New("until must be an RFC 3339 timestamp")
		}
		query.Until = parsed
	}
	if raw := strings.TrimSpace(values.Get("since")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return factoryreport.Query{}, errors.New("since must be an RFC 3339 timestamp")
		}
		query.Since = parsed
	}
	normalized, err := query.Normalize(now)
	if err != nil {
		if errors.Is(err, factoryreport.ErrInvalidWindow) {
			return factoryreport.Query{}, err
		}
		return factoryreport.Query{}, errors.New("invalid report window")
	}
	return normalized, nil
}

// factoryReport serves the read-only factory outcome scoreboard. The window
// defaults to the last seven days when since/until are omitted.
func (h *handlers) factoryReport(w http.ResponseWriter, r *http.Request) {
	normalized, err := parseFactoryReportQuery(r.URL.Query(), time.Now())
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, err.Error())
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
