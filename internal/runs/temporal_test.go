package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/converter"

	"github.com/agentarchdev/agentarch/internal/metrics"
)

// jsonValue is a converter.EncodedValue backed by JSON, which is what the
// default Temporal data converter produces.
type jsonValue struct {
	data []byte
}

func (v jsonValue) HasValue() bool { return len(v.data) > 0 }

func (v jsonValue) Get(valuePtr any) error { return json.Unmarshal(v.data, valuePtr) }

type fakeQueryClient struct {
	value converter.EncodedValue
	err   error
	calls int
	ids   []string
	types []string
}

func (f *fakeQueryClient) QueryWorkflow(
	_ context.Context, workflowID, runID, queryType string, _ ...any,
) (converter.EncodedValue, error) {
	f.calls++
	f.ids = append(f.ids, workflowID)
	f.types = append(f.types, queryType)
	if f.err != nil {
		return nil, f.err
	}
	return f.value, nil
}

func encodedView(t *testing.T, view View) converter.EncodedValue {
	t.Helper()
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	return jsonValue{data: data}
}

// countingProjection records whether the fallback was consulted.
type countingProjection struct {
	calls int
	run   Run
	err   error
}

func (c *countingProjection) Get(context.Context, string) (Run, error) {
	c.calls++
	return c.run, c.err
}

func TestTemporalProjectionRecordsQueryOutcomes(t *testing.T) {
	metricSet := metrics.New()
	client := &fakeQueryClient{err: serviceerror.NewQueryFailed("workflow is not ready")}
	projection := &TemporalProjection{Client: client, Attempts: 1, Metrics: metricSet}

	if _, err := projection.Get(context.Background(), "run-1"); err == nil {
		t.Fatal("Get() = nil error, want the query failure")
	}

	want := `
# HELP agentarch_temporal_query_total Temporal run query attempts by result.
# TYPE agentarch_temporal_query_total counter
agentarch_temporal_query_total{result="not_ready"} 1
`
	if err := testutil.GatherAndCompare(metricSet.Gatherer(), strings.NewReader(want),
		"agentarch_temporal_query_total"); err != nil {
		t.Fatal(err)
	}
}

func TestTemporalProjectionMapsQueryResult(t *testing.T) {
	run := testRun("run-1")
	run.Status = StatusSucceeded
	run.PodName = "run-run-1"
	client := &fakeQueryClient{value: encodedView(t, View{
		Run:           run,
		StatusHistory: []Status{StatusPending, StatusRunning, StatusSucceeded},
	})}

	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0}
	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.ID != run.ID || got.Status != StatusSucceeded || got.PodName != "run-run-1" {
		t.Fatalf("Get() = %+v, want the queried run", got)
	}
	if len(client.ids) != 1 || client.ids[0] != run.ID {
		t.Fatalf("query ids = %v, want [%s]", client.ids, run.ID)
	}
	if len(client.types) != 1 || client.types[0] != QueryName {
		t.Fatalf("query types = %v, want [%s]", client.types, QueryName)
	}
}

func TestTemporalProjectionUnknownWorkflow(t *testing.T) {
	client := &fakeQueryClient{err: serviceerror.NewNotFound("workflow not found")}
	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0}

	if _, err := projection.Get(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
	if client.calls != 3 {
		t.Fatalf("query calls = %d, want 3 attempts", client.calls)
	}
}

func TestTemporalProjectionRetriesQueryHandlerRegistration(t *testing.T) {
	run := testRun("run-1")
	client := &flakyQueryClient{
		errs:  []error{serviceerror.NewQueryFailed("query handler not registered")},
		value: encodedView(t, View{Run: run}),
	}
	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.ID != run.ID {
		t.Fatalf("Get() id = %q, want %q", got.ID, run.ID)
	}
	if client.calls != 2 {
		t.Fatalf("query calls = %d, want 2", client.calls)
	}
}

func TestTemporalProjectionRetriesTwoNotReadyQueries(t *testing.T) {
	run := testRun("run-1")
	client := &flakyQueryClient{
		errs: []error{
			serviceerror.NewQueryFailed("query handler not registered"),
			serviceerror.NewQueryFailed("query handler not registered"),
		},
		value: encodedView(t, View{Run: run}),
	}
	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.ID != run.ID {
		t.Fatalf("Get() id = %q, want %q", got.ID, run.ID)
	}
	if client.calls != 3 {
		t.Fatalf("query calls = %d, want 3", client.calls)
	}
}

func TestTemporalProjectionFallsBackWhenQueryNeverBecomesReady(t *testing.T) {
	run := testRun("run-1")
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), run, "idem-1", "hash", func(context.Context) (string, error) {
		return "sk-1", nil
	}); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}

	client := &fakeQueryClient{err: serviceerror.NewQueryFailed("query handler not registered")}
	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0, Fallback: store}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.ID != run.ID || got.Status != StatusPending {
		t.Fatalf("Get() = %+v, want the stored pending run", got)
	}
	if client.calls != 3 {
		t.Fatalf("query calls = %d, want 3 before the fallback", client.calls)
	}
}

func TestTemporalProjectionNotFoundDoesNotFallBack(t *testing.T) {
	run := testRun("run-1")
	fallback := &countingProjection{run: run}
	client := &fakeQueryClient{err: serviceerror.NewNotFound("workflow not found")}
	projection := &TemporalProjection{
		Client: client, Attempts: 3, RetryDelay: 0,
		Fallback: fallback, FallbackWindow: DefaultFallbackWindow,
	}

	if _, err := projection.Get(context.Background(), run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
	if fallback.calls != 0 {
		t.Fatalf("fallback calls = %d, want 0 for a not-found query", fallback.calls)
	}
}

// TestTemporalProjectionNotFoundAfterNotReadyDoesNotFallBack covers the final
// attempt deciding the fallback: an earlier not-ready answer must not license
// the stored record when the workflow has since become NotFound.
func TestTemporalProjectionNotFoundAfterNotReadyDoesNotFallBack(t *testing.T) {
	run := testRun("run-1")
	fallback := &countingProjection{run: run}
	client := &flakyQueryClient{errs: []error{
		serviceerror.NewQueryFailed("query handler not registered"),
		serviceerror.NewQueryFailed("query handler not registered"),
		serviceerror.NewNotFound("workflow not found"),
	}}
	projection := &TemporalProjection{
		Client: client, Attempts: 3, RetryDelay: 0,
		Fallback: fallback, FallbackWindow: DefaultFallbackWindow,
	}

	if _, err := projection.Get(context.Background(), run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
	if fallback.calls != 0 {
		t.Fatalf("fallback calls = %d, want 0 when the final query is not found", fallback.calls)
	}
	if client.calls != 3 {
		t.Fatalf("query calls = %d, want 3", client.calls)
	}
}

func TestTemporalProjectionFallbackSkipsStaleRecord(t *testing.T) {
	run := testRun("run-1")
	run.CreatedAt = time.Now().Add(-2 * DefaultFallbackWindow)
	run.UpdatedAt = run.CreatedAt
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), run, "idem-1", "hash", func(context.Context) (string, error) {
		return "sk-1", nil
	}); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}

	client := &fakeQueryClient{err: serviceerror.NewQueryFailed("query handler not registered")}
	projection := &TemporalProjection{
		Client: client, Attempts: 3, RetryDelay: 0,
		Fallback: store, FallbackWindow: DefaultFallbackWindow,
	}

	got, err := projection.Get(context.Background(), run.ID)
	if err == nil {
		t.Fatalf("Get() = %+v, want the query error for a stale create record", got)
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want the query error, not ErrNotFound", err)
	}
	if got.ID != "" {
		t.Fatalf("Get() id = %q, want no stale run", got.ID)
	}
}

func TestTemporalProjectionFallbackSkipsTerminalRecord(t *testing.T) {
	run := testRun("run-1")
	run.Status = StatusSucceeded
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), run, "idem-1", "hash", func(context.Context) (string, error) {
		return "sk-1", nil
	}); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}

	client := &fakeQueryClient{err: serviceerror.NewQueryFailed("query handler not registered")}
	projection := &TemporalProjection{
		Client: client, Attempts: 3, RetryDelay: 0,
		Fallback: store, FallbackWindow: DefaultFallbackWindow,
	}

	got, err := projection.Get(context.Background(), run.ID)
	if err == nil {
		t.Fatalf("Get() = %+v, want the query error for a terminal create record", got)
	}
	if got.ID != "" {
		t.Fatalf("Get() id = %q, want no stale run", got.ID)
	}
}

// An error the projection cannot classify still means the status could not be
// read, so it is retried like any other unreadable answer and surfaces only
// when there is no create record to answer from.
func TestTemporalProjectionUnclassifiedErrorsSurfaceWithoutAFallback(t *testing.T) {
	want := errors.New("permission denied")
	client := &fakeQueryClient{err: want}
	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0}

	if _, err := projection.Get(context.Background(), "run-1"); !errors.Is(err, want) {
		t.Fatalf("Get() error = %v, want %v", err, want)
	}
	if client.calls != 3 {
		t.Fatalf("query calls = %d, want 3", client.calls)
	}
}

// The reproduction of the acceptance 500: three failed attempts take longer
// than the fallback window, and the record must still answer because it was
// fresh when the client asked.
func TestTemporalProjectionFallsBackWhenTheAttemptsOutlastTheWindow(t *testing.T) {
	run := testRun("run-1")
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), run, "idem-1", "hash", func(context.Context) (string, error) {
		return "sk-1", nil
	}); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	client := &fakeQueryClient{err: context.DeadlineExceeded}
	projection := &TemporalProjection{
		Client: client, Attempts: 3, RetryDelay: 20 * time.Millisecond,
		Fallback: store, FallbackWindow: 25 * time.Millisecond,
	}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error after %d attempts: %v", client.calls, err)
	}
	if got.ID != run.ID || got.Status != StatusPending {
		t.Fatalf("Get() = %+v, want the stored pending run", got)
	}
}

// A refused connection is what a frontend that rolled looks like: the error is
// a wrapped dial failure, not a serviceerror, and it must still answer from the
// create record while the run is young.
func TestTemporalProjectionFallsBackOnAClassifiedConnectionError(t *testing.T) {
	run := testRun("run-1")
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), run, "idem-1", "hash", func(context.Context) (string, error) {
		return "sk-1", nil
	}); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	client := &fakeQueryClient{err: fmt.Errorf("failed reaching server: %w", io.ErrUnexpectedEOF)}
	projection := &TemporalProjection{Client: client, Attempts: 2, RetryDelay: 0, Fallback: store}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.ID != run.ID || got.Status != StatusPending {
		t.Fatalf("Get() = %+v, want the stored pending run", got)
	}
}

// A frontend that cannot be reached says nothing about the run. Just after
// create the create record is the honest answer; a read must not turn a blip
// into a 500, which is what one acceptance run saw on GET right after POST.
func TestTemporalProjectionFallsBackWhenTheFrontendIsUnreachable(t *testing.T) {
	run := testRun("run-1")
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), run, "idem-1", "hash", func(context.Context) (string, error) {
		return "sk-1", nil
	}); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	metricSet := metrics.New()
	client := &fakeQueryClient{err: serviceerror.NewUnavailable("frontend connection lost")}
	projection := &TemporalProjection{
		Client: client, Attempts: 3, RetryDelay: 0, Fallback: store, Metrics: metricSet,
	}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.ID != run.ID || got.Status != StatusPending {
		t.Fatalf("Get() = %+v, want the stored pending run", got)
	}
	if client.calls != 3 {
		t.Fatalf("query calls = %d, want 3 before the fallback", client.calls)
	}
	want := `
# HELP agentarch_temporal_query_total Temporal run query attempts by result.
# TYPE agentarch_temporal_query_total counter
agentarch_temporal_query_total{result="unavailable"} 3
`
	if err := testutil.GatherAndCompare(metricSet.Gatherer(), strings.NewReader(want),
		"agentarch_temporal_query_total"); err != nil {
		t.Fatal(err)
	}
}

func TestTemporalProjectionUnreachableWithoutAFallbackIsAnError(t *testing.T) {
	client := &fakeQueryClient{err: serviceerror.NewDeadlineExceeded("query timed out")}
	projection := &TemporalProjection{Client: client, Attempts: 2, RetryDelay: 0}

	if _, err := projection.Get(context.Background(), "run-1"); err == nil {
		t.Fatal("Get() = nil error, want the query failure")
	}
	if client.calls != 2 {
		t.Fatalf("query calls = %d, want 2", client.calls)
	}
}

// The reproduction of the acceptance 500: the query returns a plain context
// deadline, not a serviceerror, and the read must still answer from the create
// record while the run is young.
func TestTemporalProjectionFallsBackOnAContextDeadline(t *testing.T) {
	run := testRun("run-1")
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), run, "idem-1", "hash", func(context.Context) (string, error) {
		return "sk-1", nil
	}); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	client := &fakeQueryClient{err: context.DeadlineExceeded}
	projection := &TemporalProjection{Client: client, Attempts: 2, RetryDelay: 0, Fallback: store}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.ID != run.ID || got.Status != StatusPending {
		t.Fatalf("Get() = %+v, want the stored pending run", got)
	}
}

func TestTemporalProjectionEmptyID(t *testing.T) {
	client := &fakeQueryClient{}
	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0}

	if _, err := projection.Get(context.Background(), ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
	if client.calls != 0 {
		t.Fatalf("query calls = %d, want 0", client.calls)
	}
}

// flakyQueryClient returns the listed errors once each, then the value.
type flakyQueryClient struct {
	errs  []error
	value converter.EncodedValue
	calls int
}

func (f *flakyQueryClient) QueryWorkflow(
	context.Context, string, string, string, ...any,
) (converter.EncodedValue, error) {
	f.calls++
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return nil, err
	}
	return f.value, nil
}

func TestTemporalProjectionReturnsRunsThatNeverStartedAWorkflow(t *testing.T) {
	run := testRun("run-queued")
	run.Status = StatusQueued
	run.Queued = &QueuedDispatch{Namespace: "control-plane", Timeout: time.Minute}
	store := NewMemoryStore()
	if _, err := store.Queue(context.Background(), run, "idem-queued", "hash-queued"); err != nil {
		t.Fatalf("Queue() unexpected error: %v", err)
	}
	client := &fakeQueryClient{err: serviceerror.NewNotFound("workflow not found")}
	projection := &TemporalProjection{
		Client: client, Attempts: 1, RetryDelay: 0,
		Fallback: store, FallbackWindow: DefaultFallbackWindow,
	}

	got, err := projection.Get(context.Background(), run.ID)
	if err != nil || got.Status != StatusQueued {
		t.Fatalf("Get(queued) = %+v, %v; want the queued run", got, err)
	}

	// Cancelling before dispatch still leaves no workflow, so the record must
	// stay readable as canceled.
	run.Status = StatusCanceled
	if err := store.Update(context.Background(), run); err != nil {
		t.Fatalf("Update(canceled): %v", err)
	}
	got, err = projection.Get(context.Background(), run.ID)
	if err != nil || got.Status != StatusCanceled {
		t.Fatalf("Get(canceled queued) = %+v, %v; want the canceled run", got, err)
	}
}
