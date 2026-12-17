package workflow

import (
	"testing"

	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
)

func selectedLessonFixture() lesson.Selected {
	return lesson.Selected{
		Lesson: lesson.Lesson{
			ID: "L-01J9Z6K3Q8", Workspace: "ws-1", Role: "writer", Trigger: lesson.TriggerPRChangesRequested,
			Text: "Add the unknown-key test beside the loader change.",
		},
		Ref: lesson.LessonRef{
			ID: "L-01J9Z6K3Q8", Digest: "digest-1",
			SourceURL: "https://github.com/agentarchdev/agentarch/pull/1", RunID: "run-0", ReviewedBy: "alice",
		},
		Text: "Add the unknown-key test beside the loader change.",
	}
}

func TestInputFromRequestCarriesLessonsAndRefs(t *testing.T) {
	selected := selectedLessonFixture()
	req := runs.StartRequest{
		Run: runs.Run{
			ID: testRunID, WorkspaceID: "ws-1", ProjectID: "proj-1", SpecID: "spec-1",
			Agent: "coder", Model: "deepseek-chat",
			Lessons: []lesson.LessonRef{selected.Ref},
			Definition: runs.AgentConfig{
				Name: "coder", Kind: "coding", Lessons: []lesson.Selected{selected},
			},
		},
		Namespace: "control-plane",
		Lessons:   []lesson.Selected{selected},
	}
	in := InputFromRequest(req)
	if len(in.Lessons) != 1 || in.Lessons[0].Ref.ID != selected.Ref.ID ||
		in.Lessons[0].Text != selected.Text {
		t.Fatalf("Input.Lessons = %+v, want the selected lesson", in.Lessons)
	}
	if len(in.LessonRefs) != 1 || in.LessonRefs[0] != selected.Ref {
		t.Fatalf("Input.LessonRefs = %+v, want the run's lesson ref", in.LessonRefs)
	}
	run := in.run()
	if len(run.Lessons) != 1 || run.Lessons[0] != selected.Ref {
		t.Fatalf("Input.run().Lessons = %+v, want the read-only refs", run.Lessons)
	}
	handoff := handoffRequest(in, run, nil)
	if len(handoff.Lessons) != 1 || handoff.Lessons[0] != selected.Ref {
		t.Fatalf("HandoffRequest.Lessons = %+v, want the refs carried", handoff.Lessons)
	}
	if got := handoff.toHandoff(); len(got.Lessons) != 1 || got.Lessons[0] != selected.Ref {
		t.Fatalf("handoff.Request.Lessons = %+v, want the refs carried", got.Lessons)
	}

	// A caller that passes only the selected lessons still gets refs derived
	// from them.
	fallback := InputFromRequest(runs.StartRequest{
		Run: runs.Run{
			ID: testRunID, WorkspaceID: "ws-1", ProjectID: "proj-1", SpecID: "spec-1",
			Agent: "coder", Model: "deepseek-chat",
		},
		Lessons: []lesson.Selected{selected},
	})
	if len(fallback.LessonRefs) != 1 || fallback.LessonRefs[0] != selected.Ref {
		t.Fatalf("derived refs = %+v, want the selected lesson's ref", fallback.LessonRefs)
	}
	if len(fallback.run().Lessons) != 1 || fallback.run().Lessons[0] != selected.Ref {
		t.Fatalf("derived run lessons = %+v, want the selected lesson's ref", fallback.run().Lessons)
	}
}

func TestCreateRunCarriesLessonsToTheSandboxRequest(t *testing.T) {
	selected := selectedLessonFixture()
	env := newTestEnv(t)
	in := testInput()
	in.Definition = runs.AgentConfig{Name: "coder", Kind: "coding", Model: "deepseek-chat"}
	in.Lessons = []lesson.Selected{selected}
	env.activities.GitTokens = &fakeGitTokens{token: "ghs_test"}

	if _, err := env.activities.CreateRun(t.Context(), in); err != nil {
		t.Fatalf("CreateRun() unexpected error: %v", err)
	}
	requests := env.runtime.createRequests()
	if len(requests) != 1 {
		t.Fatalf("create requests = %d, want 1", len(requests))
	}
	if len(requests[0].Lessons) != 1 || requests[0].Lessons[0].Ref.ID != selected.Ref.ID ||
		requests[0].Lessons[0].Text != selected.Text {
		t.Fatalf("sandbox.RunRequest.Lessons = %+v, want the selected lesson", requests[0].Lessons)
	}
}

func TestWorkflowViewCarriesLessonRefs(t *testing.T) {
	selected := selectedLessonFixture()
	env := newTestEnv(t, sandbox.RunSucceeded)
	in := testInput()
	in.Lessons = []lesson.Selected{selected}
	in.LessonRefs = []lesson.LessonRef{selected.Ref}

	view, err := env.executeInput(t, in, nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", view.Run.Status)
	}
	if len(view.Run.Lessons) != 1 || view.Run.Lessons[0] != selected.Ref {
		t.Fatalf("view.Run.Lessons = %+v, want the cited ref", view.Run.Lessons)
	}
}
