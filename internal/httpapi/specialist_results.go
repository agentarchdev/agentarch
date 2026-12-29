package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/specialist"
)

var errSpecialistResultsNotConfigured = errors.New("specialist results are not configured")

type specialistResultsQuery struct {
	Card        string
	Repository  string
	PullRequest int
	Head        string
	Recent      bool
	Workspace   string
	Since       time.Time
	Limit       int
}

// parseSpecialistResultsQuery reads the card/head lookup or the recent
// newest-first window. The HTTP handler and the MCP tool share it.
func parseSpecialistResultsQuery(values url.Values, now time.Time) (specialistResultsQuery, error) {
	card := strings.TrimSpace(values.Get("card"))
	repository := strings.ToLower(strings.TrimSpace(values.Get("repository")))
	head := strings.ToLower(strings.TrimSpace(values.Get("head")))
	rawPullRequest := strings.TrimSpace(values.Get("pull_request"))
	rawRecent := strings.TrimSpace(values.Get("recent"))
	workspace := strings.TrimSpace(values.Get("workspace"))
	rawSince := strings.TrimSpace(values.Get("since"))
	query := specialistResultsQuery{
		Card:       card,
		Repository: repository,
		Head:       head,
		Workspace:  workspace,
		Limit:      50,
	}
	if rawRecent != "" {
		parsed, err := strconv.ParseBool(rawRecent)
		if err != nil {
			return specialistResultsQuery{}, errors.New("recent must be true or false")
		}
		query.Recent = parsed
	}
	if rawSince != "" || workspace != "" {
		query.Recent = true
	}

	limit := 50
	if raw := strings.TrimSpace(values.Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			return specialistResultsQuery{}, errors.New("limit must be an integer between 1 and 200")
		}
		limit = parsed
	}
	query.Limit = limit

	if query.Recent {
		if card != "" || repository != "" || head != "" || rawPullRequest != "" {
			return specialistResultsQuery{}, errors.New("use either recent/workspace/since or card/repository/pull_request/head, not both")
		}
		if len(workspace) > 128 {
			return specialistResultsQuery{}, errors.New("workspace must be at most 128 characters")
		}
		if rawSince != "" {
			parsed, err := time.Parse(time.RFC3339, rawSince)
			if err != nil {
				return specialistResultsQuery{}, errors.New("since must be an RFC 3339 timestamp")
			}
			query.Since = parsed.UTC()
		} else {
			query.Since = now.UTC().Add(-7 * 24 * time.Hour)
		}
		return query, nil
	}

	prFilter := card == "" || repository != "" || head != "" || rawPullRequest != ""
	if card == "" && (repository == "" || head == "" || rawPullRequest == "") {
		return specialistResultsQuery{}, errors.New("card, or repository with pull_request and head, is required")
	}
	if card != "" && (repository != "" || head != "" || rawPullRequest != "") {
		return specialistResultsQuery{}, errors.New("use either card or repository/pull_request/head, not both")
	}
	if len(card) > 512 {
		return specialistResultsQuery{}, errors.New("card must be at most 512 characters")
	}
	if prFilter {
		if len(repository) > 300 || len(head) > 128 {
			return specialistResultsQuery{}, errors.New("repository must be at most 300 characters and head at most 128")
		}
		parsed, err := strconv.Atoi(rawPullRequest)
		if err != nil || parsed < 1 {
			return specialistResultsQuery{}, errors.New("pull_request must be a positive integer")
		}
		query.PullRequest = parsed
	}
	return query, nil
}

func (h *handlers) listSpecialistResultsFor(ctx context.Context, query specialistResultsQuery) ([]specialist.Record, error) {
	if h.deps.Specialists == nil {
		return nil, errSpecialistResultsNotConfigured
	}
	var (
		results []specialist.Record
		err     error
	)
	switch {
	case query.Recent:
		fetchLimit := query.Limit
		if query.Workspace != "" {
			// The store has no workspace filter, so fetch its maximum window
			// and apply the workspace before the caller's limit.
			fetchLimit = 500
		}
		results, err = h.deps.Specialists.ListRecent(ctx, query.Since, fetchLimit)
		if err == nil && query.Workspace != "" {
			filtered := make([]specialist.Record, 0, len(results))
			for _, record := range results {
				if record.Workspace == query.Workspace {
					filtered = append(filtered, record)
				}
			}
			if len(filtered) > query.Limit {
				filtered = filtered[:query.Limit]
			}
			results = filtered
		}
	case query.Card != "":
		results, err = h.deps.Specialists.ListForCard(ctx, query.Card, query.Limit)
	default:
		results, err = h.deps.Specialists.ListForHead(ctx, query.Repository, query.PullRequest, query.Head)
		if len(results) > query.Limit {
			results = results[:query.Limit]
		}
	}
	if err != nil {
		return nil, err
	}
	if results == nil {
		results = []specialist.Record{}
	}
	return results, nil
}

// listSpecialistResults serves stored specialist workflow results for one
// card, one pull-request head, or one recent window, newest first.
func (h *handlers) listSpecialistResults(w http.ResponseWriter, r *http.Request) {
	query, err := parseSpecialistResultsQuery(r.URL.Query(), time.Now())
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, err.Error())
		return
	}
	results, err := h.listSpecialistResultsFor(r.Context(), query)
	if err != nil {
		if errors.Is(err, errSpecialistResultsNotConfigured) {
			writeProblem(w, r, http.StatusServiceUnavailable, "specialist results are not configured")
			return
		}
		if h.deps.Logger != nil {
			h.deps.Logger.Error("list specialist results failed", "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read specialist results")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
