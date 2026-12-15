// Package pgtest gives each SQL test an isolated Postgres schema. Tests are
// skipped when TEST_DATABASE_URL is unset.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/agentarchdev/agentarch/internal/postgres"
)

// DefaultRuntimeRole is the role SQL tests use for read/append privilege
// checks when TEST_RUNTIME_ROLE is unset.
const DefaultRuntimeRole = "agentarch_runtime"

// Database is an isolated schema on TEST_DATABASE_URL.
type Database struct {
	Schema  string
	Pool    *pgxpool.Pool
	baseURL string
	admin   *pgxpool.Pool
	closed  bool
}

// URL returns TEST_DATABASE_URL or skips the test.
func URL(t *testing.T) string {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if raw == "" {
		t.Skip("TEST_DATABASE_URL is unset; skipping SQL test")
	}
	return raw
}

// RuntimeRole returns TEST_RUNTIME_ROLE or the default runtime role.
func RuntimeRole() string {
	if raw := strings.TrimSpace(os.Getenv("TEST_RUNTIME_ROLE")); raw != "" {
		return raw
	}
	return DefaultRuntimeRole
}

// New creates a fresh schema and a pool whose connections use it as
// search_path. The schema is dropped when the test finishes.
func New(t *testing.T) *Database {
	t.Helper()
	baseURL := URL(t)
	ctx := context.Background()
	admin, err := postgres.Open(ctx, baseURL)
	if err != nil {
		t.Fatalf("open TEST_DATABASE_URL: %v", err)
	}
	name := "agentarch_test_" + randomSuffix(t)
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+quoted); err != nil {
		admin.Close()
		t.Fatalf("create test schema: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(baseURL)
	if err != nil {
		admin.Close()
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	cfg.MaxConns = 6
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET search_path TO `+quoted)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		_, _ = admin.Exec(ctx, `DROP SCHEMA `+quoted+` CASCADE`)
		admin.Close()
		t.Fatalf("open schema pool: %v", err)
	}
	db := &Database{Schema: name, Pool: pool, baseURL: baseURL, admin: admin}
	t.Cleanup(func() { db.Close(t) })
	return db
}

// Close drops the schema and closes pools. It is safe to call twice.
func (d *Database) Close(t *testing.T) {
	t.Helper()
	if d.closed {
		return
	}
	d.closed = true
	if d.Pool != nil {
		d.Pool.Close()
	}
	if d.admin != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _ = d.admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+pgx.Identifier{d.Schema}.Sanitize()+` CASCADE`)
		cancel()
		d.admin.Close()
	}
}

// Migrate applies migrations and runtime grants to the isolated schema. It
// creates the runtime role if the migration connection may do so.
func (d *Database) Migrate(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := postgres.Apply(ctx, d.Pool); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	role := RuntimeRole()
	if err := ensureRole(ctx, d.admin, role); err != nil {
		t.Fatalf("ensure runtime role %q: %v", role, err)
	}
	if err := postgres.GrantRuntime(ctx, d.Pool, role); err != nil {
		t.Fatalf("grant runtime role %q: %v", role, err)
	}
}

// RuntimePool returns a pool that assumes the runtime role on every
// connection, with the isolated schema first on search_path.
func (d *Database) RuntimePool(t *testing.T, role string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	if err := ensureRole(ctx, d.admin, role); err != nil {
		t.Fatalf("ensure runtime role %q: %v", role, err)
	}
	cfg, err := pgxpool.ParseConfig(d.baseURL)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	cfg.MaxConns = 2
	quotedSchema := pgx.Identifier{d.Schema}.Sanitize()
	quotedRole := pgx.Identifier{role}.Sanitize()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, `SET search_path TO `+quotedSchema); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, `SET ROLE `+quotedRole)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open runtime pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func ensureRole(ctx context.Context, admin *pgxpool.Pool, role string) error {
	if strings.TrimSpace(role) == "" {
		return fmt.Errorf("runtime role is empty")
	}
	var exists bool
	if err := admin.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role,
	).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err := admin.Exec(ctx, `CREATE ROLE `+pgx.Identifier{role}.Sanitize()+` NOLOGIN`)
	return err
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("random schema suffix: %v", err)
	}
	return hex.EncodeToString(buf[:])
}
