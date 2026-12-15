// Command migrate applies the control-plane Postgres migrations and grants the
// runtime role its privileges.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/config"
	"github.com/agentarchdev/agentarch/internal/postgres"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	defaultURL, err := config.MigrationDatabaseURL()
	if err != nil {
		return err
	}
	if defaultURL == "" {
		defaultURL, err = config.DatabaseURL()
		if err != nil {
			return err
		}
	}
	defaultRole, err := config.DatabaseRuntimeRole()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("migrate", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	databaseURL := flags.String("database-url", defaultURL, "migration database URL (default MIGRATION_DATABASE_URL, then DATABASE_URL)")
	runtimeRole := flags.String("runtime-role", defaultRole, "role to grant runtime privileges")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*databaseURL) == "" {
		return errors.New("--database-url, MIGRATION_DATABASE_URL, or DATABASE_URL is required")
	}
	if strings.TrimSpace(*runtimeRole) == "" {
		return errors.New("--runtime-role or DATABASE_RUNTIME_ROLE is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := postgres.Open(ctx, *databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := postgres.Apply(ctx, pool); err != nil {
		return err
	}
	if err := postgres.GrantRuntime(ctx, pool, *runtimeRole); err != nil {
		return err
	}
	fmt.Println("migrations applied")
	return nil
}
