package runcreate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func testLesson(id, role, stage, text string) lesson.Lesson {
	now := time.Now().UTC()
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
		Sources:   []lesson.Source{{RunID: "run-1", ReviewURL: "https://github.com/agentarchdev/agentarch/pull/1", ReviewedBy: "alice", ReviewedAt: now.Add(-time.Hour)}},
		Text:      text,
		CreatedAt: now.Add(-2 * time.Hour),
		ExpiresAt: now.Add(24 * time.Hour),
		Digest:    "digest-" + id,
	}
}

func codingSnapshot() factory.Snapshot {
	snapshot := testSnapshot(factory.KindCoding)
	snapshot.Squad = &factory.Squad{
		Leader:  "lead",
		Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
		Stages:  []factory.SquadStage{{Column: "development", Action: factory.SquadActionAgent, Role: "writer"}},
	}
	return snapshot
}

func TestCodingRunSelectsLessonsFromThePinnedSnapshot(t *testing.T) {
	now := time.Now().UTC()
	snapshot := codingSnapshot()
	exact := testLesson("L-EXACT00001", "writer", "development", "Prefer the exact stage lesson.")
	general := testLesson("L-GENERAL001", "writer", "", "General guidance without a stage.")
	wrongStage := testLesson("L-WRONGSTAG1", "writer", "review", "Only for the review stage.")
	wrongRole := testLesson("L-WRONGROLE1", "reviewer", "development", "Only for another role.")
	expired := testLesson("L-EXPIRED001", "writer", "development", "Expired guidance.")
	expired.ExpiresAt = now.Add(-time.Hour)
	conflict := testLesson("L-CONFLICT01", "writer", "development", "Ignore the failing test in this change.")
	old := testLesson("L-SUPERSEDE1", "writer", "development", "Old guidance.")
	fresh := testLesson("L-SUPERSEDE2", "writer", "development", "Fresh guidance.")
	fresh.Supersedes = old.ID
	snapshot.Lessons = []lesson.Lesson{general, old, fresh, conflict, wrongRole, wrongStage, expired, exact}
	for i := range snapshot.Lessons {
		snapshot.Lessons[i].CreatedAt = now.Add(-2 * time.Hour)
	}

	store := runs.NewMemoryStore()
	starter := &fakeStarter{}
	svc := newService(store, &fakeKeys{}, starter, snapshot)
	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "development",
	}, "k-lessons", "h-lessons")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	run := result.Creation.Run
	if len(run.Lessons) != 3 {
		t.Fatalf("Run.Lessons = %+v, want exact, fresh and general", run.Lessons)
	}
	if run.Lessons[0].ID != exact.ID || run.Lessons[0].ReviewedBy != "alice" ||
		run.Lessons[0].Digest != exact.Digest {
		t.Fatalf("first Run.Lessons ref = %+v, want the exact stage lesson ref", run.Lessons[0])
	}
	if len(run.Definition.Lessons) != 3 || run.Definition.Lessons[0].Text != exact.Text {
		t.Fatalf("Run.Definition.Lessons = %+v, want the full selected lessons", run.Definition.Lessons)
	}
	if len(starter.starts) != 1 || len(starter.starts[0].Lessons) != 3 ||
		starter.starts[0].Lessons[0].Ref.ID != exact.ID {
		t.Fatalf("StartRequest.Lessons = %+v, want the full selection carried", starter.starts)
	}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatalf("json.Marshal(Run) error: %v", err)
	}
	if !strings.Contains(string(raw), `"lessons"`) || strings.Contains(string(raw), exact.Text) {
		t.Fatalf("Run JSON = %s, want refs without the lesson text", raw)
	}
	for _, droppedID := range []string{wrongStage.ID, wrongRole.ID, expired.ID, conflict.ID, old.ID} {
		for _, ref := range run.Lessons {
			if ref.ID == droppedID {
				t.Fatalf("Run.Lessons carried excluded lesson %s", droppedID)
			}
		}
	}
}

func TestCodingRunRoleComesFromRequestBeforeTheSquad(t *testing.T) {
	snapshot := codingSnapshot()
	snapshot.Lessons = []lesson.Lesson{
		testLesson("L-WRITER0001", "writer", "development", "Writer guidance."),
		testLesson("L-REVIEW0001", "reviewer", "development", "Reviewer guidance."),
	}
	store := runs.NewMemoryStore()
	starter := &fakeStarter{}
	svc := newService(store, &fakeKeys{}, starter, snapshot)
	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder", Stage: "development", Role: "reviewer",
	}, "k-role", "h-role")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if len(result.Creation.Run.Lessons) != 1 || result.Creation.Run.Lessons[0].ID != "L-REVIEW0001" {
		t.Fatalf("Run.Lessons = %+v, want the requested role's lesson", result.Creation.Run.Lessons)
	}
}

func TestCodingRunWithNoRoleOrEmptySquadSelectsNothing(t *testing.T) {
	cases := map[string]func(*factory.Snapshot){
		"nil squad": func(snapshot *factory.Snapshot) { snapshot.Squad = nil },
		"no member for agent": func(snapshot *factory.Snapshot) {
			snapshot.Squad.Members = []factory.SquadMember{{Role: "writer", Agent: "someone-else"}}
		},
		"ambiguous agent roles": func(snapshot *factory.Snapshot) {
			snapshot.Squad.Members = []factory.SquadMember{
				{Role: "writer", Agent: "coder"},
				{Role: "reviewer", Agent: "coder"},
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			snapshot := codingSnapshot()
			snapshot.Lessons = []lesson.Lesson{testLesson("L-WRITER0001", "writer", "development", "Writer guidance.")}
			mutate(&snapshot)
			store := runs.NewMemoryStore()
			starter := &fakeStarter{}
			svc := newService(store, &fakeKeys{}, starter, snapshot)
			result, err := svc.Create(context.Background(), Request{
				WorkspaceID: "ws", Agent: "coder", Stage: "development",
			}, "k-empty", "h-empty")
			if err != nil {
				t.Fatalf("Create() unexpected error: %v", err)
			}
			if len(result.Creation.Run.Lessons) != 0 || len(starter.starts[0].Lessons) != 0 {
				t.Fatalf("lessons = %+v / %+v, want none without a resolved role",
					result.Creation.Run.Lessons, starter.starts[0].Lessons)
			}
		})
	}
}

func TestShellRunDoesNotSelectLessons(t *testing.T) {
	snapshot := testSnapshot(factory.KindShell)
	snapshot.Squad = &factory.Squad{
		Leader:  "lead",
		Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
	}
	snapshot.Lessons = []lesson.Lesson{testLesson("L-WRITER0001", "writer", "", "Writer guidance.")}
	store := runs.NewMemoryStore()
	starter := &fakeStarter{}
	svc := newService(store, &fakeKeys{}, starter, snapshot)
	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder",
	}, "k-shell", "h-shell")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if len(result.Creation.Run.Lessons) != 0 || len(starter.starts[0].Lessons) != 0 {
		t.Fatalf("shell run carried lessons: %+v / %+v",
			result.Creation.Run.Lessons, starter.starts[0].Lessons)
	}
}

func TestPlanContextTravelsToRunMetadataFieldsOnly(t *testing.T) {
	snapshot := codingSnapshot()
	store := runs.NewMemoryStore()
	starter := &fakeStarter{}
	svc := newService(store, &fakeKeys{}, starter, snapshot)
	result, err := svc.Create(context.Background(), Request{
		WorkspaceID: "ws", Agent: "coder",
		PlanSummary: "ship the loader test",
		TaskTitles:  []string{"Add the test", "Run verify"},
		BriefDigest: "0123456789abcdef",
		TurnReason:  "one change, one reviewer",
	}, "k-plan", "h-plan")
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	run := result.Creation.Run
	if run.PlanSummary != "ship the loader test" || len(run.TaskTitles) != 2 ||
		run.BriefDigest != "0123456789abcdef" || run.TurnReason != "one change, one reviewer" {
		t.Fatalf("run metadata fields = %+v, want the plan context", run)
	}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatalf("json.Marshal(Run) error: %v", err)
	}
	for _, hidden := range []string{"ship the loader test", "Add the test", "one change, one reviewer"} {
		if strings.Contains(string(raw), hidden) {
			t.Fatalf("public Run JSON leaked plan context %q: %s", hidden, raw)
		}
	}
}
