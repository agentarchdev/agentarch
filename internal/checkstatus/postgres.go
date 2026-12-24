package checkstatus

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres"
)

// PostgresStore stores check statuses in the control-plane database.
type PostgresStore struct {
	db postgres.DB
}

// NewPostgresStore returns a durable check status store over db.
func NewPostgresStore(db postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// Record inserts or updates one check observation. A retried or older
// observation never overwrites a newer stored observation for the same head
// and check name.
func (s *PostgresStore) Record(ctx context.Context, obs Observation) error {
	if s == nil || s.db == nil {
		return errors.New("checkstatus: database is not configured")
	}
	repository := strings.ToLower(strings.TrimSpace(obs.Repository))
	head := strings.ToLower(strings.TrimSpace(obs.HeadSHA))
	name := strings.TrimSpace(obs.Name)
	if repository == "" || head == "" || name == "" {
		return errors.New("checkstatus: repository, head, and name are required")
	}
	status := strings.ToLower(strings.TrimSpace(obs.Status))
	if status == "" {
		status = "completed"
	}
	conclusion := strings.ToLower(strings.TrimSpace(obs.Conclusion))
	observed := obs.ObservedAt.UTC()
	if observed.IsZero() {
		observed = time.Now().UTC()
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO check_statuses (
			repository, head_sha, name, status, conclusion, app, observed_at, delivery_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (repository, head_sha, name) DO UPDATE SET
			status = EXCLUDED.status,
			conclusion = EXCLUDED.conclusion,
			app = EXCLUDED.app,
			observed_at = EXCLUDED.observed_at,
			delivery_id = EXCLUDED.delivery_id
		WHERE EXCLUDED.observed_at >= check_statuses.observed_at`,
		repository, head, name, status, conclusion,
		strings.TrimSpace(obs.App), observed, strings.TrimSpace(obs.DeliveryID),
	)
	if err != nil {
		return fmt.Errorf("checkstatus: record check: %w", err)
	}
	return nil
}

// List returns all stored checks for one repository and head commit.
func (s *PostgresStore) List(ctx context.Context, repository, headSHA string) ([]Check, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("checkstatus: database is not configured")
	}
	repository = strings.ToLower(strings.TrimSpace(repository))
	head := strings.ToLower(strings.TrimSpace(headSHA))
	if repository == "" || head == "" {
		return nil, errors.New("checkstatus: repository and head are required")
	}
	rows, err := s.db.Query(ctx, `
		SELECT name, status, conclusion, app, observed_at
		FROM check_statuses
		WHERE repository = $1 AND head_sha = $2
		ORDER BY name`,
		repository, head,
	)
	if err != nil {
		return nil, fmt.Errorf("checkstatus: list checks: %w", err)
	}
	defer rows.Close()
	var checks []Check
	for rows.Next() {
		var check Check
		if err := rows.Scan(&check.Name, &check.Status, &check.Conclusion, &check.App, &check.ObservedAt); err != nil {
			return nil, fmt.Errorf("checkstatus: scan check: %w", err)
		}
		checks = append(checks, check)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checkstatus: read checks: %w", err)
	}
	return SortChecks(checks), nil
}
