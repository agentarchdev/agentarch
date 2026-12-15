package leaderturn

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/principal"
)

func askDecision() Decision {
	return Decision{
		Kind:   KindAsk,
		Reason: "need a choice",
		Question: &Question{
			Prompt: "Which approach?",
			Options: []Option{
				{ID: "a", Label: "Approach A", Detail: "smaller"},
				{ID: "b", Label: "Approach B"},
			},
			AllowOther: true,
		},
	}
}

func TestValidateAcceptsAnAskAndRefusesMixedKinds(t *testing.T) {
	decision := askDecision()
	plan, findings := Validate(decision, testPolicy())
	if len(findings) != 0 {
		t.Fatalf("Validate(ask) findings = %v, want none", findings)
	}
	if len(plan.Tasks) != 0 {
		t.Fatalf("Validate(ask) plan = %+v, want no plan", plan)
	}
	if decision.Question.ID != "" {
		t.Fatalf("model question id = %q, want platform assigned later", decision.Question.ID)
	}

	mixed := askDecision()
	mixed.Plan = validDecision().Plan
	if _, findings := Validate(mixed, testPolicy()); len(findings) == 0 {
		t.Fatal("Validate() accepted an ask carrying a plan")
	}
	planWithQuestion := validDecision()
	planWithQuestion.Question = askDecision().Question
	if _, findings := Validate(planWithQuestion, testPolicy()); len(findings) == 0 {
		t.Fatal("Validate() accepted a plan carrying a question")
	}
	noopWithQuestion := Decision{Kind: KindNoop, Question: askDecision().Question}
	if _, findings := Validate(noopWithQuestion, testPolicy()); len(findings) == 0 {
		t.Fatal("Validate() accepted a noop carrying a question")
	}
}

func TestValidateAskBoundsOptionsAndPrompt(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Question)
		want   string
	}{
		{name: "nil question", mutate: nil, want: "needs a question"},
		{name: "missing prompt", mutate: func(q *Question) { q.Prompt = "  " }, want: "prompt"},
		{name: "one option", mutate: func(q *Question) { q.Options = q.Options[:1] }, want: "between 2 and 8"},
		{name: "too many options", mutate: func(q *Question) {
			q.Options = nil
			for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
				q.Options = append(q.Options, Option{ID: id, Label: id})
			}
		}, want: "between 2 and 8"},
		{name: "duplicate option id", mutate: func(q *Question) { q.Options[1].ID = "a" }, want: "twice"},
		{name: "unsafe option id", mutate: func(q *Question) { q.Options[0].ID = "a/b" }, want: "safe token"},
		{name: "missing label", mutate: func(q *Question) { q.Options[0].Label = "" }, want: "label"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision := askDecision()
			if tt.mutate == nil {
				decision.Question = nil
			} else {
				tt.mutate(decision.Question)
			}
			_, findings := Validate(decision, testPolicy())
			if len(findings) == 0 || !strings.Contains(strings.Join(findings, " "), tt.want) {
				t.Fatalf("findings = %v, want %q", findings, tt.want)
			}
		})
	}

	// Long text is cut to its cap, not left unbounded for the brief.
	decision := askDecision()
	long := strings.Repeat("x", 1000)
	decision.Question.Prompt = long
	decision.Question.Options[0].Label = long
	decision.Question.Options[0].Detail = long
	if _, findings := Validate(decision, testPolicy()); len(findings) != 0 {
		t.Fatalf("Validate(long ask) findings = %v", findings)
	}
	if len([]rune(decision.Question.Prompt)) > MaxQuestionPromptChars+1 {
		t.Fatalf("prompt length = %d, want capped", len([]rune(decision.Question.Prompt)))
	}
	if len([]rune(decision.Question.Options[0].Label)) > MaxOptionLabelChars+1 ||
		len([]rune(decision.Question.Options[0].Detail)) > MaxOptionDetailChars+1 {
		t.Fatal("option text was not bounded")
	}
}

func TestPriorAnswersReachTheBriefAndModelRequest(t *testing.T) {
	brief := NewBrief(BriefInput{
		Card: Card{Title: "Move the widget"},
		PriorAnswers: []PriorAnswer{{
			QuestionID: "q-1", Prompt: "Which approach?", OptionID: "b",
			OptionLabel: "Approach B", Reason: "the safer one", Actor: "alice",
		}},
	})
	if len(brief.PriorAnswers) != 1 {
		t.Fatalf("brief prior answers = %+v, want one", brief.PriorAnswers)
	}
	answer := brief.PriorAnswers[0]
	if answer.QuestionID != "q-1" || answer.OptionID != "b" || answer.Reason != "the safer one" || answer.Actor != "alice" {
		t.Fatalf("brief prior answer = %+v", answer)
	}
	server, seen := capturingServer(t, `{"kind":"noop","reason":"done"}`)
	model, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel(): %v", err)
	}
	if _, _, err := model.Decide(context.Background(), brief, "m", "", "sk"); err != nil {
		t.Fatalf("Decide(): %v", err)
	}
	encoded, _ := json.Marshal(brief)
	if !strings.Contains(string(encoded), "the safer one") {
		t.Fatalf("brief JSON = %s, want prior answer reason", encoded)
	}
	if !strings.Contains(seen.messages[0].Content, `"kind":"ask"`) {
		t.Fatal("system contract does not document the ask kind")
	}
	if !strings.Contains(seen.messages[0].Content, "prior_answers") {
		t.Fatal("system contract does not tell the leader to use prior answers")
	}
	if !strings.Contains(seen.messages[1].Content, "the safer one") {
		t.Fatal("model request does not carry the prior answer reason")
	}
}

func TestTurnPassesPriorAnswersAndUserID(t *testing.T) {
	payload, _ := json.Marshal(askDecision())
	keys := &fakeKeys{spend: 0.001}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))
	req := testRequest()
	req.PriorAnswers = []PriorAnswer{{
		QuestionID: "q-1", Prompt: "Which?", OptionID: "a", OptionLabel: "A", Reason: "because", Actor: "alice",
	}}
	req.RequestedBy = principal.Principal{Kind: principal.KindMember, ID: "alice"}
	result, err := turn.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run(): %v", err)
	}
	if result.Failure != FailureNone || result.Decision.Kind != KindAsk {
		t.Fatalf("result = %+v, want ask decision", result)
	}
	if len(keys.requests) != 1 {
		t.Fatalf("key requests = %+v", keys.requests)
	}
	if keys.requests[0].UserID != "alice" {
		t.Fatalf("UserID = %q, want member id alice", keys.requests[0].UserID)
	}
	if keys.requests[0].Metadata["prior_answers"] != "1" {
		t.Fatalf("metadata = %+v, want prior_answers=1", keys.requests[0].Metadata)
	}
}
