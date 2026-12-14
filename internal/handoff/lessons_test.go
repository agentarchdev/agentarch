package handoff

import (
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

func TestBuildArtifactReadsTheLessonsMarker(t *testing.T) {
	log := strings.Join([]string{
		"agentarch-run: result done",
		"agentarch-run: lessons L-01J9Z6K3Q8,L-01J9Z6K3Q9",
		"agentarch-run: lessons L-01J9Z6K3Q8, L-01J9Z6K3Q9 , L-01J9Z6K3Q8",
		"",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if len(artifact.Lessons) != 2 || artifact.Lessons[0] != "L-01J9Z6K3Q8" ||
		artifact.Lessons[1] != "L-01J9Z6K3Q9" {
		t.Fatalf("artifact.Lessons = %v, want the last marker's ids in order", artifact.Lessons)
	}
	if got := BuildArtifact("agentarch-run: result done\n", ""); len(got.Lessons) != 0 {
		t.Fatalf("artifact.Lessons = %v, want none without a marker", got.Lessons)
	}
}

func TestBodyNamesTheLessonsOnOneLine(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws",
		Status:      "succeeded",
		Artifact:    Artifact{Answer: "done"},
		Lessons: []lesson.LessonRef{
			{ID: "L-01J9Z6K3Q8", ReviewedBy: "alice"},
			{ID: "L-01J9Z6K3Q9", ReviewedBy: "bob"},
		},
	})
	want := "- Lessons: L-01J9Z6K3Q8 (reviewed by alice), L-01J9Z6K3Q9 (reviewed by bob)\n"
	if !strings.Contains(body, want) {
		t.Fatalf("body does not contain the lessons line %q:\n%s", want, body)
	}
	if strings.Count(body, "- Lessons:") != 1 {
		t.Fatalf("body has %d lessons lines, want one:\n%s", strings.Count(body, "- Lessons:"), body)
	}
}

func TestBodyUsesMarkerIdsWhenRefsAreAbsent(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws",
		Status:      "succeeded",
		Coding:      true,
		Artifact: Artifact{
			Absent:  "the completion was not found in the run pod's log",
			Lessons: []string{"L-01J9Z6K3Q8"},
		},
	})
	if !strings.Contains(body, "- Lessons: L-01J9Z6K3Q8\n") {
		t.Fatalf("body does not name the marker lesson:\n%s", body)
	}
}

func TestBodyOmitsLessonsWhenThereAreNone(t *testing.T) {
	body := Body(Request{RunID: "run-1", WorkspaceID: "ws", Status: "succeeded"})
	if strings.Contains(body, "Lessons") {
		t.Fatalf("body without lessons names a lessons line:\n%s", body)
	}
}
