package runs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func concurrencyTestRun(id, workspace, repository, kind string) Run {
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	return Run{
		ID: id, WorkspaceID: workspace, Repository: repository,
		Definition: AgentConfig{Kind: kind}, Status: StatusPending,
		CreatedAt: now, UpdatedAt: now,
	}
}

func createWithLimits(t *testing.T, store *PostgresStore, run Run, key string, limits ConcurrencyLimits) error {
	t.Helper()
	ctx := WithConcurrencyLimits(context.Background(), limits)
	_, err := store.Create(ctx, run, key, "hash-"+key, func(context.Context) (string, error) {
		return "sk-" + key, nil
	})
	return err
}

func TestPostgresStoreEnforcesWorkspaceAndRepositoryConcurrency(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	store := NewPostgresStore(db.Pool)
	limits := ConcurrencyLimits{MaxRuns: 2, MaxRunsPerRepository: 2, ReservedVerifyRuns: 1}

	if err := createWithLimits(t, store, concurrencyTestRun("coding-1", "ws-conc", "owner/repo", "coding"), "k-c1", limits); err != nil {
		t.Fatalf("first coding run: %v", err)
	}
	err := createWithLimits(t, store, concurrencyTestRun("coding-2", "ws-conc", "owner/repo", "coding"), "k-c2", limits)
	var limitErr *ConcurrencyLimitError
	if !errors.As(err, &limitErr) || !errors.Is(err, ErrConcurrencyLimit) ||
		limitErr.Scope != ConcurrencyScopeWorkspace || limitErr.Outcome() != "workspace_concurrency_limit" ||
		limitErr.Limit != 1 || limitErr.Reserved != 1 {
		t.Fatalf("second coding run error = %v, want workspace concurrency limit with reserved verify slot", err)
	}

	// A verify run can use the reserved slot even while coding is at its cap.
	if err := createWithLimits(t, store, concurrencyTestRun("verify-1", "ws-conc", "owner/repo", "verify"), "k-v1", limits); err != nil {
		t.Fatalf("verify run with reserved slot: %v", err)
	}
	err = createWithLimits(t, store, concurrencyTestRun("verify-2", "ws-conc", "owner/repo", "verify"), "k-v2", limits)
	if !errors.As(err, &limitErr) || limitErr.Scope != ConcurrencyScopeWorkspace || limitErr.Live != 2 {
		t.Fatalf("second verify run error = %v, want workspace total limit", err)
	}

	// Finishing the coding run frees its slot: one verify run stays live, and
	// the coding cap (max_runs - reserved = 1) is free again.
	coding1, err := store.Get(context.Background(), "coding-1")
	if err != nil {
		t.Fatalf("Get coding-1: %v", err)
	}
	coding1.Status = StatusSucceeded
	if err := store.Update(context.Background(), coding1); err != nil {
		t.Fatalf("Update coding-1: %v", err)
	}
	if err := createWithLimits(t, store, concurrencyTestRun("coding-3", "ws-conc", "owner/repo", "coding"), "k-c3", limits); err != nil {
		t.Fatalf("coding run after first finished: %v", err)
	}

	// A failed admission writes no run and leaves its idempotency key free.
	if _, err := store.Get(context.Background(), "coding-2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("refused run Get error = %v, want ErrNotFound", err)
	}

	// Repository cap applies across kinds.
	repoLimits := ConcurrencyLimits{MaxRunsPerRepository: 1}
	if err := createWithLimits(t, store, concurrencyTestRun("repo-1", "ws-repo", "owner/repo", "coding"), "k-r1", repoLimits); err != nil {
		t.Fatalf("first repo run: %v", err)
	}
	err = createWithLimits(t, store, concurrencyTestRun("repo-2", "ws-repo", "owner/repo", "coding"), "k-r2", repoLimits)
	if !errors.As(err, &limitErr) || limitErr.Scope != ConcurrencyScopeRepository ||
		limitErr.Outcome() != "repository_concurrency_limit" || limitErr.Live != 1 || limitErr.Limit != 1 {
		t.Fatalf("second repo run error = %v, want repository concurrency limit", err)
	}
}

func TestConcurrencyLimitsFromContextIgnoresZeroLimits(t *testing.T) {
	ctx := WithConcurrencyLimits(context.Background(), ConcurrencyLimits{})
	if _, ok := concurrencyLimitsFromContext(ctx); ok {
		t.Fatal("zero limits were attached to context")
	}
	ctx = WithConcurrencyLimits(context.Background(), ConcurrencyLimits{MaxRuns: 1})
	if limits, ok := concurrencyLimitsFromContext(ctx); !ok || limits.MaxRuns != 1 {
		t.Fatalf("limits from context = %+v ok=%v", limits, ok)
	}
}
