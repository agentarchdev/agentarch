package lessonturn

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/lessonpublish"
	"github.com/agentarchdev/agentarch/internal/rejection"
)

type fakePublisher struct {
	mu            sync.Mutex
	publishInputs []lessonpublish.Input
	publishResult lessonpublish.Result
	publishErr    error
	retireInputs  []lessonpublish.RetireInput
	retireResult  lessonpublish.RetireResult
	retireErr     error
}

func newFakePublisher() *fakePublisher {
	return &fakePublisher{
		publishResult: lessonpublish.Result{
			Status:   lessonpublish.StatusPublished,
			Mode:     lessonpublish.ModeCreated,
			LessonID: "L-0123456789ABCDEF",
			Path:     testWorkspace + "/lessons/L-0123456789ABCDEF.yaml",
			PRURL:    "https://github.com/agentarchdev/agentarch-config/pull/1",
			PRNumber: 1,
			Branch:   "agentarch/lesson-test",
			Message:  "published lesson L-0123456789ABCDEF in draft pull request #1",
		},
		retireResult: lessonpublish.RetireResult{
			Status:  lessonpublish.RetireStatusNoCandidate,
			Message: "lesson candidate was not published; nothing to retire",
		},
	}
}

func (f *fakePublisher) Publish(_ context.Context, input lessonpublish.Input) (lessonpublish.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishInputs = append(f.publishInputs, input)
	return f.publishResult, f.publishErr
}

func (f *fakePublisher) Retire(_ context.Context, input lessonpublish.RetireInput) (lessonpublish.RetireResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retireInputs = append(f.retireInputs, input)
	return f.retireResult, f.retireErr
}

func (f *fakePublisher) publishCalls() []lessonpublish.Input {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lessonpublish.Input(nil), f.publishInputs...)
}

func (f *fakePublisher) retireCalls() []lessonpublish.RetireInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lessonpublish.RetireInput(nil), f.retireInputs...)
}

type fakeLessonWorkflowState struct {
	mu      sync.Mutex
	running bool
	err     error
	calls   int
	onCall  func(call int) (bool, error)
}

func (s *fakeLessonWorkflowState) Running(_ context.Context, _ string) (bool, error) {
	s.mu.Lock()
	call := s.calls
	s.calls++
	hook := s.onCall
	running, err := s.running, s.err
	s.mu.Unlock()
	if hook != nil {
		return hook(call)
	}
	return running, err
}

func (s *fakeLessonWorkflowState) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type memPublishOutcomes struct {
	mu       sync.Mutex
	outcomes map[string]rejection.PublishOutcome
	list     []rejection.PublishOutcome
	err      error
	getErr   error
}

func newMemPublishOutcomes() *memPublishOutcomes {
	return &memPublishOutcomes{outcomes: make(map[string]rejection.PublishOutcome)}
}

func (m *memPublishOutcomes) RecordPublishOutcome(_ context.Context, outcome rejection.PublishOutcome) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	if err := outcome.Validate(); err != nil {
		return false, err
	}
	if _, exists := m.outcomes[outcome.RejectionID]; exists {
		return false, nil
	}
	m.outcomes[outcome.RejectionID] = outcome
	m.list = append(m.list, outcome)
	return true, nil
}

func (m *memPublishOutcomes) GetPublishOutcome(_ context.Context, rejectionID string) (rejection.PublishOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return rejection.PublishOutcome{}, m.getErr
	}
	outcome, ok := m.outcomes[rejectionID]
	if !ok {
		return rejection.PublishOutcome{}, fmt.Errorf("%w: publish outcome for rejection %q", rejection.ErrNotFound, rejectionID)
	}
	return outcome, nil
}

func (m *memPublishOutcomes) outcome(id string) (rejection.PublishOutcome, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	outcome, ok := m.outcomes[id]
	return outcome, ok
}

func (m *memPublishOutcomes) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.list)
}

type memRetires struct {
	mu      sync.Mutex
	records map[string]rejection.RetireRecord
	list    []rejection.RetireRecord
	err     error
	getErr  error
}

func newMemRetires() *memRetires {
	return &memRetires{records: make(map[string]rejection.RetireRecord)}
}

func (m *memRetires) RecordRetire(_ context.Context, record rejection.RetireRecord) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	if err := record.Validate(); err != nil {
		return false, err
	}
	if _, exists := m.records[record.RejectionID]; exists {
		return false, nil
	}
	m.records[record.RejectionID] = record
	m.list = append(m.list, record)
	return true, nil
}

func (m *memRetires) GetRetire(_ context.Context, rejectionID string) (rejection.RetireRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return rejection.RetireRecord{}, m.getErr
	}
	record, ok := m.records[rejectionID]
	if !ok {
		return rejection.RetireRecord{}, fmt.Errorf("%w: retire record for rejection %q", rejection.ErrNotFound, rejectionID)
	}
	return record, nil
}

func (m *memRetires) record(id string) (rejection.RetireRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[id]
	return record, ok
}

func (m *memRetires) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.list)
}

func executeLessonRetireWorkflow(t *testing.T, f *workflowFixture, rejectionID string) (LessonRetireResult, error) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(LessonRetireWorkflow)
	env.RegisterActivity(f.acts)
	env.ExecuteWorkflow(LessonRetireWorkflow, LessonWorkflowInput{RejectionID: rejectionID})
	workflowErr := env.GetWorkflowError()
	var result LessonRetireResult
	resultErr := env.GetWorkflowResult(&result)
	if resultErr != nil {
		return LessonRetireResult{}, resultErr
	}
	return result, workflowErr
}

func testDismissedSignal(base rejection.Signal, at time.Time) rejection.Signal {
	dismissed := base
	dismissed.Disposition = rejection.DispositionReviewDismissed
	dismissed.DeliveryID = "delivery-dismissed"
	dismissed.ReceivedAt = at
	return dismissed
}
