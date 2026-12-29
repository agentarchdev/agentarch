package specialist

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func passStep() Step {
	return Step{
		Agent:          "verifier",
		RunID:          "run-1",
		Result:         ResultPass,
		Review:         "Reviewed the diff.",
		CheckedAndFine: []string{"checked the pull request"},
	}
}

func validResult() Result {
	return Result{Rubric: RubricVersion, Steps: []Step{passStep()}}
}

func validRecord() Record {
	return Record{
		Workspace:         "ws",
		Workflow:          "security-review",
		WorkflowVersion:   "version-1",
		Trigger:           TriggerColumn,
		TriggerKey:        "Review/1",
		CardKey:           "ws/project/item",
		Repository:        "Owner/Repo",
		PullRequestNumber: 7,
		HeadSHA:           "ABCDEF",
		Result:            validResult(),
	}
}

func TestResultValidatePassAndFailClosed(t *testing.T) {
	status, err := validResult().Validate()
	if err != nil || status != ResultPass {
		t.Fatalf("Validate() = %q, %v, want pass", status, err)
	}

	uncertain := validResult()
	uncertain.Steps[0].NotSure = []string{"could not check the auth path"}
	if status, err := uncertain.Validate(); err != nil || status != ResultFail {
		t.Fatalf("uncertain Validate() = %q, %v, want fail", status, err)
	}

	truncated := validResult()
	truncated.Steps[0].Truncated = true
	if status, err := truncated.Validate(); err != nil || status != ResultFail {
		t.Fatalf("truncated Validate() = %q, %v, want fail", status, err)
	}

	failed := validResult()
	failed.Steps[0].Result = ResultFail
	if status, err := failed.Validate(); err != nil || status != ResultFail {
		t.Fatalf("failed Validate() = %q, %v, want fail", status, err)
	}

	oneBad := validResult()
	oneBad.Steps = append(oneBad.Steps, Step{
		Agent: "second", RunID: "run-2", Result: ResultPass,
		CheckedAndFine: []string{"checked"},
		NotSure:        []string{"unsure"},
	})
	if status, err := oneBad.Validate(); err != nil || status != ResultFail {
		t.Fatalf("mixed Validate() = %q, %v, want fail when any step is uncertain", status, err)
	}
}

func TestResultValidationFindings(t *testing.T) {
	tooManySteps := validResult()
	for i := 0; i < MaxSteps; i++ {
		tooManySteps.Steps = append(tooManySteps.Steps, Step{
			Agent: "a" + string(rune('a'+i)), RunID: "run-x" + string(rune('a'+i)),
			Result: ResultPass, CheckedAndFine: []string{"ok"},
		})
	}
	tooManyFindings := validResult()
	for i := 0; i <= MaxFindingsPerStep; i++ {
		tooManyFindings.Steps[0].Findings = append(tooManyFindings.Steps[0].Findings, Finding{Message: "x"})
	}
	longMessage := validResult()
	longMessage.Steps[0].Findings = []Finding{{Message: strings.Repeat("x", MaxFindingMessage+1)}}
	blankChecked := validResult()
	blankChecked.Steps[0].CheckedAndFine = []string{" "}
	emptyChecked := validResult()
	emptyChecked.Steps[0].CheckedAndFine = nil
	duplicateAgent := validResult()
	duplicateAgent.Steps = append(duplicateAgent.Steps, passStep())
	duplicateRun := validResult()
	second := passStep()
	second.Agent = "second"
	duplicateRun.Steps = append(duplicateRun.Steps, second)
	negativeLine := validResult()
	negativeLine.Steps[0].Findings = []Finding{{Line: -1}}
	longReview := validResult()
	longReview.Steps[0].Review = strings.Repeat("x", MaxReviewRunes+1)
	longNotSure := validResult()
	longNotSure.Steps[0].NotSure = []string{strings.Repeat("x", MaxNotSureEntry+1)}
	wrongResult := validResult()
	wrongResult.Steps[0].Result = "maybe"
	wrongRubric := validResult()
	wrongRubric.Rubric = "v2"

	tests := []struct {
		name   string
		result Result
		want   string
	}{
		{"empty steps", Result{Rubric: RubricVersion}, "at least one step"},
		{"too many steps", tooManySteps, "at most"},
		{"wrong rubric", wrongRubric, "rubric"},
		{"wrong result", wrongResult, "result must be"},
		{"duplicate agent", duplicateAgent, "repeats agent"},
		{"duplicate run", duplicateRun, "repeats run_id"},
		{"too many findings", tooManyFindings, "findings exceeds"},
		{"long message", longMessage, "message exceeds"},
		{"negative line", negativeLine, "line must be"},
		{"empty checked list", emptyChecked, "checked_and_fine must list"},
		{"blank checked entry", blankChecked, "must not be empty"},
		{"long review", longReview, "review exceeds"},
		{"long not_sure", longNotSure, "not_sure[0] exceeds"},
		{"blank agent", Result{Rubric: RubricVersion, Steps: []Step{{RunID: "r", Result: ResultPass, CheckedAndFine: []string{"x"}}}}, "agent is required"},
		{"blank run", Result{Rubric: RubricVersion, Steps: []Step{{Agent: "a", Result: ResultPass, CheckedAndFine: []string{"x"}}}}, "run_id is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.result.Validate()
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error = %v, want ErrInvalid containing %q", err, tc.want)
			}
		})
	}
}

func TestNormalizeAndValidateRecord(t *testing.T) {
	record := validRecord()
	status, err := NormalizeAndValidate(&record)
	if status != ResultPass || err != nil {
		t.Fatalf("NormalizeAndValidate() = %q, %v, want pass", status, err)
	}
	if record.ID == "" || record.Status != ResultPass {
		t.Fatalf("record = %+v, want derived id and status", record)
	}
	if record.Repository != "owner/repo" || record.HeadSHA != "abcdef" {
		t.Fatalf("record repository/head = %q/%q, want lower-case", record.Repository, record.HeadSHA)
	}
	wantID := ResultID("ws", "security-review", "version-1", TriggerColumn, "Review/1", "ws/project/item")
	if record.ID != wantID {
		t.Fatalf("id = %q, want %q", record.ID, wantID)
	}

	badStatus := validRecord()
	badStatus.Status = ResultFail
	if _, err := NormalizeAndValidate(&badStatus); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong status error = %v, want ErrInvalid", err)
	}
	badID := validRecord()
	badID.ID = "spec-other"
	if _, err := NormalizeAndValidate(&badID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong id error = %v, want ErrInvalid", err)
	}
	badTrigger := validRecord()
	badTrigger.Trigger = "webhook"
	if _, err := NormalizeAndValidate(&badTrigger); !errors.Is(err, ErrInvalid) {
		t.Fatalf("trigger error = %v, want ErrInvalid", err)
	}
	missingHead := validRecord()
	missingHead.HeadSHA = ""
	if _, err := NormalizeAndValidate(&missingHead); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing head error = %v, want ErrInvalid", err)
	}
	headWithoutPR := validRecord()
	headWithoutPR.PullRequestNumber = 0
	if _, err := NormalizeAndValidate(&headWithoutPR); err != nil {
		t.Fatalf("head without PR error = %v, want allowed commit-target result", err)
	}
	cardOnly := validRecord()
	cardOnly.Repository, cardOnly.HeadSHA, cardOnly.PullRequestNumber = "", "", 0
	if _, err := NormalizeAndValidate(&cardOnly); err != nil {
		t.Fatalf("card-only record error = %v, want allowed", err)
	}
	missingKey := validRecord()
	missingKey.TriggerKey = ""
	if _, err := NormalizeAndValidate(&missingKey); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing trigger key error = %v, want ErrInvalid", err)
	}
}

func TestMemoryStorePutGetListsAndIdempotency(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	first := validRecord()
	first.CreatedAt = time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	put, err := store.Put(ctx, first)
	if err != nil {
		t.Fatalf("Put() unexpected error: %v", err)
	}
	if put.Duplicate || put.Record.ID == "" || put.Record.Status != ResultPass {
		t.Fatalf("Put() = %+v", put)
	}

	same := validRecord()
	same.CreatedAt = first.CreatedAt.Add(time.Hour)
	duplicate, err := store.Put(ctx, same)
	if err != nil {
		t.Fatalf("Put(duplicate) unexpected error: %v", err)
	}
	if !duplicate.Duplicate || !duplicate.Record.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("duplicate = %+v, want duplicate keeping the original timestamp", duplicate)
	}

	conflict := validRecord()
	conflict.Result.Steps[0].Review = "different review"
	if _, err := store.Put(ctx, conflict); !errors.Is(err, ErrConflict) {
		t.Fatalf("Put(conflict) error = %v, want ErrConflict", err)
	}
	got, err := store.Get(ctx, put.Record.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.Repository != "owner/repo" || len(got.Result.Steps) != 1 {
		t.Fatalf("Get() = %+v", got)
	}
	if _, err := store.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) error = %v, want ErrNotFound", err)
	}

	second := validRecord()
	second.Workflow = "qa-review"
	second.TriggerKey = "Review/2"
	second.Result.Steps[0].RunID = "run-2"
	second.CreatedAt = first.CreatedAt.Add(time.Minute)
	if _, err := store.Put(ctx, second); err != nil {
		t.Fatalf("Put(second): %v", err)
	}
	byCard, err := store.ListForCard(ctx, "ws/project/item", 10)
	if err != nil || len(byCard) != 2 || byCard[0].Workflow != "qa-review" || byCard[1].Workflow != "security-review" {
		t.Fatalf("ListForCard() = %+v err=%v, want newest first", byCard, err)
	}
	limited, err := store.ListForCard(ctx, "ws/project/item", 1)
	if err != nil || len(limited) != 1 || limited[0].Workflow != "qa-review" {
		t.Fatalf("ListForCard(limit) = %+v err=%v", limited, err)
	}
	byHead, err := store.ListForHead(ctx, "OWNER/REPO", 7, "ABCDEF")
	if err != nil || len(byHead) != 2 || byHead[0].Workflow != "qa-review" || byHead[1].Workflow != "security-review" {
		t.Fatalf("ListForHead() = %+v err=%v, want workflow order", byHead, err)
	}
	recent, err := store.ListRecent(ctx, first.CreatedAt, 10)
	if err != nil || len(recent) != 2 || recent[0].Workflow != "qa-review" || recent[1].Workflow != "security-review" {
		t.Fatalf("ListRecent() = %+v err=%v, want newest first", recent, err)
	}
	recent, err = store.ListRecent(ctx, first.CreatedAt.Add(2*time.Minute), 10)
	if err != nil || len(recent) != 0 {
		t.Fatalf("ListRecent(future) = %+v err=%v, want none", recent, err)
	}
	if _, err := store.ListForCard(ctx, "", 10); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ListForCard(empty) error = %v, want ErrInvalid", err)
	}
	if _, err := store.ListForHead(ctx, "owner/repo", 0, "abcdef"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ListForHead(bad) error = %v, want ErrInvalid", err)
	}
	otherCard := validRecord()
	otherCard.CardKey = "ws/project/other"
	otherCard.CreatedAt = first.CreatedAt
	otherPut, err := store.Put(ctx, otherCard)
	if err != nil || otherPut.Record.ID == put.Record.ID {
		t.Fatalf("Put(otherCard) = %+v err=%v, want a distinct result per card", otherPut, err)
	}
}
