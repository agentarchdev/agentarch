package lessonturn

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
)

const (
	testWorkspace  = "ws-1"
	testRunID      = "run-1"
	testRepository = "agentarchdev/agentarch"
	testReviewKey  = testRepository + "#review-456"
	testPullNumber = 123
	testReviewID   = int64(456)
	testPRHead     = "abcdef0123456789abcdef0123456789abcdef01"
	testConfigVer  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var testNow = time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)

func testSignalFor(source, providerKey string) rejection.Signal {
	disposition := rejection.DispositionReviewChangesRequested
	reviewID := testReviewID
	if source == rejection.SourcePullRequest {
		disposition = rejection.DispositionPRClosedUnmerged
		reviewID = 0
	}
	return rejection.Signal{
		RejectionID:      rejection.ID(source, providerKey),
		Source:           source,
		ProviderEventKey: providerKey,
		DeliveryID:       "delivery-1",
		Workspace:        testWorkspace,
		RunID:            testRunID,
		Repository:       testRepository,
		PullRequest:      testPullNumber,
		PullRequestURL:   "https://github.com/agentarchdev/agentarch/pull/123",
		ReviewID:         reviewID,
		Reviewer:         "alice",
		ReceivedAt:       time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC),
		Disposition:      disposition,
	}
}

func testReviewSignal() rejection.Signal {
	return testSignalFor(rejection.SourcePullRequestReview, testReviewKey)
}
func testCloseSignal() rejection.Signal {
	return testSignalFor(rejection.SourcePullRequest, testRepository+"#pr-123")
}

func testMeta(version string) runmeta.Record {
	return runmeta.Record{
		RunID:         testRunID,
		Workspace:     testWorkspace,
		Repository:    testRepository,
		Agent:         "coder",
		Model:         "run-model",
		Stage:         "development",
		Role:          "writer",
		ClaimID:       "claim-1",
		Attempt:       1,
		CardProvider:  "github",
		CardProject:   "7",
		CardItem:      "PVTI_1",
		CardURL:       "https://github.com/agentarchdev/agentarch/issues/1",
		ConfigVersion: version,
		BudgetUSD:     2.5,
		PlanSummary:   "Implement the bounded evidence bundle.",
		TaskTitles:    []string{"Add resolve", "Add evidence"},
		BriefDigest:   "sha256:brief",
		TurnReason:    "reviewer requested changes",
		CreatedAt:     time.Date(2026, 12, 13, 15, 1, 0, 0, time.UTC),
	}
}

func testReview() prread.Review {
	return prread.Review{
		ID:          testReviewID,
		State:       "CHANGES_REQUESTED",
		Body:        "The loader test only covers the happy path; add the unknown-key case.",
		HTMLURL:     "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456",
		CommitID:    testPRHead,
		SubmittedAt: "2026-12-13T15:20:00Z",
		User:        prread.User{Login: "alice", Type: "User"},
	}
}

func testPullRequest() prread.PullRequest {
	pr := prread.PullRequest{
		Number:   testPullNumber,
		Title:    "Add lesson evidence",
		Body:     "",
		State:    "open",
		HTMLURL:  "https://github.com/agentarchdev/agentarch/pull/123",
		Merged:   false,
		MergedAt: nil,
		User:     prread.User{Login: "agentarch-coder", Type: "User"},
	}
	pr.Head.SHA = testPRHead
	pr.Base.Repo.FullName = testRepository
	return pr
}

func testSnapshot(version string) factory.Snapshot {
	return factory.Snapshot{
		Workspace: testWorkspace,
		Name:      "snapshot-" + version,
		Version:   version,
		Settings: factory.Settings{
			Policy: &factory.Policy{
				BudgetUSD: &factory.BudgetPolicy{Default: floatPtr(2.5), Max: floatPtr(10)},
			},
		},
		Squad: &factory.Squad{
			Leader: "lead",
			Members: []factory.SquadMember{
				{Role: "writer", Agent: "coder"},
				{Role: "reviewer", Agent: "reviewer"},
			},
			Stages: []factory.SquadStage{
				{Column: "development", Action: factory.SquadActionAgent, Role: "writer"},
				{Column: "review", Action: factory.SquadActionHuman},
			},
		},
		Agents: map[string]factory.SnapshotAgent{
			"coder": {
				Name:         "coder",
				Model:        "pinned-model",
				Instructions: "Follow the workspace rules.",
			},
		},
	}
}

func floatPtr(v float64) *float64 { return &v }
func intPtr(v int) *int           { return &v }

func activeLessonForTest(id, text string, expires time.Time) lesson.Lesson {
	return lesson.Lesson{
		ID:        id,
		Workspace: testWorkspace,
		Role:      "writer",
		Trigger:   lesson.TriggerPRChangesRequested,
		Text:      text,
		ExpiresAt: expires,
		Digest:    "sha256:lesson-" + id,
	}
}

type memRejections struct {
	mu             sync.Mutex
	signals        map[string]rejection.Signal
	signalList     []rejection.Signal
	records        map[string]rejection.Record
	recordList     []rejection.Record
	signalErr      error
	recordErr      error
	getSignalCalls int
	onActionLookup func(eventKey, action string)
}

func newMemRejections() *memRejections {
	return &memRejections{
		signals: make(map[string]rejection.Signal),
		records: make(map[string]rejection.Record),
	}
}

func (m *memRejections) putSignal(signal rejection.Signal) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := signal.SignalKey()
	if _, exists := m.signals[key]; !exists {
		m.signalList = append(m.signalList, signal)
	}
	m.signals[key] = signal
}

func (m *memRejections) RecordSignal(_ context.Context, signal rejection.Signal) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.signalErr != nil {
		return false, m.signalErr
	}
	if err := signal.Validate(); err != nil {
		return false, err
	}
	key := signal.SignalKey()
	if existing, exists := m.signals[key]; exists {
		if existing.RejectionID != signal.RejectionID || existing.Disposition != signal.Disposition {
			return false, fmt.Errorf("rejection: signal %q conflicts", key)
		}
		return false, nil
	}
	m.signals[key] = signal
	m.signalList = append(m.signalList, signal)
	return true, nil
}

func (m *memRejections) GetSignal(_ context.Context, identifier string) (rejection.Signal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getSignalCalls++
	if m.signalErr != nil {
		return rejection.Signal{}, m.signalErr
	}
	for key, signal := range m.signals {
		if key == identifier || signal.ConfigMapName() == identifier {
			return signal, nil
		}
	}
	var best rejection.Signal
	found := false
	for key, signal := range m.signals {
		if signal.RejectionID != identifier && signal.EventKey() != identifier && key != identifier {
			continue
		}
		if !found || signal.ReceivedAt.After(best.ReceivedAt) ||
			(signal.ReceivedAt.Equal(best.ReceivedAt) && signal.SignalKey() > best.SignalKey()) {
			best = signal
			found = true
		}
	}
	if !found {
		return rejection.Signal{}, rejection.ErrNotFound
	}
	return best, nil
}

func (m *memRejections) GetSignalForAction(_ context.Context, eventKey, action string) (rejection.Signal, error) {
	m.mu.Lock()
	signal, ok := m.signals[rejection.SignalKey(eventKey, action)]
	hook := m.onActionLookup
	m.mu.Unlock()
	if hook != nil {
		hook(eventKey, action)
	}
	if !ok {
		return rejection.Signal{}, rejection.ErrNotFound
	}
	return signal, nil
}

func (m *memRejections) RecordRejection(_ context.Context, record rejection.Record) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recordErr != nil {
		return false, m.recordErr
	}
	if err := record.Validate(); err != nil {
		return false, err
	}
	if _, exists := m.records[record.ID]; exists {
		return false, nil
	}
	m.records[record.ID] = record
	m.recordList = append(m.recordList, record)
	return true, nil
}

func (m *memRejections) record(id string) (rejection.Record, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[id]
	return record, ok
}

func (m *memRejections) recordsSnapshot() []rejection.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]rejection.Record(nil), m.recordList...)
}

type fakeRunMeta struct {
	mu      sync.Mutex
	records map[string]runmeta.Record
	err     error
	calls   int
}

func newFakeRunMeta(records ...runmeta.Record) *fakeRunMeta {
	f := &fakeRunMeta{records: make(map[string]runmeta.Record)}
	for _, record := range records {
		f.records[record.RunID] = record
	}
	return f
}

func (f *fakeRunMeta) Get(_ context.Context, runID string) (runmeta.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return runmeta.Record{}, f.err
	}
	record, ok := f.records[runID]
	if !ok {
		return runmeta.Record{}, fmt.Errorf("%w: run %q", runmeta.ErrNotFound, runID)
	}
	return record, nil
}

type fakeFactory struct {
	mu        sync.Mutex
	snapshots map[string]factory.Snapshot
	err       error
	calls     []string
}

func newFakeFactory(snapshots ...factory.Snapshot) *fakeFactory {
	f := &fakeFactory{snapshots: make(map[string]factory.Snapshot)}
	for _, snapshot := range snapshots {
		f.snapshots[snapshot.Workspace+"@"+snapshot.Version] = snapshot
	}
	return f
}

func (f *fakeFactory) ByVersion(_ context.Context, workspace, version string) (factory.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, workspace+"@"+version)
	if f.err != nil {
		return factory.Snapshot{}, f.err
	}
	snapshot, ok := f.snapshots[workspace+"@"+version]
	if !ok {
		return factory.Snapshot{}, fmt.Errorf("%w: snapshot for %s at %s is missing",
			factory.ErrNotConfigured, workspace, version)
	}
	return snapshot, nil
}

func (f *fakeFactory) versions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type fakePR struct {
	pr                    prread.PullRequest
	reviews               []prread.Review
	reviewComments        map[int64][]prread.ReviewComment
	pullReviewComments    []prread.ReviewComment
	issueComments         map[int][]prread.IssueComment
	diff                  string
	diffDigest            string
	pullErr               error
	reviewsErr            error
	reviewCommentsErr     error
	pullReviewCommentsErr error
	issueCommentsErr      error
	diffErr               error
	calls                 []string
}

func newFakePR() *fakePR {
	return &fakePR{
		pr:             testPullRequest(),
		reviews:        []prread.Review{testReview()},
		reviewComments: make(map[int64][]prread.ReviewComment),
		issueComments:  make(map[int][]prread.IssueComment),
	}
}

func (f *fakePR) PullRequest(_ context.Context, _, _ string, _ int) (prread.PullRequest, error) {
	f.calls = append(f.calls, "PullRequest")
	if f.pullErr != nil {
		return prread.PullRequest{}, f.pullErr
	}
	return f.pr, nil
}

func (f *fakePR) Reviews(_ context.Context, _, _ string, _ int) ([]prread.Review, error) {
	f.calls = append(f.calls, "Reviews")
	if f.reviewsErr != nil {
		return nil, f.reviewsErr
	}
	return append([]prread.Review(nil), f.reviews...), nil
}

func (f *fakePR) ReviewComments(_ context.Context, _, _ string, _ int, reviewID int64) ([]prread.ReviewComment, error) {
	f.calls = append(f.calls, fmt.Sprintf("ReviewComments:%d", reviewID))
	if f.reviewCommentsErr != nil {
		return nil, f.reviewCommentsErr
	}
	return append([]prread.ReviewComment(nil), f.reviewComments[reviewID]...), nil
}

func (f *fakePR) PullRequestReviewComments(_ context.Context, _, _ string, _ int) ([]prread.ReviewComment, error) {
	f.calls = append(f.calls, "PullRequestReviewComments")
	if f.pullReviewCommentsErr != nil {
		return nil, f.pullReviewCommentsErr
	}
	if f.pullReviewComments != nil {
		return append([]prread.ReviewComment(nil), f.pullReviewComments...), nil
	}
	// Fixtures that populate only the per-review map still expose all their
	// review comments through the pull-request-wide endpoint.
	ids := make([]int64, 0, len(f.reviewComments))
	for id := range f.reviewComments {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var out []prread.ReviewComment
	for _, id := range ids {
		out = append(out, f.reviewComments[id]...)
	}
	return out, nil
}

func (f *fakePR) IssueComments(_ context.Context, _, _ string, number int) ([]prread.IssueComment, error) {
	f.calls = append(f.calls, fmt.Sprintf("IssueComments:%d", number))
	if f.issueCommentsErr != nil {
		return nil, f.issueCommentsErr
	}
	return append([]prread.IssueComment(nil), f.issueComments[number]...), nil
}

func (f *fakePR) DiffSummary(_ context.Context, _, _ string, _ int) (string, string, error) {
	f.calls = append(f.calls, "DiffSummary")
	if f.diffErr != nil {
		return "", "", f.diffErr
	}
	summary := f.diff
	if summary == "" {
		summary = "modified main.go (+1 -0)\n+hello\n"
	}
	digest := f.diffDigest
	if digest == "" {
		digest = prread.Digest(summary)
	}
	return summary, digest, nil
}

func (f *fakePR) called(name string) bool {
	for _, call := range f.calls {
		if call == name {
			return true
		}
	}
	return false
}

type fakeCards struct {
	mu         sync.Mutex
	card       board.Card
	err        error
	workspaces []string
	refs       []board.ItemRef
}

func (f *fakeCards) ReadCard(_ context.Context, ref board.ItemRef) (board.Card, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs = append(f.refs, ref)
	if f.err != nil {
		return board.Card{}, f.err
	}
	card := f.card
	if card.Title == "" && card.Body == "" && card.URL == "" {
		card = board.Card{
			Title: "Implement evidence bundle",
			Body:  "Add resolve, evidence and notify.",
			URL:   "https://github.com/agentarchdev/agentarch/issues/1",
		}
	}
	return card, nil
}

func cardResolverFor(reader board.CardReader, err error) CardFor {
	return func(_ context.Context, workspace string) (board.CardReader, error) {
		if c, ok := reader.(*fakeCards); ok {
			c.mu.Lock()
			c.workspaces = append(c.workspaces, workspace)
			c.mu.Unlock()
		}
		if err != nil {
			return nil, err
		}
		return reader, nil
	}
}

type fakeBoard struct {
	mu           sync.Mutex
	items        map[board.ItemRef]board.Item
	comments     map[board.ItemRef][]string
	markers      map[board.ItemRef]map[string]bool
	readErr      error
	commentErr   error
	readCalls    int
	commentCalls int
}

func newFakeBoard() *fakeBoard {
	return &fakeBoard{
		items:    make(map[board.ItemRef]board.Item),
		comments: make(map[board.ItemRef][]string),
		markers:  make(map[board.ItemRef]map[string]bool),
	}
}

func (b *fakeBoard) Read(_ context.Context, ref board.ItemRef) (board.Item, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.readCalls++
	if b.readErr != nil {
		return board.Item{}, b.readErr
	}
	item, ok := b.items[ref]
	if !ok {
		item = board.Item{Ref: ref, Column: "review"}
	}
	return item, nil
}

func (b *fakeBoard) Move(_ context.Context, _ board.ItemRef, _ string) error { return nil }

func (b *fakeBoard) Comment(_ context.Context, ref board.ItemRef, body, marker string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.commentCalls++
	if b.commentErr != nil {
		return b.commentErr
	}
	if b.markers[ref] == nil {
		b.markers[ref] = make(map[string]bool)
	}
	if b.markers[ref][marker] {
		return nil
	}
	b.markers[ref][marker] = true
	b.comments[ref] = append(b.comments[ref], body)
	return nil
}

func (b *fakeBoard) commentsFor(ref board.ItemRef) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.comments[ref]...)
}

func boardResolverFor(adapter board.Board, err error) BoardFor {
	return func(_ context.Context, _ string) (board.Board, error) {
		if err != nil {
			return nil, err
		}
		return adapter, nil
	}
}
