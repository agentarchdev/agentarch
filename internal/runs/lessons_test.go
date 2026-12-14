package runs

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

func TestRunLessonsAreReadOnlyPublicRefs(t *testing.T) {
	run := Run{
		ID:          "run-1",
		Status:      StatusSucceeded,
		Lessons:     []lesson.LessonRef{{ID: "L-01J9Z6K3Q8", Digest: "digest", SourceURL: "https://example.test/review", ReviewedBy: "alice"}},
		PlanSummary: "hidden plan summary",
		TaskTitles:  []string{"hidden task"},
		BriefDigest: "hidden digest",
		TurnReason:  "hidden reason",
	}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatalf("json.Marshal(Run) error: %v", err)
	}
	encoded := string(raw)
	for _, want := range []string{`"lessons"`, `"id":"L-01J9Z6K3Q8"`, `"reviewed_by":"alice"`} {
		if !strings.Contains(encoded, want) {
			t.Fatalf("Run JSON does not contain %s: %s", want, encoded)
		}
	}
	for _, hidden := range []string{"plan_summary", "task_titles", "brief_digest", "turn_reason", "hidden"} {
		if strings.Contains(encoded, hidden) {
			t.Fatalf("Run JSON leaked non-public field %q: %s", hidden, encoded)
		}
	}
}

func TestStartRequestCarriesFullLessons(t *testing.T) {
	selected := lesson.Selected{
		Lesson: lesson.Lesson{ID: "L-01J9Z6K3Q8", Text: "full text"},
		Ref:    lesson.LessonRef{ID: "L-01J9Z6K3Q8", Digest: "digest"},
		Text:   "full text",
	}
	req := StartRequest{Lessons: []lesson.Selected{selected}}
	if len(req.Lessons) != 1 || req.Lessons[0].Ref.ID != "L-01J9Z6K3Q8" ||
		req.Lessons[0].Text != "full text" {
		t.Fatalf("StartRequest.Lessons = %+v, want the full selected lesson", req.Lessons)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal(StartRequest) error: %v", err)
	}
	if !strings.Contains(string(raw), "full text") {
		t.Fatalf("StartRequest JSON = %s, want the selected lessons carried", raw)
	}
}
