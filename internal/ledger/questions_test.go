package ledger_test

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestListQuestionsOpenAnsweredFiltersAndWorkspacePrefix(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := ledger.New(db.Pool)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	entries := []ledger.Entry{
		{
			ID: "question:claim-a/q-1", Kind: "question_asked", OccurredAt: base,
			CardKey: "card-ws-a-7-PVTI_1", RunID: "run-1",
			Outcome: map[string]any{
				"question_id": "q-1", "prompt": "Which target?", "allow_other": true,
				"asked_by": "leader", "options": []any{map[string]any{"id": "a"}},
			},
		},
		{
			ID: "answer:claim-a/q-1", Kind: "answer_recorded", OccurredAt: base.Add(time.Minute),
			CardKey: "card-ws-a-7-PVTI_1", RunID: "run-1",
			ActorKind: "member", ActorID: "member-1", ActorLogin: "alice",
			Outcome: map[string]any{
				"question_id": "q-1", "option_id": "a", "option_label": "Option A",
				"reason": "because", "principal": map[string]any{"login": "alice"},
			},
		},
		{
			ID: "question:claim-a/q-2", Kind: "question_asked", OccurredAt: base.Add(2 * time.Minute),
			CardKey: "card-ws-a-7-PVTI_1", RunID: "run-2",
			Outcome: map[string]any{
				"question_id": "q-2", "prompt": "Proceed?", "asked_by": "leader",
			},
		},
		{
			ID: "question:claim-b/q-1", Kind: "question_asked", OccurredAt: base.Add(3 * time.Minute),
			CardKey: "card-ws-b-9-PVTI_2", RunID: "run-3",
			Outcome: map[string]any{"question_id": "q-1", "prompt": "Other workspace?"},
		},
	}
	for _, entry := range entries {
		if _, err := store.Append(ctx, entry); err != nil {
			t.Fatalf("Append %s: %v", entry.ID, err)
		}
	}

	open, err := store.ListQuestions(ctx, ledger.QuestionFilter{})
	if err != nil {
		t.Fatalf("ListQuestions(open): %v", err)
	}
	if len(open) != 2 || open[0].QuestionID != "q-1" || open[0].CardKey != "card-ws-b-9-PVTI_2" ||
		open[1].QuestionID != "q-2" || open[1].Answered {
		t.Fatalf("open questions = %+v", open)
	}
	if open[1].Prompt != "Proceed?" || open[1].AskedBy != "leader" {
		t.Fatalf("question fields = %+v", open[1])
	}

	answered, err := store.ListQuestions(ctx, ledger.QuestionFilter{
		CardKeyPrefix: "card-ws-a-", Status: ledger.QuestionStatusAnswered,
	})
	if err != nil {
		t.Fatalf("ListQuestions(answered): %v", err)
	}
	if len(answered) != 1 || !answered[0].Answered || answered[0].Answer == nil {
		t.Fatalf("answered questions = %+v", answered)
	}
	if got := answered[0].Answer; got.OptionID != "a" || got.OptionLabel != "Option A" ||
		got.Reason != "because" || got.ActorLogin != "alice" || got.QuestionID != "q-1" {
		t.Fatalf("answer = %+v", got)
	}

	all, err := store.ListQuestions(ctx, ledger.QuestionFilter{Status: ledger.QuestionStatusAll, Limit: 2})
	if err != nil {
		t.Fatalf("ListQuestions(all): %v", err)
	}
	if len(all) != 2 || all[0].CardKey != "card-ws-b-9-PVTI_2" || all[1].QuestionID != "q-2" {
		t.Fatalf("all limit questions = %+v", all)
	}

	prefixed, err := store.ListQuestions(ctx, ledger.QuestionFilter{
		CardKeyPrefix: "card-ws-a-", Status: ledger.QuestionStatusAll,
	})
	if err != nil || len(prefixed) != 2 {
		t.Fatalf("prefix questions = %+v err=%v, want two", prefixed, err)
	}
	for _, q := range prefixed {
		if q.CardKey != "card-ws-a-7-PVTI_1" {
			t.Fatalf("prefix leaked card %q", q.CardKey)
		}
	}
	byRun, err := store.ListQuestions(ctx, ledger.QuestionFilter{
		RunID: "run-1", Status: ledger.QuestionStatusAll,
	})
	if err != nil || len(byRun) != 1 || byRun[0].QuestionID != "q-1" || !byRun[0].Answered {
		t.Fatalf("run questions = %+v err=%v", byRun, err)
	}
	if _, err := store.ListQuestions(ctx, ledger.QuestionFilter{Status: "bogus"}); err == nil {
		t.Fatal("invalid status accepted")
	}
}
