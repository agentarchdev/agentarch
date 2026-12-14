package lessonturn

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/lessonpublish"
	"github.com/agentarchdev/agentarch/internal/rejection"
)

func TestLessonRetireWorkflowBeforePublishRecordsNoCandidate(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.store.putSignal(testDismissedSignal(signal, testNow.Add(-time.Minute)))

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusNoCandidate || result.ReviewID != testReviewID ||
		strings.TrimSpace(result.Message) == "" || !result.At.Equal(testNow) {
		t.Fatalf("result = %+v, want no_candidate with review id and clock", result)
	}
	calls := f.publisher.retireCalls()
	if len(calls) != 1 {
		t.Fatalf("retire calls = %d, want one publisher check before publish", len(calls))
	}
	if calls[0].RejectionID != signal.RejectionID || calls[0].PRNumber != 0 || calls[0].PRURL != "" {
		t.Fatalf("retire input = %+v, want rejection id and no prior PR", calls[0])
	}
	record, ok := f.retires.record(signal.RejectionID)
	if !ok {
		t.Fatal("no retire record was written")
	}
	if record.Status != rejection.RetireStatusNoCandidate || record.ReviewID != testReviewID ||
		record.PRURL != "" || record.Message == "" || !record.At.Equal(testNow) {
		t.Fatalf("retire record = %+v, want no_candidate before publish", record)
	}

	replay, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow(replay) error: %v", err)
	}
	if replay.Status != rejection.RetireStatusNoCandidate || replay.Message != result.Message {
		t.Fatalf("replay = %+v, want original result %+v", replay, result)
	}
	if got := len(f.publisher.retireCalls()); got != 1 {
		t.Fatalf("retire calls after stored-record replay = %d, want 1 (create-only record returned without publisher)", got)
	}
	if f.retires.count() != 1 {
		t.Fatalf("retire records after replay = %d, want 1", f.retires.count())
	}
}

func TestRetireWaitBoundCoversWorstCaseLessonWorkflow(t *testing.T) {
	if retireWaitTimeout < turnActivityStartToClose+publishActivityStartToClose+time.Minute {
		t.Fatalf("retireWaitTimeout = %v, want at least 3m turn + 4m publish + margin", retireWaitTimeout)
	}
	if retireActivityStartToClose <= retireWaitTimeout {
		t.Fatalf("retireActivityStartToClose = %v, want above wait bound %v", retireActivityStartToClose, retireWaitTimeout)
	}
	if retireActivityScheduleToClose <= retireActivityStartToClose {
		t.Fatalf("retireActivityScheduleToClose = %v, want above activity timeout %v",
			retireActivityScheduleToClose, retireActivityStartToClose)
	}
}

func TestLessonRetireWorkflowSlowTurnAndPublishWithinBoundClosesLateDraft(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.store.putSignal(testDismissedSignal(signal, testNow.Add(-time.Minute)))
	f.acts.RetireWaitTimeout = retireWaitTimeout
	f.acts.RetirePollInterval = retirePollInterval
	f.lessonState.running = true
	prURL := "https://github.com/agentarchdev/agentarch-config/pull/9"
	var sleeps atomic.Int64
	f.acts.Sleep = func(context.Context, time.Duration) error {
		if sleeps.Add(1) == 55 {
			if _, err := f.publishes.RecordPublishOutcome(context.Background(), rejection.PublishOutcome{
				RejectionID: signal.RejectionID,
				Status:      rejection.PublishStatusPublished,
				Mode:        rejection.PublishModeCreated,
				LessonID:    "L-0123456789ABCDEF",
				Path:        testWorkspace + "/lessons/L-0123456789ABCDEF.yaml",
				PRURL:       prURL,
				PRNumber:    9,
				Branch:      "agentarch/lesson-" + signal.RejectionID,
				Message:     "published lesson in draft pull request #9",
				At:          testNow,
			}); err != nil {
				t.Errorf("seed publish outcome: %v", err)
			}
		}
		return nil
	}
	f.publisher.retireResult = lessonpublish.RetireResult{
		Status:  lessonpublish.RetireStatusRetired,
		PRURL:   prURL,
		Message: lessonpublish.WithdrawnMessage,
	}

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusRetired || result.PRURL != prURL ||
		result.Message != lessonpublish.WithdrawnMessage {
		t.Fatalf("result = %+v, want retired after slow turn+publish within bound", result)
	}
	if sleeps.Load() < 55 || f.lessonState.callCount() < 55 {
		t.Fatalf("waited sleeps=%d stateCalls=%d, want at least 55 polls before outcome",
			sleeps.Load(), f.lessonState.callCount())
	}
	calls := f.publisher.retireCalls()
	if len(calls) != 1 || calls[0].PRNumber != 9 || calls[0].PRURL != prURL {
		t.Fatalf("retire calls = %+v, want close for PR #9 after slow publish", calls)
	}
}

func TestLessonRetireWorkflowWaitsForPublishOutcomeBeforeClosing(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.store.putSignal(testDismissedSignal(signal, testNow.Add(-time.Minute)))
	f.lessonState.running = true
	prURL := "https://github.com/agentarchdev/agentarch-config/pull/9"
	var once sync.Once
	f.acts.Sleep = func(context.Context, time.Duration) error {
		once.Do(func() {
			if _, err := f.publishes.RecordPublishOutcome(context.Background(), rejection.PublishOutcome{
				RejectionID: signal.RejectionID,
				Status:      rejection.PublishStatusPublished,
				Mode:        rejection.PublishModeCreated,
				LessonID:    "L-0123456789ABCDEF",
				Path:        testWorkspace + "/lessons/L-0123456789ABCDEF.yaml",
				PRURL:       prURL,
				PRNumber:    9,
				Branch:      "agentarch/lesson-" + signal.RejectionID,
				Message:     "published lesson in draft pull request #9",
				At:          testNow,
			}); err != nil {
				t.Errorf("seed publish outcome: %v", err)
			}
		})
		return nil
	}
	f.publisher.retireResult = lessonpublish.RetireResult{
		Status:  lessonpublish.RetireStatusRetired,
		PRURL:   prURL,
		Message: lessonpublish.WithdrawnMessage,
	}

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusRetired || result.PRURL != prURL {
		t.Fatalf("result = %+v, want retired once the publish outcome appeared", result)
	}
	if f.lessonState.callCount() == 0 {
		t.Fatal("retirement did not wait for the running lesson workflow")
	}
	calls := f.publisher.retireCalls()
	if len(calls) != 1 || calls[0].PRNumber != 9 || calls[0].PRURL != prURL {
		t.Fatalf("retire calls = %+v, want close for PR #9 from the appeared outcome", calls)
	}
}

func TestLessonRetireWorkflowStillRunningAfterBoundRecordsFailedNotNoCandidate(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.store.putSignal(testDismissedSignal(signal, testNow.Add(-time.Minute)))
	f.lessonState.running = true

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusFailed ||
		!strings.Contains(result.Message, "still running") ||
		!strings.Contains(result.Message, "operator must check the publish outcome") {
		t.Fatalf("result = %+v, want failed with actionable operator message while lesson workflow runs", result)
	}
	if f.lessonState.callCount() == 0 {
		t.Fatal("retirement did not poll the running lesson workflow")
	}
	if calls := f.publisher.retireCalls(); len(calls) != 0 {
		t.Fatalf("retire calls = %+v, want none while lesson workflow still running", calls)
	}
	record, ok := f.retires.record(signal.RejectionID)
	if !ok || record.Status != rejection.RetireStatusFailed ||
		record.Status == rejection.RetireStatusNoCandidate {
		t.Fatalf("retire record = %+v, want failed and never no_candidate", record)
	}
}

func TestLessonRetireWorkflowAfterPublishClosesDraftAndRecordsRetired(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.store.putSignal(testDismissedSignal(signal, testNow.Add(-time.Minute)))
	if _, err := f.outcomes.RecordOutcome(context.Background(), rejection.Outcome{
		RejectionID: signal.RejectionID, Status: rejection.OutcomeCandidate,
		Model: DefaultModel, KeyAlias: "lesson-" + signal.RejectionID,
		At: testNow.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("seed turn outcome: %v", err)
	}
	publishOutcome := rejection.PublishOutcome{
		RejectionID: signal.RejectionID,
		Status:      rejection.PublishStatusPublished,
		Mode:        rejection.PublishModeCreated,
		LessonID:    "L-0123456789ABCDEF",
		Path:        testWorkspace + "/lessons/L-0123456789ABCDEF.yaml",
		PRURL:       "https://github.com/agentarchdev/agentarch-config/pull/9",
		PRNumber:    9,
		Branch:      "agentarch/lesson-" + signal.RejectionID,
		Message:     "published lesson in draft pull request #9",
		At:          testNow.Add(-4 * time.Minute),
	}
	if _, err := f.publishes.RecordPublishOutcome(context.Background(), publishOutcome); err != nil {
		t.Fatalf("seed publish outcome: %v", err)
	}
	f.publisher.retireResult = lessonpublish.RetireResult{
		Status:  lessonpublish.RetireStatusRetired,
		PRURL:   publishOutcome.PRURL,
		Message: lessonpublish.WithdrawnMessage,
	}

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusRetired ||
		result.PRURL != publishOutcome.PRURL ||
		result.Message != "Review dismissed; lesson candidate withdrawn." ||
		result.ReviewID != testReviewID || !result.At.Equal(testNow) {
		t.Fatalf("result = %+v, want retired with exact withdrawal message and PR URL", result)
	}
	calls := f.publisher.retireCalls()
	if len(calls) != 1 {
		t.Fatalf("retire calls = %d, want 1", len(calls))
	}
	if calls[0].RejectionID != signal.RejectionID ||
		calls[0].PRNumber != publishOutcome.PRNumber ||
		calls[0].PRURL != publishOutcome.PRURL {
		t.Fatalf("retire input = %+v, want prior publish PR number and URL", calls[0])
	}
	record, ok := f.retires.record(signal.RejectionID)
	if !ok || record.Status != rejection.RetireStatusRetired ||
		record.ReviewID != testReviewID || record.PRURL != publishOutcome.PRURL ||
		record.Message != "Review dismissed; lesson candidate withdrawn." ||
		!record.At.Equal(testNow) {
		t.Fatalf("retire record = %+v, want retired with exact message", record)
	}

	replay, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow(replay) error: %v", err)
	}
	if replay.Status != rejection.RetireStatusRetired || replay.PRURL != result.PRURL {
		t.Fatalf("replay = %+v, want retired result %+v", replay, result)
	}
	if got := len(f.publisher.retireCalls()); got != 1 {
		t.Fatalf("retire calls after replay = %d, want 1", got)
	}
}

func TestLessonRetireWorkflowReadsExplicitDismissalActionNotLatestSignal(t *testing.T) {
	signal := testReviewSignal() // submitted, ReceivedAt 15:30
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	// The dismissal arrived first; the submitted signal is the latest signal
	// stored for the shared rejection id.
	f.store.putSignal(testDismissedSignal(signal, signal.ReceivedAt.Add(-10*time.Minute)))
	latest, err := f.store.GetSignal(context.Background(), signal.RejectionID)
	if err != nil {
		t.Fatalf("GetSignal() error: %v", err)
	}
	if latest.Action() != rejection.SignalActionSubmitted {
		t.Fatalf("latest action = %q, want submitted to exercise explicit dismissal lookup", latest.Action())
	}
	f.publisher.retireResult = lessonpublish.RetireResult{
		Status:  lessonpublish.RetireStatusRetired,
		PRURL:   "https://github.com/agentarchdev/agentarch-config/pull/9",
		Message: lessonpublish.WithdrawnMessage,
	}

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusRetired {
		t.Fatalf("result = %+v, want retired from the explicit dismissal action", result)
	}
	if calls := f.publisher.retireCalls(); len(calls) != 1 {
		t.Fatalf("retire calls = %d, want 1", len(calls))
	}
}

func TestLessonRetireWorkflowWithoutDismissalSignalDoesNotCloseOrRetire(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.publisher.retireResult = lessonpublish.RetireResult{
		Status:  lessonpublish.RetireStatusRetired,
		PRURL:   "https://github.com/agentarchdev/agentarch-config/pull/9",
		Message: lessonpublish.WithdrawnMessage,
	}

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusNoCandidate ||
		!strings.Contains(result.Message, "dismissal is not recorded") {
		t.Fatalf("result = %+v, want no_candidate without a dismissal signal", result)
	}
	if calls := f.publisher.retireCalls(); len(calls) != 0 {
		t.Fatalf("retire calls = %d, want none without a recorded dismissal", len(calls))
	}
}

func TestLessonRetireWorkflowRecordsFailedRetire(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.store.putSignal(testDismissedSignal(signal, testNow.Add(-time.Minute)))
	f.publisher.retireResult = lessonpublish.RetireResult{
		Status:  lessonpublish.RetireStatusFailed,
		PRURL:   "https://github.com/agentarchdev/agentarch-config/pull/9",
		Message: "lesson candidate for " + signal.RejectionID + " was not retired: github unavailable",
	}

	result, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow() error: %v", err)
	}
	if result.Status != rejection.RetireStatusFailed ||
		!strings.Contains(result.Message, "github unavailable") ||
		result.PRURL == "" || result.ReviewID != testReviewID {
		t.Fatalf("result = %+v, want failed retire with message and PR URL", result)
	}
	record, ok := f.retires.record(signal.RejectionID)
	if !ok || record.Status != rejection.RetireStatusFailed ||
		!strings.Contains(record.Message, "github unavailable") {
		t.Fatalf("retire record = %+v, want failed", record)
	}

	replay, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow(stored failed) error: %v", err)
	}
	if replay.Status != rejection.RetireStatusFailed || replay.Message != result.Message {
		t.Fatalf("stored failed replay = %+v, want original failed result %+v", replay, result)
	}
	if got := len(f.publisher.retireCalls()); got != 1 {
		t.Fatalf("retire calls after stored failed replay = %d, want 1", got)
	}

	f.publisher.retireResult = lessonpublish.RetireResult{}
	f.retires.mu.Lock()
	f.retires.records = map[string]rejection.RetireRecord{}
	f.retires.list = nil
	f.retires.mu.Unlock()
	f.publisher.retireErr = errors.New("github down")
	f.publisher.retireInputs = nil
	retryResult, err := executeLessonRetireWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonRetireWorkflow(error) error: %v", err)
	}
	if retryResult.Status != rejection.RetireStatusFailed ||
		!strings.Contains(retryResult.Message, "github down") {
		t.Fatalf("retry result = %+v, want failed outcome from publisher error", retryResult)
	}
}

func TestLessonRetireWorkflowNameMatchesTheStarterType(t *testing.T) {
	if LessonRetireWorkflowName != "LessonRetireWorkflow" {
		t.Fatalf("LessonRetireWorkflowName = %q, want LessonRetireWorkflow", LessonRetireWorkflowName)
	}
}

func TestLessonRetireWorkflowRequiresARejectionID(t *testing.T) {
	f := newWorkflowFixture(t, testReviewSignal(), testMeta(testConfigVer), nil)
	if _, err := executeLessonRetireWorkflow(t, f, " "); err == nil {
		t.Fatal("LessonRetireWorkflow() accepted an empty rejection id")
	}
}
