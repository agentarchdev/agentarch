package lessonturn

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/rejection"
)

func TestAssembleEvidenceContextCarriesPinnedLessonLinks(t *testing.T) {
	f := newEvidenceFixture(t)
	snap := testSnapshot(testConfigVer)
	expired := activeLessonForTest("L-EXPIRED001", "An expired lesson.", testNow.Add(-time.Hour))
	older := activeLessonForTest("L-OLDER00001", "An older active lesson.", testNow.Add(24*time.Hour))
	newer := activeLessonForTest("L-NEWER00001", "A newer active lesson.", testNow.Add(48*time.Hour))
	newer.Supersedes = older.ID
	snap.Lessons = []lesson.Lesson{newer, expired, older}
	f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap

	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID,
		Record:      f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("result status = %q, want recorded", result.Status)
	}
	links := result.Context.Lessons
	if len(links) != 2 || links[0].ID != newer.ID || links[0].Supersedes != older.ID ||
		links[1].ID != older.ID || links[1].Supersedes != "" {
		t.Fatalf("context lesson links = %+v, want non-expired sorted links with supersedes", links)
	}
	if len(result.Bundle.ExistingLessons) != 1 || result.Bundle.ExistingLessons[0].ID != newer.ID {
		t.Fatalf("bundle existing lessons = %+v, want only the active newer lesson", result.Bundle.ExistingLessons)
	}
	if result.Context.Trigger != rejection.TriggerPRChangesRequested {
		t.Fatalf("context trigger = %q, want rejection trigger", result.Context.Trigger)
	}
	if len(result.Context.Stages) != 2 || result.Context.Stages[0] != "development" ||
		result.Context.Stages[1] != "review" {
		t.Fatalf("context stages = %v, want configured squad columns", result.Context.Stages)
	}
}

func TestAssembleEvidenceCarriesSharedLessonsFromPinnedSnapshot(t *testing.T) {
	f := newEvidenceFixture(t)
	snap := testSnapshot(testConfigVer)
	shared := activeLessonForTest("L-SHARED00001", "Shared company lesson.", testNow.Add(48*time.Hour))
	shared.Workspace = lesson.SharedWorkspace
	snap.Lessons = []lesson.Lesson{shared}
	f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap

	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID,
		Record:      f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	if len(result.Bundle.ExistingLessons) != 1 || result.Bundle.ExistingLessons[0].ID != shared.ID {
		t.Fatalf("existing lessons = %+v, want shared lesson %s", result.Bundle.ExistingLessons, shared.ID)
	}
	if len(result.Context.Lessons) != 1 || result.Context.Lessons[0].ID != shared.ID {
		t.Fatalf("lesson links = %+v, want shared lesson %s", result.Context.Lessons, shared.ID)
	}
}

func TestAssembleEvidenceDigestChangesWhenSquadStagesChange(t *testing.T) {
	build := func(t *testing.T, stages []factory.SquadStage) string {
		t.Helper()
		f := newEvidenceFixture(t)
		snap := testSnapshot(testConfigVer)
		snap.Squad.Stages = stages
		f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID,
			Record:      f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		return result.Digest
	}
	first := build(t, []factory.SquadStage{
		{Column: "development", Action: factory.SquadActionAgent, Role: "writer"},
		{Column: "review", Action: factory.SquadActionHuman},
	})
	second := build(t, []factory.SquadStage{
		{Column: "development", Action: factory.SquadActionAgent, Role: "writer"},
		{Column: "review", Action: factory.SquadActionHuman},
		{Column: "done", Action: factory.SquadActionNone},
	})
	if first == second {
		t.Fatalf("evidence digest %q did not change when squad stages changed", first)
	}
}
