package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/agentarchdev/agentarch/internal/ledger"
)

// DecisionStore is the read and append side of the decision ledger the HTTP
// surface needs.
type DecisionStore interface {
	Append(ctx context.Context, entry ledger.Entry) (ledger.AppendResult, error)
	List(ctx context.Context, filter ledger.Filter) ([]ledger.Entry, string, error)
}

// decisionList is the GET /v1/decisions response.
type decisionList struct {
	Entries    []ledger.Entry `json:"entries"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// listDecisions serves one page of the append-only decision ledger. Exactly
// one of card, run, or pull_request selects the view; the route is read-only
// and authenticated by the user bearer.
func (h *handlers) listDecisions(w http.ResponseWriter, r *http.Request) {
	if h.deps.Decisions == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "the decision ledger is not configured")
		return
	}
	query := r.URL.Query()
	card := strings.TrimSpace(query.Get("card"))
	runID := strings.TrimSpace(query.Get("run"))
	pull := strings.TrimSpace(query.Get("pull_request"))

	filters := 0
	for _, value := range []string{card, runID, pull} {
		if value != "" {
			filters++
		}
	}
	if filters != 1 {
		writeProblem(w, r, http.StatusBadRequest, "exactly one of card, run, or pull_request is required")
		return
	}

	filter := ledger.Filter{CardKey: card, RunID: runID, Cursor: strings.TrimSpace(query.Get("cursor"))}
	if pull != "" {
		repo, number, err := parsePullRequestFilter(pull)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
		filter.PullRequestRepo = repo
		filter.PullRequestNumber = number
	}
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 || limit > 200 {
			writeProblem(w, r, http.StatusBadRequest, "limit must be an integer between 1 and 200")
			return
		}
		filter.Limit = limit
	}
	if filter.Cursor != "" {
		if _, err := ledger.DecodeCursor(filter.Cursor); err != nil {
			writeProblem(w, r, http.StatusBadRequest, "cursor is invalid")
			return
		}
	}

	entries, next, err := h.deps.Decisions.List(r.Context(), filter)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalid) {
			writeProblem(w, r, http.StatusBadRequest, err.Error())
			return
		}
		if h.deps.Logger != nil {
			h.deps.Logger.Error("list decisions failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not list decisions")
		return
	}
	if entries == nil {
		entries = []ledger.Entry{}
	}
	writeJSON(w, http.StatusOK, decisionList{Entries: entries, NextCursor: next})
}

// parsePullRequestFilter parses owner/repo#number.
func parsePullRequestFilter(raw string) (string, int64, error) {
	value := strings.TrimSpace(raw)
	hash := strings.LastIndex(value, "#")
	if hash <= 0 || hash == len(value)-1 {
		return "", 0, errors.New("pull_request must be owner/repo#number")
	}
	repo := strings.TrimSpace(value[:hash])
	numberText := strings.TrimSpace(value[hash+1:])
	if !strings.Contains(repo, "/") || strings.HasPrefix(repo, "/") || strings.HasSuffix(repo, "/") {
		return "", 0, errors.New("pull_request must be owner/repo#number")
	}
	number, err := strconv.ParseInt(numberText, 10, 64)
	if err != nil || number <= 0 {
		return "", 0, errors.New("pull_request must be owner/repo#number with a positive number")
	}
	return repo, number, nil
}
