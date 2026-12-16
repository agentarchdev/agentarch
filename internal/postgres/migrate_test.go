package postgres_test

import (
	"context"
	"sync"
	"testing"

	"github.com/agentarchdev/agentarch/internal/postgres"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestApplyIsIdempotentAndSerializesUnderAdvisoryLock(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	if err := postgres.Apply(ctx, db.Pool); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	var before string
	if err := db.Pool.QueryRow(ctx, `SELECT string_agg(table_name || ':' || column_name || ':' || data_type, ',' ORDER BY table_name, ordinal_position)
		FROM information_schema.columns WHERE table_schema = current_schema()`).Scan(&before); err != nil {
		t.Fatalf("read schema before: %v", err)
	}
	if err := postgres.Apply(ctx, db.Pool); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	var after string
	if err := db.Pool.QueryRow(ctx, `SELECT string_agg(table_name || ':' || column_name || ':' || data_type, ',' ORDER BY table_name, ordinal_position)
		FROM information_schema.columns WHERE table_schema = current_schema()`).Scan(&after); err != nil {
		t.Fatalf("read schema after: %v", err)
	}
	if before != after {
		t.Fatal("second Apply changed the schema")
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != 3 {
		t.Fatalf("schema_migrations rows = %d, want 3", applied)
	}

	// Concurrent migrators serialize on the advisory lock and all succeed.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- postgres.Apply(ctx, db.Pool)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Apply: %v", err)
		}
	}
}

func TestMigrationsAreEmbeddedAndNumbered(t *testing.T) {
	migrations, err := postgres.Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(migrations) < 3 {
		t.Fatalf("migrations = %d, want at least 3", len(migrations))
	}
	prev := -1
	for _, migration := range migrations {
		n, err := postgres.ParseVersion(migration.Version)
		if err != nil {
			t.Fatalf("ParseVersion(%q): %v", migration.Version, err)
		}
		if n <= prev {
			t.Fatalf("migration %q is not ordered after %d", migration.Version, prev)
		}
		prev = n
	}
}
