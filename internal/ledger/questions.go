package ledger

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Question status filters.
const (
	QuestionStatusOpen     = "open"
	QuestionStatusAnswered = "answered"
	QuestionStatusAll      = "all"
)

// QuestionFilter selects questions from the decision ledger.
type QuestionFilter struct {
	CardKey       string
	CardKeyPrefix string
	RunID         string
	// Status is open (default), answered, or all.
	Status string
	Since  time.Time
	Limit  int
}

// Question is a question_asked ledger entry with its first matching
// answer_recorded entry, when answered.
type Question struct {
	EntryID    string    `json:"entry_id"`
	CardKey    string    `json:"card_key,omitempty"`
	RunID      string    `json:"run_id,omitempty"`
	QuestionID string    `json:"question_id"`
	Prompt     string    `json:"prompt,omitempty"`
	Options    any       `json:"options,omitempty"`
	AllowOther bool      `json:"allow_other,omitempty"`
	AskedBy    string    `json:"asked_by,omitempty"`
	AskedAt    time.Time `json:"asked_at"`
	Why        string    `json:"why,omitempty"`
	Answered   bool      `json:"answered"`
	Answer     *Answer   `json:"answer,omitempty"`
	Entry      Entry     `json:"entry"`
}

// Answer is the first answer_recorded entry for a question.
type Answer struct {
	EntryID      string    `json:"entry_id"`
	QuestionID   string    `json:"question_id,omitempty"`
	OptionID     string    `json:"option_id,omitempty"`
	OptionLabel  string    `json:"option_label,omitempty"`
	OptionDetail string    `json:"option_detail,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	AnsweredAt   time.Time `json:"answered_at"`
	ActorKind    string    `json:"actor_kind,omitempty"`
	ActorID      string    `json:"actor_id,omitempty"`
	ActorLogin   string    `json:"actor_login,omitempty"`
	Principal    any       `json:"principal,omitempty"`
	Entry        Entry     `json:"entry"`
}

// QuestionReader reads questions from the decision ledger.
type QuestionReader interface {
	ListQuestions(ctx context.Context, filter QuestionFilter) ([]Question, error)
}

const questionSelectColumns = `SELECT q.id, q.kind, q.recorded_at, q.occurred_at,
	q.card_key, q.card_provider, q.card_project, q.card_item,
	q.run_id, q.pull_request_repo, q.pull_request_number, q.pull_request_url,
	q.actor_kind, q.actor_id, q.actor_login, q.actor_type, q.actor_resolution,
	COALESCE(q.outcome::text, ''), q.why, COALESCE(q.options::text, ''),
	q.source_delivery_id, q.source_run_id, q.source_turn_id, q.digest`

func answerExistsClause(answered bool) string {
	not := ""
	if !answered {
		not = "NOT "
	}
	return fmt.Sprintf(`%sEXISTS (
		SELECT 1 FROM decisions a
		WHERE a.kind = 'answer_recorded'
		  AND a.card_key = q.card_key
		  AND a.outcome->>'question_id' = q.outcome->>'question_id'
	)`, not)
}

// ListQuestions returns questions newest first, optionally filtered to one
// card, card prefix (workspace), run, time window, and open/answered status.
func (s *Store) ListQuestions(ctx context.Context, filter QuestionFilter) ([]Question, error) {
	status := strings.ToLower(strings.TrimSpace(filter.Status))
	if status == "" {
		status = QuestionStatusOpen
	}
	if status != QuestionStatusOpen && status != QuestionStatusAnswered && status != QuestionStatusAll {
		return nil, fmt.Errorf("%w: status must be open, answered, or all", ErrInvalid)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	conditions := []string{"q.kind = 'question_asked'"}
	var args []any
	add := func(condition string, value any) {
		args = append(args, value)
		conditions = append(conditions, fmt.Sprintf(condition, len(args)))
	}
	if value := strings.TrimSpace(filter.CardKey); value != "" {
		add("q.card_key = $%d", value)
	}
	if value := strings.TrimSpace(filter.CardKeyPrefix); value != "" {
		args = append(args, value)
		conditions = append(conditions, fmt.Sprintf(
			"left(q.card_key, length($%d)) = $%d", len(args), len(args)))
	}
	if value := strings.TrimSpace(filter.RunID); value != "" {
		add("q.run_id = $%d", value)
	}
	if !filter.Since.IsZero() {
		add("q.occurred_at >= $%d", filter.Since.UTC())
	}
	if status == QuestionStatusOpen {
		conditions = append(conditions, answerExistsClause(false))
	} else if status == QuestionStatusAnswered {
		conditions = append(conditions, answerExistsClause(true))
	}
	args = append(args, limit)
	query := questionSelectColumns + ` FROM decisions q WHERE ` + strings.Join(conditions, ` AND `) +
		fmt.Sprintf(` ORDER BY q.occurred_at DESC, q.recorded_at DESC, q.id DESC LIMIT $%d`, len(args))
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list questions: %w", err)
	}
	defer rows.Close()

	entries := make([]Entry, 0, limit)
	for rows.Next() {
		entry, err := scanEntry(rows.Scan)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read questions: %w", err)
	}
	if len(entries) == 0 {
		return []Question{}, nil
	}

	cardKeys := make([]string, 0, len(entries))
	seenCards := make(map[string]bool)
	for _, entry := range entries {
		if entry.CardKey != "" && !seenCards[entry.CardKey] {
			seenCards[entry.CardKey] = true
			cardKeys = append(cardKeys, entry.CardKey)
		}
	}
	answers := make(map[string]Entry)
	if len(cardKeys) > 0 {
		answerRows, err := s.db.Query(ctx, selectColumns+
			` FROM decisions WHERE kind = 'answer_recorded' AND card_key = ANY($1)
			  ORDER BY recorded_at ASC, id ASC`, cardKeys)
		if err != nil {
			return nil, fmt.Errorf("list question answers: %w", err)
		}
		defer answerRows.Close()
		for answerRows.Next() {
			answer, err := scanEntry(answerRows.Scan)
			if err != nil {
				return nil, err
			}
			key := answer.CardKey + "\x00" + outcomeString(answer.Outcome, "question_id")
			if _, exists := answers[key]; !exists {
				answers[key] = answer
			}
		}
		if err := answerRows.Err(); err != nil {
			return nil, fmt.Errorf("read question answers: %w", err)
		}
	}

	questions := make([]Question, 0, len(entries))
	for _, entry := range entries {
		question := Question{
			EntryID:    entry.ID,
			CardKey:    entry.CardKey,
			RunID:      entry.RunID,
			QuestionID: outcomeString(entry.Outcome, "question_id"),
			Prompt:     outcomeString(entry.Outcome, "prompt"),
			Options:    outcomeValue(entry.Outcome, "options"),
			AllowOther: outcomeBool(entry.Outcome, "allow_other"),
			AskedBy:    outcomeString(entry.Outcome, "asked_by"),
			AskedAt:    entry.OccurredAt,
			Why:        entry.Why,
			Entry:      entry,
		}
		if answer, ok := answers[entry.CardKey+"\x00"+question.QuestionID]; ok {
			question.Answered = true
			question.Answer = &Answer{
				EntryID:      answer.ID,
				QuestionID:   outcomeString(answer.Outcome, "question_id"),
				OptionID:     outcomeString(answer.Outcome, "option_id"),
				OptionLabel:  outcomeString(answer.Outcome, "option_label"),
				OptionDetail: outcomeString(answer.Outcome, "option_detail"),
				Reason:       outcomeString(answer.Outcome, "reason"),
				AnsweredAt:   answer.OccurredAt,
				ActorKind:    answer.ActorKind,
				ActorID:      answer.ActorID,
				ActorLogin:   answer.ActorLogin,
				Principal:    outcomeValue(answer.Outcome, "principal"),
				Entry:        answer,
			}
		}
		questions = append(questions, question)
	}
	return questions, nil
}

func outcomeValue(outcome any, key string) any {
	fields, ok := outcome.(map[string]any)
	if !ok {
		return nil
	}
	return fields[key]
}

func outcomeString(outcome any, key string) string {
	value, _ := outcomeValue(outcome, key).(string)
	return value
}

func outcomeBool(outcome any, key string) bool {
	value, _ := outcomeValue(outcome, key).(bool)
	return value
}

var _ QuestionReader = (*Store)(nil)
