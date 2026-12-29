package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/agentarchdev/agentarch/internal/postgres"
)

const (
	defaultLeaseTTL              = 30 * time.Second
	defaultReservationLeaseTTL   = 30 * time.Second
	defaultLeasePollInterval     = 25 * time.Millisecond
	defaultReservationPollPeriod = 25 * time.Millisecond
	storeOperationTimeout        = 5 * time.Second
)

// PostgresStoreOptions tunes the cross-replica leases. Zero values use the
// production defaults; tests use shorter leases to exercise takeover.
type PostgresStoreOptions struct {
	// LeaseTTL is how long a create or coding-workspace lease survives
	// without a heartbeat from its owner. A crashed owner's lease is taken
	// over by the next caller after it expires.
	LeaseTTL time.Duration
	// LeaseRenewInterval is how often a held lease is renewed. It must be
	// shorter than LeaseTTL.
	LeaseRenewInterval time.Duration
	// LeasePollInterval is how often a waiter checks for a lease.
	LeasePollInterval time.Duration
	// ReservationLeaseTTL is how long a pending idempotency reservation
	// survives without a heartbeat while the virtual key is minted.
	ReservationLeaseTTL time.Duration
	// ReservationRenewInterval is how often a pending reservation is renewed.
	ReservationRenewInterval time.Duration
	// ReservationPollInterval is how often a new create waits for another
	// store to finish a pending reservation.
	ReservationPollInterval time.Duration
	// OnLeaseError reports a background lease or reservation renewal failure,
	// including a heartbeat that found the lease no longer owned. It is called
	// from the heartbeat goroutine; nil discards the report. The lock key is a
	// database identifier, never virtual-key material.
	OnLeaseError func(lockKey string, err error)
}

func normalizePostgresStoreOptions(opts PostgresStoreOptions) PostgresStoreOptions {
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = defaultLeaseTTL
	}
	if opts.LeaseRenewInterval <= 0 || opts.LeaseRenewInterval >= opts.LeaseTTL {
		opts.LeaseRenewInterval = opts.LeaseTTL / 3
		if opts.LeaseRenewInterval <= 0 {
			opts.LeaseRenewInterval = time.Millisecond
		}
	}
	if opts.LeasePollInterval <= 0 {
		opts.LeasePollInterval = defaultLeasePollInterval
	}
	if opts.ReservationLeaseTTL <= 0 {
		opts.ReservationLeaseTTL = defaultReservationLeaseTTL
	}
	if opts.ReservationRenewInterval <= 0 || opts.ReservationRenewInterval >= opts.ReservationLeaseTTL {
		opts.ReservationRenewInterval = opts.ReservationLeaseTTL / 3
		if opts.ReservationRenewInterval <= 0 {
			opts.ReservationRenewInterval = time.Millisecond
		}
	}
	if opts.ReservationPollInterval <= 0 {
		opts.ReservationPollInterval = defaultReservationPollPeriod
	}
	return opts
}

// PostgresStore is the durable Store shared by API replicas and Temporal
// workers. Run records live in the runs table as JSON payloads, virtual keys
// in run_keys (never read by record queries), idempotency outcomes in
// run_idempotency, and cross-replica create serialization leases in
// run_create_locks.
type PostgresStore struct {
	db   postgres.DB
	opts PostgresStoreOptions
}

func (s *PostgresStore) reportLeaseError(lockKey string, err error) {
	if err == nil || s.opts.OnLeaseError == nil {
		return
	}
	s.opts.OnLeaseError(lockKey, err)
}

var (
	_                  Store           = (*PostgresStore)(nil)
	_                  Projection      = (*PostgresStore)(nil)
	_                  Locker          = (*PostgresStore)(nil)
	_                  CodingRunLister = (*PostgresStore)(nil)
	_                  Lister          = (*PostgresStore)(nil)
	errReservationLost                 = errors.New("runs: idempotency reservation lost")
)

// NewPostgresStore returns a durable store over db with production lease
// defaults. db is normally a *pgxpool.Pool shared by the control plane.
func NewPostgresStore(db postgres.DB) *PostgresStore {
	return NewPostgresStoreWithOptions(db, PostgresStoreOptions{})
}

// NewPostgresStoreWithOptions returns a durable store with explicit lease
// settings; zero fields use production defaults.
func NewPostgresStoreWithOptions(db postgres.DB, opts PostgresStoreOptions) *PostgresStore {
	return &PostgresStore{db: db, opts: normalizePostgresStoreOptions(opts)}
}

// storedRun encodes every Run field, including the fields hidden from the
// public JSON read. The outer fields shadow the embedded Run fields that carry
// json:"-" so the durable record preserves them across a restart.
type storedRun struct {
	Run
	WorkspaceID string          `json:"workspace_id,omitempty"`
	Repository  string          `json:"repository,omitempty"`
	ProjectID   string          `json:"project_id,omitempty"`
	SpecID      string          `json:"spec_id,omitempty"`
	Agent       string          `json:"agent,omitempty"`
	Model       string          `json:"model,omitempty"`
	Definition  AgentConfig     `json:"definition"`
	PlanSummary string          `json:"plan_summary,omitempty"`
	TaskTitles  []string        `json:"task_titles,omitempty"`
	BriefDigest string          `json:"brief_digest,omitempty"`
	TurnReason  string          `json:"turn_reason,omitempty"`
	Branch      string          `json:"branch,omitempty"`
	PRUpdate    bool            `json:"pr_update,omitempty"`
	PRFeedback  *PRFeedback     `json:"pr_feedback,omitempty"`
	Feedback    string          `json:"feedback,omitempty"`
	Queued      *QueuedDispatch `json:"queued,omitempty"`
}

func encodeRun(r Run) ([]byte, error) {
	return json.Marshal(storedRun{
		Run:         r,
		WorkspaceID: r.WorkspaceID,
		Repository:  r.Repository,
		ProjectID:   r.ProjectID,
		SpecID:      r.SpecID,
		Agent:       r.Agent,
		Model:       r.Model,
		Definition:  r.Definition,
		PlanSummary: r.PlanSummary,
		TaskTitles:  r.TaskTitles,
		BriefDigest: r.BriefDigest,
		TurnReason:  r.TurnReason,
		Branch:      r.Branch,
		PRUpdate:    r.PRUpdate,
		PRFeedback:  r.PRFeedback,
		Feedback:    r.Feedback,
		Queued:      r.Queued,
	})
}

func decodeRun(payload []byte) (Run, error) {
	var stored storedRun
	if err := json.Unmarshal(payload, &stored); err != nil {
		return Run{}, err
	}
	r := stored.Run
	r.WorkspaceID = stored.WorkspaceID
	r.Repository = stored.Repository
	r.ProjectID = stored.ProjectID
	r.SpecID = stored.SpecID
	r.Agent = stored.Agent
	r.Model = stored.Model
	r.Definition = stored.Definition
	r.PlanSummary = stored.PlanSummary
	r.TaskTitles = stored.TaskTitles
	r.BriefDigest = stored.BriefDigest
	r.TurnReason = stored.TurnReason
	r.Branch = stored.Branch
	r.PRUpdate = stored.PRUpdate
	r.PRFeedback = stored.PRFeedback
	r.Feedback = stored.Feedback
	r.Queued = stored.Queued
	return r, nil
}

// Create implements Store. A pending reservation row is committed before mint
// is called, so a crash between mint and persistence leaves a durable marker
// that a later create can reclaim after the reservation lease expires. At most
// one caller mints for an Idempotency-Key at a time.
func (s *PostgresStore) Create(
	ctx context.Context,
	r Run,
	idempotencyKey, requestHash string,
	mint func(context.Context) (string, error),
) (Creation, error) {
	if err := ctx.Err(); err != nil {
		return Creation{}, err
	}
	if mint == nil {
		return Creation{}, errors.New("runs: Create requires a mint function")
	}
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
		return s.mintAndPersist(ctx, r, idempotencyKey, reserved.token, workspaceLeaseFromContext(ctx), mint)
	}
}

type reserveOutcome struct {
	creation *Creation
	conflict bool
	retry    bool
	wait     bool
	token    string
}

// reserve makes the idempotency decision in one short transaction. It inserts
// or takes over a pending reservation when this caller may mint, returns the
// stored outcome on replay, or reports conflict/wait.
func (s *PostgresStore) reserve(ctx context.Context, r Run, idempotencyKey, requestHash string) (reserveOutcome, error) {
	token, err := newOwnerToken()
	if err != nil {
		return reserveOutcome{}, err
	}
	var result reserveOutcome
	err = postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"run-idempotency:"+idempotencyKey,
		); err != nil {
			return fmt.Errorf("runs: lock idempotency key: %w", err)
		}
		var (
			existingHash string
			existingRun  string
			state        string
			expired      bool
		)
		err := tx.QueryRow(ctx, `
			SELECT request_hash, run_id, state,
			       (lease_expires_at IS NULL OR lease_expires_at <= now()) AS expired
			FROM run_idempotency
			WHERE idempotency_key = $1
			FOR UPDATE`, idempotencyKey,
		).Scan(&existingHash, &existingRun, &state, &expired)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if _, err := tx.Exec(ctx, `
				INSERT INTO run_idempotency
					(idempotency_key, request_hash, run_id, state, owner_token, lease_expires_at, created_at, updated_at)
				VALUES ($1, $2, $3, 'pending', $4, now() + make_interval(secs => $5::double precision), now(), now())`,
				idempotencyKey, requestHash, r.ID, token, s.opts.ReservationLeaseTTL.Seconds(),
			); err != nil {
				return fmt.Errorf("runs: reserve idempotency key: %w", err)
			}
			result.token = token
			return nil
		case err != nil:
			return fmt.Errorf("runs: read idempotency record: %w", err)
		}
		if state == "complete" {
			if existingHash != requestHash {
				result.conflict = true
				return nil
			}
			storedRun, storedKey, found, err := loadCreationTx(ctx, tx, existingRun)
			if err != nil {
				return err
			}
			if !found {
				// A failed start can leave the idempotency record behind after
				// its run was discarded. Treat it as no outcome so the retry
				// can store a fresh run.
				if _, err := tx.Exec(ctx,
					`DELETE FROM run_idempotency WHERE idempotency_key = $1 AND run_id = $2`,
					idempotencyKey, existingRun,
				); err != nil {
					return fmt.Errorf("runs: remove dangling idempotency record: %w", err)
				}
				result.retry = true
				return nil
			}
			result.creation = &Creation{
				Run: storedRun, Key: storedKey, Replayed: true, Stored: true,
			}
			return nil
		}
		if !expired {
			if existingHash != requestHash {
				result.conflict = true
				return nil
			}
			result.wait = true
			return nil
		}
		// A pending reservation whose lease expired belongs to a crashed or
		// stalled owner. Any new request can reclaim it, including one with a
		// different request body; the old owner's persistence check rejects it.
		if _, err := tx.Exec(ctx, `
			UPDATE run_idempotency
			SET request_hash = $2, run_id = $3, owner_token = $4,
			    lease_expires_at = now() + make_interval(secs => $5::double precision),
			    updated_at = now()
			WHERE idempotency_key = $1 AND state = 'pending'`,
			idempotencyKey, requestHash, r.ID, token, s.opts.ReservationLeaseTTL.Seconds(),
		); err != nil {
			return fmt.Errorf("runs: take over pending reservation: %w", err)
		}
		result.token = token
		return nil
	})
	if err != nil {
		return reserveOutcome{}, err
	}
	return result, nil
}

// mintAndPersist renews the pending reservation while mint runs, then stores
// the run, key, and complete idempotency outcome in one transaction. If the
// reservation was taken over while mint ran, nothing is written.
func (s *PostgresStore) mintAndPersist(
	ctx context.Context,
	r Run,
	idempotencyKey, token string,
	workspaceLease Lease,
	mint func(context.Context) (string, error),
) (Creation, error) {
	stopHeartbeat := s.startReservationHeartbeat(idempotencyKey, token)
	var once sync.Once
	stop := func() { once.Do(stopHeartbeat) }
	defer stop()

	minted, err := mint(ctx)
	if err != nil {
		stop()
		s.releaseReservation(idempotencyKey, token)
		return Creation{}, err
	}
	if minted == "" {
		stop()
		s.releaseReservation(idempotencyKey, token)
		return Creation{}, errors.New("runs: mint returned an empty key")
	}
	if err := ctx.Err(); err != nil {
		stop()
		s.releaseReservation(idempotencyKey, token)
		return Creation{}, err
	}
	stop()

	payload, err := encodeRun(r)
	if err != nil {
		s.releaseReservation(idempotencyKey, token)
		return Creation{}, fmt.Errorf("runs: encode run: %w", err)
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
		if err := checkRunConcurrencyTx(ctx, tx, r); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO runs (run_id, workspace_id, kind, status, payload, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.ID, r.WorkspaceID, r.Definition.Kind, string(r.Status), payload, r.CreatedAt, r.UpdatedAt,
		); err != nil {
			return fmt.Errorf("runs: store run: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO run_keys (run_id, key) VALUES ($1, $2)`, r.ID, minted,
		); err != nil {
			return fmt.Errorf("runs: store run key: %w", err)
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
		// The conditional delete leaves a reservation owned by another store
		// alone; if persistence failed while we still owned it, a retry can
		// proceed immediately instead of waiting for the lease.
		s.releaseReservation(idempotencyKey, token)
		if errors.Is(err, errReservationLost) {
			return Creation{}, errors.New("runs: idempotency reservation was taken over before the run was persisted")
		}
		return Creation{}, err
	}
	return Creation{Run: r, Key: minted, Stored: true}, nil
}

// checkRunConcurrencyTx enforces workspace and repository live-run caps in the
// same transaction that inserts the run row. A transaction-scoped advisory
// lock keyed by workspace serializes admissions for that workspace across API
// replicas, so two creates cannot both see the last free slot.
func checkRunConcurrencyTx(ctx context.Context, tx pgx.Tx, r Run) error {
	limits, ok := concurrencyLimitsFromContext(ctx)
	if !ok {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`,
		"run-concurrency:"+r.WorkspaceID); err != nil {
		return fmt.Errorf("runs: lock workspace concurrency: %w", err)
	}
	kind := strings.TrimSpace(r.Definition.Kind)
	repository := strings.ToLower(strings.TrimSpace(r.Repository))
	var total, nonVerify, repo int
	if err := tx.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE kind <> 'verify'),
		       count(*) FILTER (WHERE lower(COALESCE(payload->>'repository', '')) = $2)
		FROM runs
		WHERE workspace_id = $1
		  AND status IN ('pending', 'running', 'waiting_for_approval')`,
		r.WorkspaceID, repository,
	).Scan(&total, &nonVerify, &repo); err != nil {
		return fmt.Errorf("runs: count live runs: %w", err)
	}
	if limits.MaxRuns > 0 {
		if kind == "verify" {
			if total >= limits.MaxRuns {
				return &ConcurrencyLimitError{
					Scope: ConcurrencyScopeWorkspace, Live: total, Limit: limits.MaxRuns,
					Reserved: limits.ReservedVerifyRuns, Kind: kind,
				}
			}
		} else {
			limit := limits.MaxRuns - limits.ReservedVerifyRuns
			if limit <= 0 || nonVerify >= limit {
				return &ConcurrencyLimitError{
					Scope: ConcurrencyScopeWorkspace, Live: nonVerify, Limit: limit,
					Reserved: limits.ReservedVerifyRuns, Kind: kind,
				}
			}
		}
	}
	if limits.MaxRunsPerRepository > 0 && repository != "" && repo >= limits.MaxRunsPerRepository {
		return &ConcurrencyLimitError{
			Scope: ConcurrencyScopeRepository, Live: repo, Limit: limits.MaxRunsPerRepository,
			Kind: kind,
		}
	}
	return nil
}

// validateWorkspaceLeaseTx fences a coding-run persistence transaction on the
// workspace lease row. It locks the row so a takeover cannot commit between
// the check and the run insert, and it rejects an owner token or expiry that
// no longer belongs to the lease carried by the request.
func validateWorkspaceLeaseTx(ctx context.Context, tx pgx.Tx, workspaceID string, lease Lease) error {
	if lease == nil {
		return nil
	}
	var (
		owner  string
		active bool
	)
	err := tx.QueryRow(ctx, `
		SELECT owner_token, (expires_at > now())
		FROM run_create_locks
		WHERE lock_key = $1
		FOR UPDATE`, "workspace-coding:"+workspaceID,
	).Scan(&owner, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: workspace coding lease is no longer held", ErrLeaseLost)
	}
	if err != nil {
		return fmt.Errorf("runs: validate workspace coding lease: %w", err)
	}
	if owner != lease.FencingToken() || !active {
		return fmt.Errorf("%w: workspace coding lease belongs to another owner or expired", ErrLeaseLost)
	}
	return nil
}

func (s *PostgresStore) startReservationHeartbeat(idempotencyKey, token string) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(s.opts.ReservationRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), storeOperationTimeout)
				tag, err := s.db.Exec(ctx, `
					UPDATE run_idempotency
					SET lease_expires_at = now() + make_interval(secs => $3::double precision),
					    updated_at = now()
					WHERE idempotency_key = $1 AND state = 'pending' AND owner_token = $2`,
					idempotencyKey, token, s.opts.ReservationLeaseTTL.Seconds(),
				)
				cancel()
				select {
				case <-stop:
					return
				default:
				}
				if err != nil {
					s.reportLeaseError("reservation:"+idempotencyKey, err)
				} else if tag.RowsAffected() == 0 {
					s.reportLeaseError("reservation:"+idempotencyKey, ErrLeaseLost)
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func (s *PostgresStore) releaseReservation(idempotencyKey, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), storeOperationTimeout)
	defer cancel()
	_, _ = s.db.Exec(ctx, `
		DELETE FROM run_idempotency
		WHERE idempotency_key = $1 AND state = 'pending' AND owner_token = $2`,
		idempotencyKey, token,
	)
}

// Replay implements Store. A live pending reservation is not an outcome yet:
// an identical hash reports no stored creation, and a different hash is a
// conflict. An expired pending reservation is abandoned and is removed for any
// hash so a new request can claim the key.
func (s *PostgresStore) Replay(ctx context.Context, idempotencyKey, requestHash string) (Creation, bool, error) {
	if err := ctx.Err(); err != nil {
		return Creation{}, false, err
	}
	var (
		creation Creation
		found    bool
	)
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"run-idempotency:"+idempotencyKey,
		); err != nil {
			return fmt.Errorf("runs: lock idempotency key: %w", err)
		}
		var (
			existingHash string
			existingRun  string
			state        string
			expired      bool
		)
		err := tx.QueryRow(ctx, `
			SELECT request_hash, run_id, state,
			       (lease_expires_at IS NULL OR lease_expires_at <= now())
			FROM run_idempotency
			WHERE idempotency_key = $1
			FOR UPDATE`, idempotencyKey,
		).Scan(&existingHash, &existingRun, &state, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("runs: read idempotency record: %w", err)
		}
		if state == "complete" {
			if existingHash != requestHash {
				return ErrIdempotencyConflict
			}
			storedRun, storedKey, ok, err := loadCreationTx(ctx, tx, existingRun)
			if err != nil {
				return err
			}
			if !ok {
				if _, err := tx.Exec(ctx,
					`DELETE FROM run_idempotency WHERE idempotency_key = $1 AND run_id = $2`,
					idempotencyKey, existingRun,
				); err != nil {
					return fmt.Errorf("runs: remove dangling idempotency record: %w", err)
				}
				return nil
			}
			creation = Creation{Run: storedRun, Key: storedKey, Replayed: true, Stored: true}
			found = true
			return nil
		}
		if !expired {
			if existingHash != requestHash {
				return ErrIdempotencyConflict
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM run_idempotency
			WHERE idempotency_key = $1 AND state = 'pending'
			  AND (lease_expires_at IS NULL OR lease_expires_at <= now())`,
			idempotencyKey,
		); err != nil {
			return fmt.Errorf("runs: remove expired pending reservation: %w", err)
		}
		return nil
	})
	if err != nil {
		return Creation{}, false, err
	}
	return creation, found, nil
}

func loadCreationTx(ctx context.Context, q postgres.Querier, runID string) (Run, string, bool, error) {
	var payload []byte
	err := q.QueryRow(ctx, `SELECT payload FROM runs WHERE run_id = $1`, runID).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, "", false, nil
	}
	if err != nil {
		return Run{}, "", false, fmt.Errorf("runs: read stored run: %w", err)
	}
	run, err := decodeRun(payload)
	if err != nil {
		return Run{}, "", false, fmt.Errorf("runs: decode stored run: %w", err)
	}
	var key string
	err = q.QueryRow(ctx, `SELECT key FROM run_keys WHERE run_id = $1`, runID).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		if run.Status == StatusQueued {
			return run, "", true, nil
		}
		return Run{}, "", false, fmt.Errorf("runs: run %s has no key record", runID)
	}
	if err != nil {
		return Run{}, "", false, fmt.Errorf("runs: read run key: %w", err)
	}
	return run, key, true, nil
}

// Get implements Store and Projection. It never selects the virtual key.
func (s *PostgresStore) Get(ctx context.Context, id string) (Run, error) {
	var payload []byte
	err := s.db.QueryRow(ctx, `SELECT payload FROM runs WHERE run_id = $1`, id).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	if err != nil {
		return Run{}, fmt.Errorf("runs: read run: %w", err)
	}
	run, err := decodeRun(payload)
	if err != nil {
		return Run{}, fmt.Errorf("runs: decode run: %w", err)
	}
	return run, nil
}

// All implements Store. It never selects virtual keys.
func (s *PostgresStore) All(ctx context.Context) ([]Run, error) {
	return s.listRuns(ctx, `SELECT payload FROM runs ORDER BY created_at, run_id`)
}

// List implements Lister over the indexed run columns with bounded newest-first
// results. Repository and card filters read the JSON payload because those
// fields are not separate columns.
func (s *PostgresStore) List(ctx context.Context, filter ListFilter) ([]Run, error) {
	query := `SELECT payload FROM runs WHERE 1 = 1`
	var args []any
	add := func(condition string, value any) {
		args = append(args, value)
		query += fmt.Sprintf(" AND %s $%d", condition, len(args))
	}
	if value := strings.TrimSpace(filter.WorkspaceID); value != "" {
		add("workspace_id =", value)
	}
	if filter.Status != "" {
		add("status =", string(filter.Status))
	}
	if value := strings.TrimSpace(filter.Kind); value != "" {
		add("kind =", value)
	}
	if value := strings.ToLower(strings.TrimSpace(filter.Repository)); value != "" {
		add("lower(payload->>'repository') =", value)
	}
	if value := strings.TrimSpace(filter.CardKey); value != "" {
		add("('card-' || workspace_id || '-' || COALESCE(payload->>'project_id', '') || '-' || COALESCE(payload->>'spec_id', '')) =", value)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY created_at DESC, run_id ASC LIMIT $%d", len(args))
	return s.listRuns(ctx, query, args...)
}

// CodingRuns implements CodingRunLister. It returns only the stored coding runs
// for one workspace.
func (s *PostgresStore) CodingRuns(ctx context.Context, workspaceID string) ([]Run, error) {
	return s.listRuns(ctx,
		`SELECT payload FROM runs WHERE workspace_id = $1 AND kind = $2 ORDER BY created_at, run_id`,
		workspaceID, "coding",
	)
}

// RecentCardStageRuns returns terminal runs that served a card stage (not a
// child task) and changed in [since, until). The card reconciler reads this
// bounded list to heal a missed board delivery.
func (s *PostgresStore) RecentCardStageRuns(ctx context.Context, since, until time.Time) ([]Run, error) {
	return s.listRuns(ctx, `
		SELECT payload FROM runs
		WHERE updated_at >= $1 AND updated_at < $2
		  AND status IN ('succeeded', 'failed', 'canceled', 'budget_exhausted')
		  AND COALESCE(payload->>'stage', '') <> ''
		  AND COALESCE(payload->>'parent', '') = ''
		  AND payload ? 'external_ref'
		ORDER BY updated_at, run_id`,
		since, until,
	)
}

func (s *PostgresStore) listRuns(ctx context.Context, query string, args ...any) ([]Run, error) {
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("runs: list runs: %w", err)
	}
	defer rows.Close()
	var all []Run
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, fmt.Errorf("runs: scan run: %w", err)
		}
		run, err := decodeRun(payload)
		if err != nil {
			return nil, fmt.Errorf("runs: decode run: %w", err)
		}
		all = append(all, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("runs: read runs: %w", err)
	}
	return all, nil
}

// Update implements Store.
func (s *PostgresStore) Update(ctx context.Context, r Run) error {
	payload, err := encodeRun(r)
	if err != nil {
		return fmt.Errorf("runs: encode run: %w", err)
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE runs
		SET workspace_id = $2, kind = $3, status = $4, payload = $5, created_at = $6, updated_at = $7
		WHERE run_id = $1`,
		r.ID, r.WorkspaceID, r.Definition.Kind, string(r.Status), payload, r.CreatedAt, r.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("runs: update run: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Key implements Store.
func (s *PostgresStore) Key(ctx context.Context, id string) (string, error) {
	var key string
	err := s.db.QueryRow(ctx, `SELECT key FROM run_keys WHERE run_id = $1`, id).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("runs: read run key: %w", err)
	}
	return key, nil
}

// Discard implements Store. It removes the run, its key (by cascade), and the
// idempotency record only when that record names this run. It is safe to call
// for a run that is already gone.
func (s *PostgresStore) Discard(ctx context.Context, id, idempotencyKey string) error {
	return postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM run_idempotency WHERE idempotency_key = $1 AND run_id = $2`,
			idempotencyKey, id,
		); err != nil {
			return fmt.Errorf("runs: remove idempotency record: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM runs WHERE run_id = $1`, id); err != nil {
			return fmt.Errorf("runs: delete run: %w", err)
		}
		return nil
	})
}

// ReleaseIdempotency implements Store. The run and its key stay discoverable;
// only the idempotency outcome naming this run is removed.
func (s *PostgresStore) ReleaseIdempotency(ctx context.Context, id, idempotencyKey string) error {
	_, err := s.db.Exec(ctx,
		`DELETE FROM run_idempotency WHERE idempotency_key = $1 AND run_id = $2`,
		idempotencyKey, id,
	)
	if err != nil {
		return fmt.Errorf("runs: release idempotency record: %w", err)
	}
	return nil
}

// LockCreate implements Locker.
func (s *PostgresStore) LockCreate(ctx context.Context, idempotencyKey string) (Lease, error) {
	return s.acquireLease(ctx, "create:"+idempotencyKey)
}

// LockWorkspaceCoding implements Locker.
func (s *PostgresStore) LockWorkspaceCoding(ctx context.Context, workspaceID string) (Lease, error) {
	return s.acquireLease(ctx, "workspace-coding:"+workspaceID)
}

// acquireLease takes a database lease in run_create_locks. The lease is
// renewed in the background while held; release deletes it and renewals stop
// once the process is gone, so another replica can take over after LeaseTTL.
func (s *PostgresStore) acquireLease(ctx context.Context, lockKey string) (Lease, error) {
	token, err := newOwnerToken()
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var owner string
		err := s.db.QueryRow(ctx, `
			INSERT INTO run_create_locks (lock_key, owner_token, expires_at, updated_at)
			VALUES ($1, $2, now() + make_interval(secs => $3::double precision), now())
			ON CONFLICT (lock_key) DO UPDATE
			SET owner_token = EXCLUDED.owner_token,
			    expires_at = EXCLUDED.expires_at,
			    updated_at = now()
			WHERE run_create_locks.expires_at <= now()
			RETURNING owner_token`,
			lockKey, token, s.opts.LeaseTTL.Seconds(),
		).Scan(&owner)
		if err == nil && owner == token {
			lease := &postgresLease{
				store:   s,
				lockKey: lockKey,
				token:   token,
				stop:    make(chan struct{}),
				done:    make(chan struct{}),
			}
			go lease.heartbeat()
			return lease, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("runs: acquire create lock: %w", err)
		}
		if err := waitForPoll(ctx, s.opts.LeasePollInterval); err != nil {
			return nil, err
		}
	}
}

type postgresLease struct {
	store   *PostgresStore
	lockKey string
	token   string
	stop    chan struct{}
	done    chan struct{}

	releaseOnce sync.Once
	mu          sync.Mutex
	lost        bool
	lastErr     error
}

func (l *postgresLease) FencingToken() string { return l.token }

// Validate renews and verifies the lease in one statement. A row that is
// missing, owned by another token, or already expired is ErrLeaseLost.
func (l *postgresLease) Validate(ctx context.Context) error {
	l.mu.Lock()
	lost, lastErr := l.lost, l.lastErr
	l.mu.Unlock()
	if lost {
		if lastErr != nil && !errors.Is(lastErr, ErrLeaseLost) {
			return fmt.Errorf("%w: %v", ErrLeaseLost, lastErr)
		}
		return ErrLeaseLost
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tag, err := l.store.db.Exec(ctx, `
		UPDATE run_create_locks
		SET expires_at = now() + make_interval(secs => $3::double precision),
		    updated_at = now()
		WHERE lock_key = $1 AND owner_token = $2 AND expires_at > now()`,
		l.lockKey, l.token, l.store.opts.LeaseTTL.Seconds(),
	)
	if err != nil {
		return fmt.Errorf("runs: validate creation lease: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

func (l *postgresLease) Release() {
	l.releaseOnce.Do(func() {
		close(l.stop)
		<-l.done
		l.mu.Lock()
		l.lost = true
		l.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), storeOperationTimeout)
		defer cancel()
		if _, err := l.store.db.Exec(ctx,
			`DELETE FROM run_create_locks WHERE lock_key = $1 AND owner_token = $2`,
			l.lockKey, l.token,
		); err != nil {
			l.store.reportLeaseError(l.lockKey, err)
		}
	})
}

func (l *postgresLease) heartbeat() {
	defer close(l.done)
	ticker := time.NewTicker(l.store.opts.LeaseRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), storeOperationTimeout)
			tag, err := l.store.db.Exec(ctx, `
				UPDATE run_create_locks
				SET expires_at = now() + make_interval(secs => $3::double precision),
				    updated_at = now()
				WHERE lock_key = $1 AND owner_token = $2 AND expires_at > now()`,
				l.lockKey, l.token, l.store.opts.LeaseTTL.Seconds(),
			)
			cancel()
			if err != nil {
				l.recordHeartbeatError(err)
				continue
			}
			if tag.RowsAffected() == 0 {
				if l.markLost() {
					l.store.reportLeaseError(l.lockKey, ErrLeaseLost)
				}
				return
			}
			l.mu.Lock()
			l.lastErr = nil
			l.mu.Unlock()
		}
	}
}

func (l *postgresLease) recordHeartbeatError(err error) {
	l.mu.Lock()
	l.lastErr = err
	l.mu.Unlock()
	l.store.reportLeaseError(l.lockKey, err)
}

func (l *postgresLease) markLost() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lost {
		return false
	}
	l.lost = true
	l.lastErr = ErrLeaseLost
	return true
}

func newOwnerToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("runs: create lease token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func waitForPoll(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
