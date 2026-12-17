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
	migrations, err := postgres.Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != len(migrations) {
		t.Fatalf("schema_migrations rows = %d, want %d", applied, len(migrations))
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

func TestApplyUpgradesExistingSchemaWithoutTouchingData(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	migrations, err := postgres.Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(migrations) < 4 {
		t.Fatalf("migrations = %d, want at least 4", len(migrations))
	}
	if _, err := db.Pool.Exec(ctx, `
		CREATE TABLE schema_migrations (
			version text PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	// Install the schema as it existed before the run store migration.
	for _, migration := range migrations[:3] {
		if _, err := db.Pool.Exec(ctx, migration.SQL); err != nil {
			t.Fatalf("apply pre-existing migration %s: %v", migration.Version, err)
		}
		if _, err := db.Pool.Exec(ctx,
			`INSERT INTO schema_migrations (version) VALUES ($1)`, migration.Version,
		); err != nil {
			t.Fatalf("record pre-existing migration %s: %v", migration.Version, err)
		}
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO decisions (id, kind, occurred_at, digest)
		VALUES ('decision-existing', 'intake_resolved', now(), 'digest-existing')`); err != nil {
		t.Fatalf("seed pre-existing decision: %v", err)
	}

	if err := postgres.Apply(ctx, db.Pool); err != nil {
		t.Fatalf("Apply upgrade: %v", err)
	}
	var decisions int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM decisions WHERE id = 'decision-existing'`).Scan(&decisions); err != nil {
		t.Fatalf("read pre-existing decision: %v", err)
	}
	if decisions != 1 {
		t.Fatalf("pre-existing decisions = %d, want 1 preserved row", decisions)
	}
	for _, table := range []string{"runs", "run_keys", "run_idempotency", "run_create_locks", "runtime_builds", "runtime_base_state"} {
		var exists bool
		if err := db.Pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if !exists {
			t.Fatalf("table %s was not created by the upgrade", table)
		}
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations after upgrade: %v", err)
	}
	if applied != len(migrations) {
		t.Fatalf("schema_migrations rows after upgrade = %d, want %d", applied, len(migrations))
	}
}

func TestMigrationsAreEmbeddedAndNumbered(t *testing.T) {
	migrations, err := postgres.Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(migrations) < 4 {
		t.Fatalf("migrations = %d, want at least 4", len(migrations))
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
