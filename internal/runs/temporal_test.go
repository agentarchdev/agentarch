package runs

import (
	"context"
	"encoding/json"
	"errors"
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

func TestTemporalProjectionOtherErrorsAreNotRetried(t *testing.T) {
	want := errors.New("permission denied")
	client := &fakeQueryClient{err: want}
	projection := &TemporalProjection{Client: client, Attempts: 3, RetryDelay: 0}

	if _, err := projection.Get(context.Background(), "run-1"); !errors.Is(err, want) {
		t.Fatalf("Get() error = %v, want %v", err, want)
	}
	if client.calls != 1 {
		t.Fatalf("query calls = %d, want 1", client.calls)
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
