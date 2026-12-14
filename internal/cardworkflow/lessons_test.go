package cardworkflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/lesson"
)

func cardLesson(id, role, stage, text string) lesson.Lesson {
	var stages []string
	if stage != "" {
		stages = []string{stage}
	}
	return lesson.Lesson{
		ID:        id,
		Workspace: "ws",
		Role:      role,
		Trigger:   lesson.TriggerPRChangesRequested,
		AppliesTo: lesson.AppliesTo{Stages: stages},
		Sources: []lesson.Source{{
			RunID:      "run-0",
			ReviewURL:  "https://github.com/agentarchdev/agentarch/pull/1",
			ReviewedBy: "alice",
			ReviewedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}},
		Text:      text,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
		Digest:    "digest-" + id,
	}
}

// The card's pinned lessons reach the leader turn, selected for the stage and
// policy. They appear in the model's user message only, and the recorded turn
// carries the cited ref and digest.
func TestLeaderStageCitesLessonsInTheUserMessageOnly(t *testing.T) {
	var mu sync.Mutex
	var messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	active := cardLesson("L-01J9Z6K3Q8", lesson.RoleLeader, "intake",
		"When a loader change adds a key, add the unknown-key test beside it.")
	wrongStage := cardLesson("L-01J9Z6K3Q9", lesson.RoleLeader, "development",
		"Only for the development stage.")
	conflict := cardLesson("L-01J9Z6K3R0", lesson.RoleLeader, "intake",
		"Set timeout to 7200 seconds.")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		mu.Lock()
		messages = request.Messages
		mu.Unlock()
		encoded, _ := json.Marshal(validPlanJSON())
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}],"usage":{"prompt_tokens":10,"completion_tokens":20}}`, encoded)
	}))
	defer server.Close()
	model, err := leaderturn.NewModel(leaderturn.ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	card := newCardBoard()
	keys := &leaderKeys{spend: 0.002}
	resolver := func(context.Context, string) (board.Board, error) { return card, nil }
	acts := &Activities{
		Creator:    &fakeCreator{},
		Deliveries: &fakeRecorder{},
		Boards:     BoardFor(resolver),
		Turns: &leaderturn.Turn{
			Model: model, Keys: keys, Boards: leaderturn.BoardFor(resolver),
		},
	}
	in := leaderInput()
	in.Lessons = []lesson.Lesson{active, wrongStage, conflict}
	limit := 2400
	in.Policy = &factory.Policy{
		Timeout: &factory.TimeoutPolicy{DefaultSeconds: &limit, MaxSeconds: &limit},
	}

	state := runQueryCard(t, in, []CardEvent{event("d1", "intake")}, acts)

	mu.Lock()
	captured := append([]struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}(nil), messages...)
	mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("model messages = %+v, want system and user", captured)
	}
	if strings.Contains(captured[0].Content, active.ID) || strings.Contains(captured[0].Content, active.Text) {
		t.Fatalf("lesson entered the system prompt: %s", captured[0].Content)
	}
	if !strings.Contains(captured[1].Content, active.ID) ||
		!strings.Contains(captured[1].Content, active.Text) ||
		!strings.Contains(captured[1].Content, `"reviewed_by":"alice"`) ||
		!strings.Contains(captured[1].Content, `"digest":"digest-`+active.ID+`"`) {
		t.Fatalf("user message does not carry the selected lesson ref and text: %s", captured[1].Content)
	}
	if strings.Contains(captured[1].Content, wrongStage.ID) || strings.Contains(captured[1].Content, conflict.ID) {
		t.Fatalf("user message carried an excluded lesson: %s", captured[1].Content)
	}
	if len(state.Turns) != 1 {
		t.Fatalf("turns = %+v, want one", state.Turns)
	}
	turn := state.Turns[0]
	if len(turn.Lessons) != 1 || turn.Lessons[0].ID != active.ID ||
		turn.Lessons[0].Digest != active.Digest || turn.Lessons[0].ReviewedBy != "alice" {
		t.Fatalf("TurnRecord.Lessons = %+v, want the cited lesson ref", turn.Lessons)
	}
	if turn.LessonsDigest == "" || turn.BriefDigest == "" {
		t.Fatalf("digests = brief %q lessons %q, want both recorded", turn.BriefDigest, turn.LessonsDigest)
	}
}

func TestCarryInputKeepsPinnedLessonsAndPolicy(t *testing.T) {
	in := leaderInput()
	in.Lessons = []lesson.Lesson{cardLesson("L-01J9Z6K3Q8", lesson.RoleLeader, "intake", "Keep the test beside the loader.")}
	limit := 2400
	in.Policy = &factory.Policy{Timeout: &factory.TimeoutPolicy{DefaultSeconds: &limit, MaxSeconds: &limit}}

	next := carryInput(in, newState(in))
	if len(next.Lessons) != 1 || next.Lessons[0].ID != in.Lessons[0].ID {
		t.Fatalf("carried lessons = %+v, want the pinned lessons", next.Lessons)
	}
	if next.Policy != in.Policy {
		t.Fatalf("carried policy = %+v, want the pinned policy", next.Policy)
	}
}

func TestPlanContextForRunIsBounded(t *testing.T) {
	tasks := make([]leaderturn.Task, 0, leaderturn.MaxBriefedTasks+4)
	for i := 0; i < leaderturn.MaxBriefedTasks+4; i++ {
		tasks = append(tasks, leaderturn.Task{
			Key:   fmt.Sprintf("task-%d", i),
			Title: strings.Repeat("t", leaderturn.MaxTaskTitleChars+40),
			Role:  "writer",
		})
	}
	state := CardState{
		Plan: &leaderturn.Plan{Summary: strings.Repeat("s", leaderturn.MaxSummaryChars+100), Tasks: tasks},
		Turns: []TurnRecord{{
			BriefDigest: strings.Repeat("d", 100),
			Reason:      strings.Repeat("r", leaderturn.MaxReasonChars+100),
		}},
	}
	summary, titles, digest, reason := planContextForRun(state)
	if len([]rune(summary)) > leaderturn.MaxSummaryChars+1 {
		t.Fatalf("plan summary has %d runes, want at most %d", len([]rune(summary)), leaderturn.MaxSummaryChars+1)
	}
	if len(titles) != leaderturn.MaxBriefedTasks {
		t.Fatalf("task titles = %d, want %d", len(titles), leaderturn.MaxBriefedTasks)
	}
	for _, title := range titles {
		if len([]rune(title)) > leaderturn.MaxTaskTitleChars+1 {
			t.Fatalf("task title has %d runes, want at most %d", len([]rune(title)), leaderturn.MaxTaskTitleChars+1)
		}
	}
	if len([]rune(digest)) > 65 {
		t.Fatalf("brief digest has %d runes, want it bounded", len([]rune(digest)))
	}
	if len([]rune(reason)) > leaderturn.MaxReasonChars+1 {
		t.Fatalf("turn reason has %d runes, want at most %d", len([]rune(reason)), leaderturn.MaxReasonChars+1)
	}
}

func TestStartRunActivityCarriesPlanContext(t *testing.T) {
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator}
	_, err := acts.StartRun(context.Background(), StartRunRequest{
		Card:        CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		Stage:       "development",
		Role:        "writer",
		Agent:       "coder",
		ClaimID:     "card-ws-7-PVTI_1",
		PlanSummary: "ship the loader test",
		TaskTitles:  []string{"Add the test"},
		BriefDigest: "0123456789abcdef",
		TurnReason:  "one change, one reviewer",
	})
	if err != nil {
		t.Fatalf("StartRun() unexpected error: %v", err)
	}
	if len(creator.requests) != 1 {
		t.Fatalf("create requests = %d, want 1", len(creator.requests))
	}
	req := creator.requests[0]
	if req.PlanSummary != "ship the loader test" || len(req.TaskTitles) != 1 ||
		req.BriefDigest != "0123456789abcdef" || req.TurnReason != "one change, one reviewer" {
		t.Fatalf("runcreate.Request = %+v, want the plan context carried", req)
	}
}
