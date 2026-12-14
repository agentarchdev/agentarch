package lessonturn

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
)

type workflowFixture struct {
	store       *memRejections
	outcomes    *memOutcomes
	publishes   *memPublishOutcomes
	retires     *memRetires
	publisher   *fakePublisher
	lessonState *fakeLessonWorkflowState
	meta        *fakeRunMeta
	fac         *fakeFactory
	pr          *fakePR
	cards       *fakeCards
	board       *fakeBoard
	acts        *Activities
	turn        *Turn
	keys        *fakeLessonKeys
	capture     *lessonCapture
	signal      rejection.Signal
	card        runmeta.CardRef
}

func newWorkflowFixture(t *testing.T, signal rejection.Signal, meta runmeta.Record, snap *factory.Snapshot) *workflowFixture {
	t.Helper()
	store := newMemRejections()
	store.putSignal(signal)
	metaStore := newFakeRunMeta(meta)
	factoryStore := newFakeFactory()
	if snap != nil {
		factoryStore.snapshots[snap.Workspace+"@"+snap.Version] = *snap
	}
	pr := newFakePR()
	cards := &fakeCards{}
	card := meta.Card()
	ref := board.ItemRef{Board: card.Project, Item: card.Item}
	boardAdapter := newFakeBoard()
	if card.Project != "" && card.Item != "" {
		boardAdapter.items[ref] = board.Item{Ref: ref, Column: "review"}
	}
	outcomes := newMemOutcomes()
	publishes := newMemPublishOutcomes()
	retires := newMemRetires()
	publisher := newFakePublisher()
	lessonState := &fakeLessonWorkflowState{}
	acts := &Activities{
		Rejections:            store,
		Outcomes:              outcomes,
		RunMeta:               metaStore,
		Factory:               factoryStore,
		PRRead:                pr,
		Boards:                boardResolverFor(boardAdapter, nil),
		Cards:                 cardResolverFor(cards, nil),
		BoardLogins:           []string{"agentarch-board"},
		Publisher:             publisher,
		PublishOutcomes:       publishes,
		RetireOutcomes:        retires,
		LessonWorkflowRunning: lessonState.Running,
		RetireWaitTimeout:     100 * time.Millisecond,
		RetirePollInterval:    10 * time.Millisecond,
		Sleep:                 func(context.Context, time.Duration) error { return nil },
		Now:                   func() time.Time { return testNow },
	}
	keys := &fakeLessonKeys{spend: 0.0123}
	turn, capture := newTurnForTest(t, validNoopAnswer, keys, func() time.Time { return testNow })
	return &workflowFixture{
		store: store, outcomes: outcomes, publishes: publishes, retires: retires,
		publisher: publisher, lessonState: lessonState, meta: metaStore, fac: factoryStore, pr: pr,
		cards: cards, board: boardAdapter, acts: acts, turn: turn, keys: keys,
		capture: capture, signal: signal, card: card,
	}
}

func executeLessonWorkflow(t *testing.T, f *workflowFixture, rejectionID string) (LessonWorkflowResult, error) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(LessonWorkflow)
	env.RegisterActivity(f.acts)
	if f.turn != nil {
		env.RegisterActivity(f.turn)
	}
	env.ExecuteWorkflow(LessonWorkflow, LessonWorkflowInput{RejectionID: rejectionID})
	workflowErr := env.GetWorkflowError()
	var result LessonWorkflowResult
	resultErr := env.GetWorkflowResult(&result)
	if resultErr != nil {
		return LessonWorkflowResult{}, resultErr
	}
	return result, workflowErr
}

func TestLessonWorkflowNameMatchesTheStarterType(t *testing.T) {
	if LessonWorkflowName != "LessonWorkflow" {
		t.Fatalf("LessonWorkflowName = %q, want LessonWorkflow", LessonWorkflowName)
	}
}

func TestLessonWorkflowRecordsRejectionWithEvidenceDigest(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.cards.card = board.Card{
		Title: "Implement evidence bundle",
		Body:  "A card body that is untrusted.",
		URL:   "https://github.com/agentarchdev/agentarch/issues/42",
	}

	result, err := executeLessonWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonWorkflow() error: %v", err)
	}
	if result.RejectionID != signal.RejectionID || result.Status != rejection.OutcomeNoop {
		t.Fatalf("result = %+v, want noop for %s", result, signal.RejectionID)
	}
	if !strings.HasPrefix(result.EvidenceDigest, "sha256:") {
		t.Fatalf("evidence digest = %q, want sha256:", result.EvidenceDigest)
	}
	record, ok := f.store.record(signal.RejectionID)
	if !ok {
		t.Fatalf("no rejection record was written for %s", signal.RejectionID)
	}
	if record.Status != rejection.StatusRecorded || !record.ReasonPresent ||
		record.Reason != testReview().Body || record.EvidenceDigest != result.EvidenceDigest {
		t.Fatalf("record = %+v, want recorded reason with digest %q", record, result.EvidenceDigest)
	}
	if record.Card != f.cards.card.URL {
		t.Fatalf("record card = %q, want resolved URL %q", record.Card, f.cards.card.URL)
	}
	if err := record.Validate(); err != nil {
		t.Fatalf("record.Validate() = %v", err)
	}
	if got := f.board.commentsFor(board.ItemRef{Board: "7", Item: "PVTI_1"}); len(got) != 0 {
		t.Fatalf("recorded rejection posted a reasonless comment: %v", got)
	}
	if !f.pr.called("DiffSummary") {
		t.Fatal("recorded rejection never assembled the diff evidence")
	}
	outcome, ok := f.outcomes.outcome(signal.RejectionID)
	if !ok || outcome.Status != rejection.OutcomeNoop || outcome.EvidenceDigest != result.EvidenceDigest {
		t.Fatalf("outcome = %+v, want recorded noop with digest %q", outcome, result.EvidenceDigest)
	}

	// Replaying the workflow leaves the create-only record and outcome
	// untouched, produces the same digest and does not call the model again.
	replay, err := executeLessonWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonWorkflow(replay) error: %v", err)
	}
	if replay.EvidenceDigest != result.EvidenceDigest || replay.Status != result.Status {
		t.Fatalf("replay = %+v, want digest %q status %q", replay, result.EvidenceDigest, result.Status)
	}
	if records := f.store.recordsSnapshot(); len(records) != 1 {
		t.Fatalf("records after replay = %d, want 1", len(records))
	}
	if f.outcomes.count() != 1 {
		t.Fatalf("outcomes after replay = %d, want 1", f.outcomes.count())
	}
	if got := f.capture.snapshot().calls; got != 1 {
		t.Fatalf("model calls after replay = %d, want 1", got)
	}
}

func TestLessonWorkflowReasonlessPostsExactlyOneCommentOnReplay(t *testing.T) {
	signal := testReviewSignal()
	meta := testMeta(testConfigVer)
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, meta, &snap)
	review := testReview()
	review.Body = ""
	f.pr.reviews = []prread.Review{review}

	result, err := executeLessonWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonWorkflow() error: %v", err)
	}
	if result.Status != rejection.StatusReasonless || result.CommentOutcome != NotifyPosted {
		t.Fatalf("result = %+v, want reasonless with posted comment", result)
	}
	record, ok := f.store.record(signal.RejectionID)
	if !ok {
		t.Fatal("reasonless rejection record was not written")
	}
	if record.Status != rejection.StatusReasonless || record.ReasonPresent || record.Reason != "" ||
		record.EvidenceDigest != "" {
		t.Fatalf("record = %+v, want reasonless without reason or digest", record)
	}
	ref := board.ItemRef{Board: meta.CardProject, Item: meta.CardItem}
	comments := f.board.commentsFor(ref)
	if len(comments) != 1 {
		t.Fatalf("comments = %v, want exactly one", comments)
	}
	if comments[0] != ReasonlessBody(signal.RejectionID) {
		t.Fatalf("comment = %q, want exact reasonless body", comments[0])
	}
	if f.pr.called("DiffSummary") {
		t.Fatal("reasonless rejection assembled diff evidence")
	}

	replay, err := executeLessonWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonWorkflow(replay) error: %v", err)
	}
	if replay.Status != rejection.StatusReasonless {
		t.Fatalf("replay status = %q, want reasonless", replay.Status)
	}
	if comments := f.board.commentsFor(ref); len(comments) != 1 {
		t.Fatalf("comments after replay = %d, want exactly one", len(comments))
	}
	if records := f.store.recordsSnapshot(); len(records) != 1 {
		t.Fatalf("records after replay = %d, want 1", len(records))
	}
}

func TestLessonWorkflowTerminalResolveStatusesWriteRecordsWithoutComment(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) (*workflowFixture, rejection.Signal)
		want  string
	}{
		{
			name: "stale",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				signal.Disposition = rejection.DispositionStale
				snap := testSnapshot(testConfigVer)
				return newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap), signal
			},
			want: rejection.StatusStale,
		},
		{
			name: "dismissed",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				signal.Disposition = rejection.DispositionReviewDismissed
				snap := testSnapshot(testConfigVer)
				return newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap), signal
			},
			want: rejection.StatusDismissed,
		},
		{
			name: "role_unresolved",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.Role = ""
				meta.Agent = "unknown-agent"
				snap := testSnapshot(testConfigVer)
				return newWorkflowFixture(t, signal, meta, &snap), signal
			},
			want: rejection.StatusRoleUnresolved,
		},
		{
			name: "reason_unavailable",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				snap := testSnapshot(testConfigVer)
				f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
				f.pr.pullErr = &prread.APIError{StatusCode: 403, Path: "/repos/owner/repo/pulls/1"}
				return f, signal
			},
			want: rejection.StatusReasonUnavailable,
		},
		{
			name: "pinned_config_missing during role resolution",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.Role = ""
				return newWorkflowFixture(t, signal, meta, nil), signal
			},
			want: rejection.StatusPinnedConfigMissing,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f, signal := tt.setup(t)
			result, err := executeLessonWorkflow(t, f, signal.RejectionID)
			if err != nil {
				t.Fatalf("LessonWorkflow() error: %v", err)
			}
			if result.Status != tt.want {
				t.Fatalf("result status = %q, want %q", result.Status, tt.want)
			}
			record, ok := f.store.record(signal.RejectionID)
			if !ok {
				t.Fatalf("terminal rejection %s wrote no record", tt.want)
			}
			if record.Status != tt.want || record.EvidenceDigest != "" {
				t.Fatalf("record = %+v, want status %q without digest", record, tt.want)
			}
			if record.ReasonPresent || record.Reason != "" {
				t.Fatalf("terminal record carries a reason: %+v", record)
			}
			if len(f.board.commentsFor(board.ItemRef{Board: "7", Item: "PVTI_1"})) != 0 {
				t.Fatal("terminal non-reasonless rejection posted a comment")
			}
		})
	}
}

func TestLessonWorkflowPinnedConfigMissingStopsBeforeEvidenceTurn(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.fac.snapshots = map[string]factory.Snapshot{}

	result, err := executeLessonWorkflow(t, f, signal.RejectionID)
	if err != nil {
		t.Fatalf("LessonWorkflow() error: %v", err)
	}
	if result.Status != rejection.StatusPinnedConfigMissing {
		t.Fatalf("result status = %q, want pinned_config_missing", result.Status)
	}
	record, ok := f.store.record(signal.RejectionID)
	if !ok {
		t.Fatal("pinned_config_missing did not write a rejection record")
	}
	if record.Status != rejection.StatusPinnedConfigMissing || record.EvidenceDigest != "" {
		t.Fatalf("record = %+v, want pinned_config_missing without digest", record)
	}
	if f.pr.called("DiffSummary") {
		t.Fatal("pinned_config_missing continued to diff evidence")
	}
	if comments := f.board.commentsFor(board.ItemRef{Board: "7", Item: "PVTI_1"}); len(comments) != 0 {
		t.Fatalf("pinned_config_missing posted comments: %v", comments)
	}
}

func TestLessonWorkflowActivityRetriesAreBounded(t *testing.T) {
	signal := testReviewSignal()
	snap := testSnapshot(testConfigVer)
	f := newWorkflowFixture(t, signal, testMeta(testConfigVer), &snap)
	f.store.signalErr = errors.New("apiserver down")
	if _, err := executeLessonWorkflow(t, f, signal.RejectionID); err == nil {
		t.Fatal("LessonWorkflow() succeeded despite an unreadable signal")
	}
	f.store.mu.Lock()
	attempts := f.store.getSignalCalls
	f.store.mu.Unlock()
	if attempts != maxActivityAttempts {
		t.Fatalf("ResolveRejection attempts = %d, want bounded %d", attempts, maxActivityAttempts)
	}
	if len(f.store.recordsSnapshot()) != 0 {
		t.Fatal("failed resolve wrote a rejection record")
	}
}

func TestLessonWorkflowRequiresARejectionID(t *testing.T) {
	f := newWorkflowFixture(t, testReviewSignal(), testMeta(testConfigVer), nil)
	if _, err := executeLessonWorkflow(t, f, " "); err == nil {
		t.Fatal("LessonWorkflow() accepted an empty rejection id")
	}
}

func TestLessonWorkflowResolvesCardURLOnEveryRecordPath(t *testing.T) {
	cardURL := "https://github.com/agentarchdev/agentarch/issues/77"
	cases := []struct {
		name       string
		setup      func(t *testing.T) (*workflowFixture, rejection.Signal)
		want       string
		wantResult string
		commented  bool
	}{
		{
			name: "recorded",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				snap := testSnapshot(testConfigVer)
				return newWorkflowFixture(t, signal, meta, &snap), signal
			},
			want:       rejection.StatusRecorded,
			wantResult: rejection.OutcomeNoop,
		},
		{
			name: "reasonless",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				snap := testSnapshot(testConfigVer)
				f := newWorkflowFixture(t, signal, meta, &snap)
				review := testReview()
				review.Body = ""
				f.pr.reviews = []prread.Review{review}
				return f, signal
			},
			want:      rejection.StatusReasonless,
			commented: true,
		},
		{
			name: "stale",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				signal.Disposition = rejection.DispositionStale
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				snap := testSnapshot(testConfigVer)
				return newWorkflowFixture(t, signal, meta, &snap), signal
			},
			want: rejection.StatusStale,
		},
		{
			name: "dismissed",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				signal.Disposition = rejection.DispositionReviewDismissed
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				snap := testSnapshot(testConfigVer)
				return newWorkflowFixture(t, signal, meta, &snap), signal
			},
			want: rejection.StatusDismissed,
		},
		{
			name: "role_unresolved",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				meta.Role = ""
				meta.Agent = "unknown-agent"
				snap := testSnapshot(testConfigVer)
				return newWorkflowFixture(t, signal, meta, &snap), signal
			},
			want: rejection.StatusRoleUnresolved,
		},
		{
			name: "reason_unavailable",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				snap := testSnapshot(testConfigVer)
				f := newWorkflowFixture(t, signal, meta, &snap)
				f.pr.pullErr = &prread.APIError{StatusCode: 403, Path: "/repos/agentarchdev/agentarch/pulls/123"}
				return f, signal
			},
			want: rejection.StatusReasonUnavailable,
		},
		{
			name: "pinned_config_missing",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				meta.Role = ""
				return newWorkflowFixture(t, signal, meta, nil), signal
			},
			want: rejection.StatusPinnedConfigMissing,
		},
		{
			name: "evidence_unavailable",
			setup: func(t *testing.T) (*workflowFixture, rejection.Signal) {
				signal := testReviewSignal()
				meta := testMeta(testConfigVer)
				meta.CardURL = ""
				snap := testSnapshot(testConfigVer)
				snap.Agents = map[string]factory.SnapshotAgent{}
				return newWorkflowFixture(t, signal, meta, &snap), signal
			},
			want: rejection.StatusEvidenceUnavailable,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f, signal := tt.setup(t)
			f.cards.card = board.Card{Title: "Card", Body: "Card body", URL: cardURL}

			result, err := executeLessonWorkflow(t, f, signal.RejectionID)
			if err != nil {
				t.Fatalf("LessonWorkflow() error: %v", err)
			}
			wantResult := tt.wantResult
			if wantResult == "" {
				wantResult = tt.want
			}
			if result.Status != wantResult {
				t.Fatalf("result status = %q, want %q", result.Status, wantResult)
			}
			record, ok := f.store.record(signal.RejectionID)
			if !ok {
				t.Fatalf("no rejection record was written for %s", signal.RejectionID)
			}
			if record.Status != tt.want {
				t.Fatalf("record status = %q, want %q", record.Status, tt.want)
			}
			if record.Card != cardURL {
				t.Fatalf("record card = %q, want resolved URL %q", record.Card, cardURL)
			}
			if len(f.cards.refs) == 0 {
				t.Fatal("CardReader was never called for a rejection record with card refs")
			}
			if err := record.Validate(); err != nil {
				t.Fatalf("record.Validate() = %v", err)
			}
			comments := f.board.commentsFor(board.ItemRef{Board: "7", Item: "PVTI_1"})
			if tt.commented && len(comments) != 1 {
				t.Fatalf("reasonless comments = %d, want exactly one", len(comments))
			}
			if !tt.commented && len(comments) != 0 {
				t.Fatalf("non-reasonless terminal path posted comments: %v", comments)
			}
		})
	}
}

func TestLessonWorkflowCardReadFailureStillRecordsAndComments(t *testing.T) {
	t.Run("reasonless record and comment still happen", func(t *testing.T) {
		signal := testReviewSignal()
		meta := testMeta(testConfigVer)
		meta.CardURL = ""
		snap := testSnapshot(testConfigVer)
		f := newWorkflowFixture(t, signal, meta, &snap)
		f.cards.err = errors.New("card reader unavailable")
		review := testReview()
		review.Body = ""
		f.pr.reviews = []prread.Review{review}

		result, err := executeLessonWorkflow(t, f, signal.RejectionID)
		if err != nil {
			t.Fatalf("LessonWorkflow() error: %v", err)
		}
		if result.Status != rejection.StatusReasonless || result.CommentOutcome != NotifyPosted {
			t.Fatalf("result = %+v, want reasonless with posted comment", result)
		}
		record, ok := f.store.record(signal.RejectionID)
		if !ok {
			t.Fatal("reasonless rejection record was not written after a card read failure")
		}
		if record.Status != rejection.StatusReasonless || record.Card != "" {
			t.Fatalf("record = %+v, want reasonless with no fabricated card URL", record)
		}
		if err := record.Validate(); err != nil {
			t.Fatalf("record.Validate() = %v", err)
		}
		ref := board.ItemRef{Board: "7", Item: "PVTI_1"}
		if comments := f.board.commentsFor(ref); len(comments) != 1 {
			t.Fatalf("comments = %d, want exactly one reasonless comment", len(comments))
		}
	})

	t.Run("stale terminal record still written", func(t *testing.T) {
		signal := testReviewSignal()
		signal.Disposition = rejection.DispositionStale
		meta := testMeta(testConfigVer)
		meta.CardURL = ""
		snap := testSnapshot(testConfigVer)
		f := newWorkflowFixture(t, signal, meta, &snap)
		f.cards.err = errors.New("card reader unavailable")

		result, err := executeLessonWorkflow(t, f, signal.RejectionID)
		if err != nil {
			t.Fatalf("LessonWorkflow() error: %v", err)
		}
		if result.Status != rejection.StatusStale {
			t.Fatalf("result status = %q, want stale", result.Status)
		}
		record, ok := f.store.record(signal.RejectionID)
		if !ok {
			t.Fatal("stale rejection record was not written after a card read failure")
		}
		if record.Status != rejection.StatusStale || record.Card != "" {
			t.Fatalf("record = %+v, want stale with no fabricated card URL", record)
		}
	})
}
