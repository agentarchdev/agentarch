package runs

import (
	"context"
	"errors"
	"fmt"
)

// ErrConcurrencyLimit reports that a workspace or repository concurrency cap
// refused a new run.
var ErrConcurrencyLimit = errors.New("runs: concurrency limit reached")

// Concurrency scopes named on a ConcurrencyLimitError.
const (
	ConcurrencyScopeWorkspace  = "workspace"
	ConcurrencyScopeRepository = "repository"
)

// ConcurrencyLimits bounds live runs for one workspace. Zero fields mean no
// limit. ReservedVerifyRuns keeps that many workspace slots for verify runs;
// coding runs may occupy at most MaxRuns-ReservedVerifyRuns live slots.
type ConcurrencyLimits struct {
	MaxRuns              int
	MaxRunsPerRepository int
	ReservedVerifyRuns   int
}

// Enabled reports whether any limit applies.
func (l ConcurrencyLimits) Enabled() bool {
	return l.MaxRuns > 0 || l.MaxRunsPerRepository > 0
}

type concurrencyLimitsKey struct{}

// WithConcurrencyLimits attaches the workspace's limits to one Store.Create
// call. The Postgres store enforces them inside its persistence transaction.
func WithConcurrencyLimits(ctx context.Context, limits ConcurrencyLimits) context.Context {
	if !limits.Enabled() {
		return ctx
	}
	return context.WithValue(ctx, concurrencyLimitsKey{}, limits)
}

func concurrencyLimitsFromContext(ctx context.Context) (ConcurrencyLimits, bool) {
	if ctx == nil {
		return ConcurrencyLimits{}, false
	}
	limits, ok := ctx.Value(concurrencyLimitsKey{}).(ConcurrencyLimits)
	return limits, ok && limits.Enabled()
}

// ConcurrencyLimitError carries the observed count and the applicable cap.
type ConcurrencyLimitError struct {
	Scope    string
	Live     int
	Limit    int
	Reserved int
	// Kind is the run kind that was refused (for example coding or verify).
	Kind string
}

// Error implements error.
func (e *ConcurrencyLimitError) Error() string {
	if e.Scope == ConcurrencyScopeRepository {
		return fmt.Sprintf("repository concurrency limit reached: %d live runs, limit %d", e.Live, e.Limit)
	}
	if e.Kind != "verify" && e.Reserved > 0 {
		return fmt.Sprintf("workspace concurrency limit reached: %d live coding runs, limit %d (%d slots reserved for verify)",
			e.Live, e.Limit, e.Reserved)
	}
	return fmt.Sprintf("workspace concurrency limit reached: %d live runs, limit %d", e.Live, e.Limit)
}

// Unwrap makes errors.Is(err, ErrConcurrencyLimit) true.
func (e *ConcurrencyLimitError) Unwrap() error { return ErrConcurrencyLimit }

// Outcome returns the bounded create-outcome label for metrics and failures.
func (e *ConcurrencyLimitError) Outcome() string {
	if e.Scope == ConcurrencyScopeRepository {
		return "repository_concurrency_limit"
	}
	return "workspace_concurrency_limit"
}
