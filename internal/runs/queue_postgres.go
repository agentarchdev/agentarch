package runs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/agentarchdev/agentarch/internal/postgres"
)

// Queue implements QueueStore for the durable Postgres store. It follows the
// same reservation protocol as Create so a concurrent create on the same
// idempotency key can never be mistaken for a completed queue outcome.
func (s *PostgresStore) Queue(
	ctx context.Context, r Run, idempotencyKey, requestHash string,
) (Creation, error) {
	if err := ctx.Err(); err != nil {
		return Creation{}, err
	}
	r.Status = StatusQueued
	for {
		if err := ctx.Err(); err != nil {
			return Creation{}, err
		}
		reserved, err := s.reserve(ctx, r, idempotencyKey, requestHash)
		if err != nil {
			return Creation{}, err
		}
		switch {
		case reserved.creation != nil:
			return *reserved.creation, nil
		case reserved.conflict:
			return Creation{}, ErrIdempotencyConflict
		case reserved.retry:
			continue
		case reserved.wait:
			if err := waitForPoll(ctx, s.opts.ReservationPollInterval); err != nil {
				return Creation{}, err
			}
			continue
		}
		return s.persistQueued(ctx, r, idempotencyKey, reserved.token, workspaceLeaseFromContext(ctx))
	}
}

func (s *PostgresStore) persistQueued(
	ctx context.Context,
	r Run,
	idempotencyKey, token string,
	workspaceLease Lease,
) (Creation, error) {
	payload, err := encodeRun(r)
	if err != nil {
		return Creation{}, fmt.Errorf("runs: encode queued run: %w", err)
	}
	err = postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var state, owner string
		err := tx.QueryRow(ctx, `
			SELECT state, COALESCE(owner_token, '')
			FROM run_idempotency
			WHERE idempotency_key = $1
			FOR UPDATE`, idempotencyKey,
		).Scan(&state, &owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return errReservationLost
		}
		if err != nil {
			return fmt.Errorf("runs: read pending reservation: %w", err)
		}
		if state != "pending" || owner != token {
			return errReservationLost
		}
		if err := validateWorkspaceLeaseTx(ctx, tx, r.WorkspaceID, workspaceLease); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO runs (run_id, workspace_id, kind, status, payload, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.ID, r.WorkspaceID, r.Definition.Kind, string(r.Status), payload, r.CreatedAt, r.UpdatedAt,
		); err != nil {
			return fmt.Errorf("runs: store queued run: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE run_idempotency
			SET state = 'complete', owner_token = NULL, lease_expires_at = NULL, updated_at = now()
			WHERE idempotency_key = $1 AND run_id = $2`,
			idempotencyKey, r.ID,
		); err != nil {
			return fmt.Errorf("runs: complete idempotency record: %w", err)
		}
		return nil
	})
	if err != nil {
		s.releaseReservation(idempotencyKey, token)
		if errors.Is(err, errReservationLost) {
			return Creation{}, errors.New("runs: idempotency reservation was taken over before the run was persisted")
		}
		return Creation{}, err
	}
	return Creation{Run: r, Stored: true}, nil
}

// ListQueued implements QueueStore.
func (s *PostgresStore) ListQueued(ctx context.Context) ([]Run, error) {
	return s.listRuns(ctx, `SELECT payload FROM runs WHERE status = $1 ORDER BY created_at, run_id`, string(StatusQueued))
}

// AdmitQueued implements QueueStore.
func (s *PostgresStore) AdmitQueued(
	ctx context.Context, runID string, limits ConcurrencyLimits,
) (bool, error) {
	if !limits.Enabled() {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	limitsCtx := WithConcurrencyLimits(context.Background(), limits)
	var admitted bool
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var payload []byte
		err := tx.QueryRow(ctx, `SELECT payload FROM runs WHERE run_id = $1`, runID).Scan(&payload)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("runs: read queued run: %w", err)
		}
		run, err := decodeRun(payload)
		if err != nil {
			return fmt.Errorf("runs: decode queued run: %w", err)
		}
		if run.Status != StatusQueued {
			return nil
		}
		err = checkRunConcurrencyTx(limitsCtx, tx, run)
		var limitErr *ConcurrencyLimitError
		if errors.As(err, &limitErr) {
			return nil
		}
		if err != nil {
			return err
		}
		admitted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return admitted, nil
}

// StartQueued implements QueueStore.
func (s *PostgresStore) StartQueued(
	ctx context.Context, runID, key string, limits ConcurrencyLimits, now time.Time,
) (Run, bool, error) {
	if strings.TrimSpace(key) == "" {
		return Run{}, false, errors.New("runs: queued dispatch requires a key")
	}
	limitsCtx := WithConcurrencyLimits(context.Background(), limits)
	var (
		updated Run
		started bool
	)
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var payload []byte
		err := tx.QueryRow(ctx, `SELECT payload FROM runs WHERE run_id = $1 FOR UPDATE`, runID).Scan(&payload)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("runs: read queued run: %w", err)
		}
		run, err := decodeRun(payload)
		if err != nil {
			return fmt.Errorf("runs: decode queued run: %w", err)
		}
		if run.Status != StatusQueued {
			return nil
		}
		if err := checkRunConcurrencyTx(limitsCtx, tx, run); err != nil {
			var limitErr *ConcurrencyLimitError
			if errors.As(err, &limitErr) {
				return nil
			}
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO run_keys (run_id, key) VALUES ($1, $2)`, runID, key); err != nil {
			return fmt.Errorf("runs: store queued run key: %w", err)
		}
		run.Status = StatusPending
		run.UpdatedAt = now.UTC()
		run.Queued = nil
		encoded, err := encodeRun(run)
		if err != nil {
			return fmt.Errorf("runs: encode started queued run: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE runs SET status = $2, payload = $3, updated_at = $4
			WHERE run_id = $1`,
			runID, string(run.Status), encoded, run.UpdatedAt,
		); err != nil {
			return fmt.Errorf("runs: update queued run: %w", err)
		}
		updated = run
		started = true
		return nil
	})
	if err != nil {
		return Run{}, false, err
	}
	return updated, started, nil
}
