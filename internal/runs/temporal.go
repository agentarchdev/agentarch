package runs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/converter"

	"github.com/agentarchdev/agentarch/internal/metrics"
)

// QueryClient is the part of the Temporal client the projection needs.
// client.Client satisfies it.
type QueryClient interface {
	QueryWorkflow(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error)
}

// TemporalProjection reads run status from the run workflow.
//
// A freshly started workflow may not have registered its query handler yet,
// so the first reads after create can fail with a not-ready query. Get retries
// that briefly and then, when the store still holds a recent, non-terminal
// create record, answers from it. Any other failure to read the status is
// treated the same way, because it is not the same as a run that is absent: a
// query handler that has not registered yet, a frontend that drops the call, a
// deadline, a refused connection. A read a moment after create must not turn a
// wall-clock blip into a 500. A query that reports NotFound is always
// ErrNotFound: once a workflow's history ages out, the create record must not
// turn the documented 404 into a stale 200.
type TemporalProjection struct {
	Client QueryClient
	// Attempts is the number of query attempts. Values below 1 mean 1.
	Attempts int
	// RetryDelay is the pause between attempts.
	RetryDelay time.Duration
	// Fallback answers a query the platform could not read after the attempts:
	// a handler that is not registered yet, a frontend that drops the call, a
	// deadline. It is consulted only when the run could not be read, never for
	// a not-found answer, and only when the stored run is non-terminal and
	// within FallbackWindow. A nil Fallback keeps the query error.
	Fallback Projection
	// FallbackWindow bounds how old a stored create record may be for the
	// fallback to answer it. Values below 1 mean DefaultFallbackWindow.
	FallbackWindow time.Duration
	// Metrics records query outcomes. A nil Metrics records nothing.
	Metrics *metrics.Metrics
}

// DefaultFallbackWindow is the narrow window between a create response and
// the workflow's first task that the store can honestly answer.
const DefaultFallbackWindow = 30 * time.Second

var _ Projection = (*TemporalProjection)(nil)

// NewTemporalProjection returns a projection with the production retry
// settings: three attempts, 25ms apart, and a 30s fallback window.
func NewTemporalProjection(client QueryClient) *TemporalProjection {
	return &TemporalProjection{
		Client:         client,
		Attempts:       3,
		RetryDelay:     25 * time.Millisecond,
		FallbackWindow: DefaultFallbackWindow,
	}
}

// Get implements Projection.
func (p *TemporalProjection) Get(ctx context.Context, id string) (Run, error) {
	if p.Client == nil {
		return Run{}, errors.New("runs: temporal projection has no client")
	}
	if id == "" {
		return Run{}, ErrNotFound
	}

	attempts := p.Attempts
	if attempts < 1 {
		attempts = 1
	}

	// The window is judged from when the client asked, not from when the
	// attempts gave up: a frontend that swallows the call for half a minute
	// must not age a run out of the one window in which the create record is
	// the honest answer.
	askedAt := time.Now()
	var lastErr error
	unreadable := false
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && p.RetryDelay > 0 {
			if err := wait(ctx, p.RetryDelay); err != nil {
				return Run{}, err
			}
		}

		// Only the final attempt decides the fallback. An earlier unreadable
		// answer followed by NotFound must stay the documented 404, so the flag
		// is reset at the start of every attempt.
		unreadable = false
		value, err := p.Client.QueryWorkflow(ctx, id, "", QueryName)
		switch {
		case err == nil:
			var view View
			if err := value.Get(&view); err != nil {
				p.Metrics.TemporalQuery("error")
				return Run{}, fmt.Errorf("runs: decode run query for %q: %w", id, err)
			}
			p.Metrics.TemporalQuery("ok")
			return view.Run, nil
		case isNotFound(err):
			p.Metrics.TemporalQuery("not_found")
			lastErr = ErrNotFound
		default:
			// Every other answer says the status could not be read, not that
			// the run is absent: a query handler that is not registered yet, a
			// frontend that drops the connection, a deadline. The metric keeps
			// the two worth telling apart.
			result := "error"
			switch {
			case isQueryNotReady(err):
				result = "not_ready"
			case isTransient(err):
				result = "unavailable"
			}
			p.Metrics.TemporalQuery(result)
			lastErr = fmt.Errorf("runs: query run %q: %w", id, err)
			unreadable = true
		}
	}

	if errors.Is(lastErr, ErrNotFound) && p.Fallback != nil {
		// A queued run, or one canceled/failed before dispatch, never started
		// a workflow, so not-found in Temporal is its real state.
		if _, queued := p.Fallback.(QueueStore); queued {
			if run, err := p.Fallback.Get(ctx, id); err == nil && (run.Status == StatusQueued || run.Queued != nil) {
				return run, nil
			}
		}
	}
	if unreadable && p.Fallback != nil {
		if run, err := p.Fallback.Get(ctx, id); err == nil && p.fallbackApplies(run, askedAt) {
			return run, nil
		}
	}

	return Run{}, lastErr
}

// fallbackApplies reports whether the stored create record is still the run
// the client is asking about: non-terminal and young enough, judged at the
// moment the client asked, to be the gap before the workflow's first task.
//
// The terminal check is inert for today's store, whose record is create-only
// and therefore always pending. Keep it: a fallback store that ever holds
// terminal records must not resurrect them.
func (p *TemporalProjection) fallbackApplies(run Run, askedAt time.Time) bool {
	if run.Status.Terminal() || run.CreatedAt.IsZero() {
		return false
	}
	window := p.FallbackWindow
	if window <= 0 {
		window = DefaultFallbackWindow
	}
	return askedAt.Sub(run.CreatedAt) <= window
}

func isNotFound(err error) bool {
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound)
}

func isQueryNotReady(err error) bool {
	var queryFailed *serviceerror.QueryFailed
	return errors.As(err, &queryFailed)
}

// isTransient reports a query that failed without saying the run is absent:
// the frontend could not be reached, the call ran out of time, or the context
// the handler handed down expired first. Each is an answer about the query, not
// about the run, so a recent create record may stand in for one window rather
// than a read failing with a 500.
func isTransient(err error) bool {
	var unavailable *serviceerror.Unavailable
	var deadline *serviceerror.DeadlineExceeded
	return errors.As(err, &unavailable) ||
		errors.As(err, &deadline) ||
		errors.Is(err, context.DeadlineExceeded)
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
