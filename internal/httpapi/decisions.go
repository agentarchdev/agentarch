package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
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
// parseDecisionFilter reads the shared decision-ledger filters for the HTTP
// route and the MCP tool.
func parseDecisionFilter(values url.Values) (ledger.Filter, error) {
	card := strings.TrimSpace(values.Get("card"))
	runID := strings.TrimSpace(values.Get("run"))
	pull := strings.TrimSpace(values.Get("pull_request"))
	filters := 0
	for _, value := range []string{card, runID, pull} {
		if value != "" {
			filters++
		}
	}
	if filters != 1 {
		return ledger.Filter{}, errors.New("exactly one of card, run, or pull_request is required")
	}
	filter := ledger.Filter{CardKey: card, RunID: runID, Cursor: strings.TrimSpace(values.Get("cursor"))}
	if pull != "" {
		repo, number, err := parsePullRequestFilter(pull)
		if err != nil {
			return ledger.Filter{}, err
		}
		filter.PullRequestRepo = repo
		filter.PullRequestNumber = number
	}
	if rawLimit := strings.TrimSpace(values.Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 || limit > 200 {
			return ledger.Filter{}, errors.New("limit must be an integer between 1 and 200")
		}
		filter.Limit = limit
	}
	if filter.Cursor != "" {
		if _, err := ledger.DecodeCursor(filter.Cursor); err != nil {
			return ledger.Filter{}, errors.New("cursor is invalid")
		}
	}
	return filter, nil
}

func (h *handlers) listDecisionsFor(ctx context.Context, filter ledger.Filter) (decisionList, error) {
	if h.deps.Decisions == nil {
		return decisionList{}, errors.New("the decision ledger is not configured")
	}
	entries, next, err := h.deps.Decisions.List(ctx, filter)
	if err != nil {
		return decisionList{}, err
	}
	if entries == nil {
		entries = []ledger.Entry{}
	}
	return decisionList{Entries: entries, NextCursor: next}, nil
}

func (h *handlers) listDecisions(w http.ResponseWriter, r *http.Request) {
	if h.deps.Decisions == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "the decision ledger is not configured")
		return
	}
	filter, err := parseDecisionFilter(r.URL.Query())
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, err.Error())
		return
	}
	list, err := h.listDecisionsFor(r.Context(), filter)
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
	writeJSON(w, http.StatusOK, list)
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
