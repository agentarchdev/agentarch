package runs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/converter"
)

// QueryClient is the part of the Temporal client the projection needs.
// client.Client satisfies it.
type QueryClient interface {
	QueryWorkflow(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error)
}

// TemporalProjection reads run status from the run workflow.
//
// A freshly started workflow may not have registered its query handler yet,
// and a run that was just created can be read before its first workflow task
// runs. Get retries those two cases briefly and then, when a Fallback is
// configured, answers from it. The store holds the create record, so a GET
// immediately after POST returns the pending run instead of a 500.
type TemporalProjection struct {
	Client QueryClient
	// Attempts is the number of query attempts. Values below 1 mean 1.
	Attempts int
	// RetryDelay is the pause between attempts.
	RetryDelay time.Duration
	// Fallback answers when the query is still not ready after the attempts.
	// It is consulted only for a not-ready or not-found query answer, never
	// for an unreadable or failed query. A nil Fallback keeps the old error.
	Fallback Projection
}

var _ Projection = (*TemporalProjection)(nil)

// NewTemporalProjection returns a projection with the production retry
// settings: three attempts, 25ms apart.
func NewTemporalProjection(client QueryClient) *TemporalProjection {
	return &TemporalProjection{
		Client:     client,
		Attempts:   3,
		RetryDelay: 25 * time.Millisecond,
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

	var lastErr error
	retryable := false
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && p.RetryDelay > 0 {
			if err := wait(ctx, p.RetryDelay); err != nil {
				return Run{}, err
			}
		}

		value, err := p.Client.QueryWorkflow(ctx, id, "", QueryName)
		switch {
		case err == nil:
			var view View
			if err := value.Get(&view); err != nil {
				return Run{}, fmt.Errorf("runs: decode run query for %q: %w", id, err)
			}
			return view.Run, nil
		case isNotFound(err):
			lastErr = ErrNotFound
			retryable = true
		case isQueryNotReady(err):
			lastErr = fmt.Errorf("runs: query run %q: %w", id, err)
			retryable = true
		default:
			return Run{}, fmt.Errorf("runs: query run %q: %w", id, err)
		}
	}

	if retryable && p.Fallback != nil {
		run, err := p.Fallback.Get(ctx, id)
		if err == nil {
			return run, nil
		}
		if errors.Is(err, ErrNotFound) {
			return Run{}, ErrNotFound
		}
	}

	return Run{}, lastErr
}

func isNotFound(err error) bool {
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound)
}

func isQueryNotReady(err error) bool {
	var queryFailed *serviceerror.QueryFailed
	return errors.As(err, &queryFailed)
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
