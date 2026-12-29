package httpapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
)

type questionListResponse struct {
	Questions []ledger.Question `json:"questions"`
}

func parseQuestionFilter(workspace, cardKey, runID, status, sinceRaw string, limit int) (ledger.QuestionFilter, error) {
	workspace = strings.TrimSpace(workspace)
	cardKey = strings.TrimSpace(cardKey)
	runID = strings.TrimSpace(runID)
	status = strings.ToLower(strings.TrimSpace(status))
	if len(workspace) > 128 {
		return ledger.QuestionFilter{}, errors.New("workspace must be at most 128 characters")
	}
	if len(cardKey) > 512 {
		return ledger.QuestionFilter{}, errors.New("card_key must be at most 512 characters")
	}
	if len(runID) > 256 {
		return ledger.QuestionFilter{}, errors.New("run_id must be at most 256 characters")
	}
	if status == "" {
		status = ledger.QuestionStatusOpen
	}
	if status != ledger.QuestionStatusOpen && status != ledger.QuestionStatusAnswered && status != ledger.QuestionStatusAll {
		return ledger.QuestionFilter{}, errors.New("status must be open, answered, or all")
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return ledger.QuestionFilter{}, errors.New("limit must be an integer between 1 and 200")
	}
	filter := ledger.QuestionFilter{
		CardKey: cardKey,
		RunID:   runID,
		Status:  status,
		Limit:   limit,
	}
	if workspace != "" {
		filter.CardKeyPrefix = "card-" + workspace + "-"
	}
	if raw := strings.TrimSpace(sinceRaw); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return ledger.QuestionFilter{}, errors.New("since must be an RFC 3339 timestamp")
		}
		filter.Since = parsed.UTC()
	}
	return filter, nil
}

func (h *handlers) listQuestionsFor(ctx context.Context, filter ledger.QuestionFilter) (questionListResponse, error) {
	reader, ok := h.deps.Decisions.(ledger.QuestionReader)
	if !ok || h.deps.Decisions == nil {
		return questionListResponse{}, errors.New("question ledger reader is not configured")
	}
	questions, err := reader.ListQuestions(ctx, filter)
	if err != nil {
		return questionListResponse{}, err
	}
	if questions == nil {
		questions = []ledger.Question{}
	}
	return questionListResponse{Questions: questions}, nil
}
