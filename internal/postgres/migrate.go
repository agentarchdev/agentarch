package postgres

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrationLockID is a stable advisory lock key for schema migrations.
const migrationLockID int64 = 0x6167656e74617263 // "agentarc"

// Migration is one numbered SQL migration.
type Migration struct {
	Version string
	SQL     string
}

// Migrations returns the embedded numbered migrations in version order.
func Migrations() ([]Migration, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	out := make([]Migration, 0, len(names))
	for _, name := range names {
		body, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		out = append(out, Migration{Version: name, SQL: string(body)})
	}
	return out, nil
}

// Apply runs every pending migration in one transaction under an advisory
// lock. Applying the same migrations again is a no-op.
func Apply(ctx context.Context, db DB) error {
	migrations, err := Migrations()
	if err != nil {
		return err
	}
	return InTx(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
			return fmt.Errorf("acquire migration lock: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			CREATE TABLE IF NOT EXISTS schema_migrations (
				version text PRIMARY KEY,
				applied_at timestamptz NOT NULL DEFAULT now()
			)`); err != nil {
			return fmt.Errorf("ensure schema_migrations: %w", err)
		}
		for _, migration := range migrations {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`,
				migration.Version,
			).Scan(&exists); err != nil {
				return fmt.Errorf("check migration %s: %w", migration.Version, err)
			}
			if exists {
				continue
			}
			if _, err := tx.Exec(ctx, migration.SQL); err != nil {
				return fmt.Errorf("apply migration %s: %w", migration.Version, err)
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO schema_migrations (version) VALUES ($1)`, migration.Version,
			); err != nil {
				return fmt.Errorf("record migration %s: %w", migration.Version, err)
			}
		}
		return nil
	})
}

// ValidateRuntimeRole fails when role does not exist.
func ValidateRuntimeRole(ctx context.Context, q Querier, role string) error {
	if strings.TrimSpace(role) == "" {
		return fmt.Errorf("runtime role name is empty")
	}
	var exists bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role,
	).Scan(&exists); err != nil {
		return fmt.Errorf("check runtime role %q: %w", role, err)
	}
	if !exists {
		return fmt.Errorf("runtime role %q does not exist", role)
	}
	return nil
}

// GrantRuntime grants the runtime role the privileges it needs. Decisions are
// append-only: only SELECT and INSERT are granted.
func GrantRuntime(ctx context.Context, db DB, role string) error {
	if err := ValidateRuntimeRole(ctx, db, role); err != nil {
		return err
	}
	quotedRole := pgx.Identifier{role}.Sanitize()
	return InTx(ctx, db, func(tx pgx.Tx) error {
		var schema string
		if err := tx.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
			return fmt.Errorf("read current schema: %w", err)
		}
		quotedSchema := pgx.Identifier{schema}.Sanitize()
		stmts := []string{
			`GRANT USAGE ON SCHEMA ` + quotedSchema + ` TO ` + quotedRole,
			`GRANT SELECT, INSERT, UPDATE ON card_claims, claim_runs, claim_pull_requests, card_issues TO ` + quotedRole,
			`GRANT SELECT, INSERT ON decisions TO ` + quotedRole,
			`REVOKE UPDATE, DELETE, TRUNCATE ON decisions FROM ` + quotedRole,
			// The durable run store needs full row lifecycle: Discard and
			// idempotency release delete rows, and updates replace records.
			`GRANT SELECT, INSERT, UPDATE, DELETE ON runs, run_keys, run_idempotency, run_create_locks TO ` + quotedRole,
			// Runtime build records and the single-row base state are
			// read/written by the control-plane worker and API.
			`GRANT SELECT, INSERT, UPDATE, DELETE ON runtime_builds, runtime_build_idempotency, runtime_base_state TO ` + quotedRole,
			// The durable board outbox is enqueued by activities and drained
			// by the workflow worker.
			`GRANT SELECT, INSERT, UPDATE ON board_outbox TO ` + quotedRole,
			`GRANT USAGE ON SEQUENCE board_outbox_id_seq TO ` + quotedRole,
			// Check status observations are upserted by the webhook handler and
			// read by the handoff readiness report.
			`GRANT SELECT, INSERT, UPDATE ON check_statuses TO ` + quotedRole,
			// Specialist workflow results are append-only: one immutable row
			// per trigger identity.
			`GRANT SELECT, INSERT ON workflow_results TO ` + quotedRole,
			`REVOKE UPDATE, DELETE, TRUNCATE ON workflow_results FROM ` + quotedRole,
		}
		for _, stmt := range stmts {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("grant runtime role: %w", err)
			}
		}
		return nil
	})
}

// ParseVersion returns the leading integer of a migration filename for tests.
func ParseVersion(version string) (int, error) {
	prefix, _, _ := strings.Cut(version, "_")
	n, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, fmt.Errorf("migration %q has no numeric prefix", version)
	}
	return n, nil
}
