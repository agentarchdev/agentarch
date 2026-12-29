package httpapi

import (
	"context"
	"errors"
	"strings"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

type cardStatusResponse struct {
	CardKey           string              `json:"card_key"`
	Claim             *cardclaim.Claim    `json:"claim,omitempty"`
	Runs              []runs.RunView      `json:"runs"`
	SpecialistResults []specialist.Record `json:"specialist_results"`
	Decisions         []ledger.Entry      `json:"decisions"`
	NextCursor        string              `json:"next_cursor,omitempty"`
}

func (h *handlers) cardStatusFor(ctx context.Context, cardKey string, limit int) (cardStatusResponse, error) {
	cardKey = strings.TrimSpace(cardKey)
	if cardKey == "" {
		return cardStatusResponse{}, errors.New("card_key is required")
	}
	if len(cardKey) > 512 {
		return cardStatusResponse{}, errors.New("card_key must be at most 512 characters")
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return cardStatusResponse{}, errors.New("limit must be an integer between 1 and 200")
	}
	response := cardStatusResponse{
		CardKey:           cardKey,
		Runs:              []runs.RunView{},
		SpecialistResults: []specialist.Record{},
		Decisions:         []ledger.Entry{},
	}
	if h.deps.Claims != nil {
		if finder, ok := h.deps.Claims.(interface {
			FindClaim(context.Context, string) (cardclaim.Claim, bool, error)
		}); ok {
			claim, found, err := finder.FindClaim(ctx, cardKey)
			if err != nil {
				return cardStatusResponse{}, err
			}
			if found {
				response.Claim = &claim
			}
		}
	}
	if h.deps.Store != nil {
		views, err := h.listRunsFor(ctx, runs.ListFilter{CardKey: cardKey, Limit: limit})
		if err != nil {
			return cardStatusResponse{}, err
		}
		response.Runs = views
	}
	if h.deps.Specialists != nil {
		results, err := h.deps.Specialists.ListForCard(ctx, cardKey, limit)
		if err != nil {
			return cardStatusResponse{}, err
		}
		if results != nil {
			response.SpecialistResults = results
		}
	}
	if h.deps.Decisions != nil {
		list, err := h.listDecisionsFor(ctx, ledger.Filter{CardKey: cardKey, Limit: limit})
		if err != nil {
			return cardStatusResponse{}, err
		}
		response.Decisions = list.Entries
		response.NextCursor = list.NextCursor
	}
	return response, nil
}
