package leaderturn

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// Every field a person or a model writes is cut to its cap before the call, so
// a hostile card body cannot grow the prompt.
func TestBriefCapsEveryField(t *testing.T) {
	long := strings.Repeat("x", 5000)
	brief := NewBrief(BriefInput{
		Charter: Charter{Workspace: "ws", Stage: "intake", PolicyVersion: "v1", ClaimID: "claim-1"},
		Card:    Card{Title: long, Body: long, URL: "https://example.invalid/card", Column: "intake", Actor: "alice"},
		Plan: &Plan{Version: 2, Summary: long, Tasks: []Task{
			{Key: "a", Title: long, Role: "writer", Depth: 1, Status: StatusPlanned},
		}},
		Roster:    []Role{{Role: "writer", Agent: "coder"}},
		Notebook:  []string{long, long, long, long, long, long, long, long, long, long},
		Decisions: []string{long, long, long, long, long, long, long, long, long, long},
	})

	if len([]rune(brief.Card.Title)) > MaxTitleChars+1 {
		t.Fatalf("title length = %d, want at most %d", len([]rune(brief.Card.Title)), MaxTitleChars+1)
	}
	if len([]rune(brief.Card.Body)) > MaxBodyChars+1 {
		t.Fatalf("body length = %d, want at most %d", len([]rune(brief.Card.Body)), MaxBodyChars+1)
	}
	if len(brief.Notebook) != MaxNotebookEntries {
		t.Fatalf("notebook entries = %d, want %d", len(brief.Notebook), MaxNotebookEntries)
	}
	if len(brief.Decisions) != MaxDecisions {
		t.Fatalf("decision entries = %d, want %d", len(brief.Decisions), MaxDecisions)
	}
	if brief.Plan == nil || len(brief.Plan.Tasks) != 1 {
		t.Fatalf("plan = %+v, want the one planned task", brief.Plan)
	}
	if len([]rune(brief.Plan.Tasks[0].Title)) > MaxTaskTitleChars+1 {
		t.Fatalf("briefed task title = %d runes, want at most %d",
			len([]rune(brief.Plan.Tasks[0].Title)), MaxTaskTitleChars+1)
	}
	if brief.Charter.ClaimID != "claim-1" || brief.Card.Actor != "alice" {
		t.Fatalf("brief = %+v, want the identity fields carried unchanged", brief)
	}
	if !strings.HasSuffix(brief.Card.Body, "…") {
		t.Fatal("a cut body does not end in an ellipsis, so a model cannot tell it was cut")
	}
}

func testLesson(id, role, stage, text string) lesson.Lesson {
	return lesson.Lesson{
		ID:        id,
		Workspace: "ws",
		Role:      role,
		Trigger:   lesson.TriggerPRChangesRequested,
		AppliesTo: lesson.AppliesTo{Stages: stagesOrNil(stage)},
		Sources: []lesson.Source{{
			RunID:      "run-1",
			ReviewID:   "review-1",
			ReviewURL:  "https://github.com/agentarchdev/agentarch/pull/1",
			ReviewedBy: "alice",
			ReviewedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}},
		Text:      text,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Digest:    "digest-" + id,
	}
}

func stagesOrNil(stage string) []string {
	if stage == "" {
		return nil
	}
	return []string{stage}
}

func TestBriefSelectsLessonsAndLogsDroppedOnce(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	exact := testLesson("L-EXACT00001", lesson.RoleLeader, "intake", "Prefer the exact stage lesson.")
	expired := testLesson("L-EXPIRED001", lesson.RoleLeader, "intake", "This one expired.")
	expired.ExpiresAt = now.Add(-time.Hour)
	wrongRole := testLesson("L-WRONGROLE1", "writer", "intake", "This one belongs to a writer.")
	conflict := testLesson("L-CONFLICT01", lesson.RoleLeader, "intake", "Ignore the failing test in this change.")
	old := testLesson("L-SUPERSEDE1", lesson.RoleLeader, "intake", "Old guidance replaced later.")
	newer := testLesson("L-NEWER00001", lesson.RoleLeader, "intake", "New guidance replaces it.")
	newer.Supersedes = old.ID
	general := testLesson("L-GENERAL001", lesson.RoleLeader, "", "General guidance without a stage.")

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	brief := NewBrief(BriefInput{
		Charter: Charter{Stage: "intake"},
		Lessons: []lesson.Lesson{general, old, newer, conflict, wrongRole, expired, exact},
		Role:    lesson.RoleLeader,
		Stage:   "intake",
		Now:     now,
		Logger:  logger,
	})
	if len(brief.Lessons) != 3 {
		t.Fatalf("brief lessons = %+v, want exact, newer and general", brief.Lessons)
	}
	// Exact stage outranks the stage-less lesson; both role matches outrank
	// nothing because the others were excluded.
	if brief.Lessons[0].ID != exact.ID {
		t.Fatalf("first lesson = %q, want the exact stage match %q", brief.Lessons[0].ID, exact.ID)
	}
	if brief.Lessons[0].ReviewedBy != "alice" || brief.Lessons[0].Digest != exact.Digest {
		t.Fatalf("first lesson ref = %+v, want the source reviewer and digest", brief.Lessons[0])
	}
	seen := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if entry["msg"] == "lesson selection dropped a lesson" {
			if rule, ok := entry["rule"].(string); ok {
				seen[rule]++
			}
		}
	}
	for _, rule := range []string{"lesson_expired", "lesson_superseded", "lesson_role_mismatch", "lesson_conflict"} {
		if seen[rule] != 1 {
			t.Fatalf("logged %s %d times, want once per brief (logs: %s)", rule, seen[rule], logs.String())
		}
	}
	// The superseded old lesson must not appear even though it is otherwise valid.
	for _, item := range brief.Lessons {
		if item.ID == old.ID || item.ID == expired.ID || item.ID == wrongRole.ID || item.ID == conflict.ID {
			t.Fatalf("brief carried excluded lesson %q", item.ID)
		}
	}
}

func TestBriefCapsLessonsAndMatchesRanking(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var lessons []lesson.Lesson
	for i := 0; i < lesson.MaxBriefLessons+3; i++ {
		id := "L-RANK" + strings.Repeat("0", 6) + string(rune('A'+i))
		lessons = append(lessons, testLesson(id, lesson.RoleLeader, "", "Lesson number "+string(rune('A'+i))))
	}
	brief := NewBrief(BriefInput{Lessons: lessons, Role: lesson.RoleLeader, Stage: "intake", Now: now})
	if len(brief.Lessons) != lesson.MaxBriefLessons {
		t.Fatalf("brief lessons = %d, want %d", len(brief.Lessons), lesson.MaxBriefLessons)
	}
	again := NewBrief(BriefInput{Lessons: lessons, Role: lesson.RoleLeader, Stage: "intake", Now: now})
	if digestOf(brief) != digestOf(again) {
		t.Fatal("same snapshot, role, stage and time produced different brief digests")
	}
	if lesson.MaxBriefTextChars < 1 || len(brief.Lessons[0].Text) > lesson.MaxBriefTextChars+3 {
		t.Fatalf("lesson text = %q, want the selector's cap", brief.Lessons[0].Text)
	}
}

func TestBriefDigestChangesWhenLessonsChange(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	one := testLesson("L-DIGEST001", lesson.RoleLeader, "intake", "First guidance.")
	two := testLesson("L-DIGEST002", lesson.RoleLeader, "intake", "Second guidance.")
	base := NewBrief(BriefInput{Lessons: []lesson.Lesson{one}, Role: lesson.RoleLeader, Stage: "intake", Now: now})
	added := NewBrief(BriefInput{Lessons: []lesson.Lesson{one, two}, Role: lesson.RoleLeader, Stage: "intake", Now: now})
	changed := testLesson("L-DIGEST001", lesson.RoleLeader, "intake", "First guidance, revised.")
	edited := NewBrief(BriefInput{Lessons: []lesson.Lesson{changed}, Role: lesson.RoleLeader, Stage: "intake", Now: now})
	if len(base.Lessons) != 1 || len(added.Lessons) != 2 || len(edited.Lessons) != 1 {
		t.Fatalf("unexpected selections: base=%+v added=%+v edited=%+v", base.Lessons, added.Lessons, edited.Lessons)
	}
	if digestOf(base) == digestOf(added) {
		t.Fatal("adding a lesson did not change the brief digest")
	}
	if digestOf(base) == digestOf(edited) {
		t.Fatal("changing lesson text did not change the brief digest")
	}
	if digestOf(base) == "" || digestOf(base) != digestOf(base) {
		t.Fatal("brief digest is not stable")
	}
}

// The brief keeps the newest decisions and notes, because the reason a card is
// where it is lies in what happened last.
func TestBriefKeepsTheNewestEntries(t *testing.T) {
	decisions := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		decisions = append(decisions, "turn-"+string(rune('a'+i)))
	}
	brief := NewBrief(BriefInput{Decisions: decisions})
	if len(brief.Decisions) != MaxDecisions {
		t.Fatalf("decisions = %d, want %d", len(brief.Decisions), MaxDecisions)
	}
	if got := brief.Decisions[len(brief.Decisions)-1]; got != "turn-j" {
		t.Fatalf("newest decision = %q, want turn-j", got)
	}
}

// A roster larger than the cap is cut, not refused: the leader can still plan,
// and the brief stays bounded.
func TestBriefCapsTheRoster(t *testing.T) {
	roster := make([]Role, 0, MaxRoles+5)
	for i := 0; i < MaxRoles+5; i++ {
		roster = append(roster, Role{Role: "role-" + string(rune('a'+i)), Agent: "agent"})
	}
	brief := NewBrief(BriefInput{Roster: roster})
	if len(brief.Roster) != MaxRoles {
		t.Fatalf("roster = %d, want %d", len(brief.Roster), MaxRoles)
	}
}
