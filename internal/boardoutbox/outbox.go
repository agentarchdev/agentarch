// Package boardoutbox batches and paces outbound board writes.
//
// A move or comment is written to Postgres first and executed by one worker
// per process, which coalesces pending moves for a card, deduplicates comments
// by their marker, and applies a per-workspace token bucket with exponential
// backoff on failure. The adapter still performs every confirmation read-back;
// the outbox only decides when and how often GitHub is called.
package boardoutbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/agentarchdev/agentarch/internal/board"
)

const (
	// KindMove and KindComment are the two write jobs the outbox supports.
	KindMove    = "move"
	KindComment = "comment"

	statePending  = "pending"
	stateInflight = "inflight"
	stateDone     = "done"
	stateFailed   = "failed"

	defaultMaxAttempts = 5
	defaultLease       = 2 * time.Minute
	defaultJobTimeout  = 60 * time.Second
	defaultPoll        = 100 * time.Millisecond
)

// Error codes persist enough of a board error to rebuild its sentinel in the
// workflow process that is waiting for the result.
const (
	codeError        = ""
	codeAccessDenied = "access_denied"
	codeColumnAbsent = "column_absent"
	codeItemAbsent   = "item_absent"
	codeUnconfirmed  = "unconfirmed"
	codeRateLimited  = "rate_limited"
)

// Job is one claimed outbox row.
type Job struct {
	ID          int64
	Workspace   string
	Provider    string
	Project     string
	Item        string
	Kind        string
	Payload     []byte
	Attempts    int
	MaxAttempts int
}

// Queue is the storage seam the board wrapper and worker share.
type Queue interface {
	EnqueueMove(ctx context.Context, workspace, provider string, ref board.ItemRef, column string) (int64, error)
	EnqueueComment(ctx context.Context, workspace, provider string, ref board.ItemRef, body, marker string) (int64, error)
	Wait(ctx context.Context, id int64) error
}

// Store is the worker's storage seam. *Postgres implements both Queue and
// Store.
type Store interface {
	ClaimDue(ctx context.Context, limit int, lease time.Duration) ([]Job, error)
	Complete(ctx context.Context, id int64) error
	Retry(ctx context.Context, id int64, code, message string, retryIn time.Duration, terminal bool) error
	Release(ctx context.Context, id int64, retryIn time.Duration) error
}

// Postgres is the durable outbox queue.
type Postgres struct {
	db           *pgxpool.Pool
	pollInterval time.Duration
	now          func() time.Time
}

// NewPostgres returns a Postgres-backed queue.
func NewPostgres(pool *pgxpool.Pool) *Postgres {
	return &Postgres{db: pool, pollInterval: defaultPoll, now: time.Now}
}

func newKey(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s:%d", prefix, time.Now().UnixNano())
	}
	return prefix + ":" + hex.EncodeToString(raw[:])
}

// EnqueueMove stores a move, replacing an older pending move for the same
// card so only the latest column reaches GitHub.
func (q *Postgres) EnqueueMove(
	ctx context.Context, workspace, provider string, ref board.ItemRef, column string,
) (int64, error) {
	payload, err := json.Marshal(map[string]string{"column": column})
	if err != nil {
		return 0, fmt.Errorf("board outbox: encode move: %w", err)
	}
	var id int64
	err = q.db.QueryRow(ctx, `
		INSERT INTO board_outbox (workspace, provider, project, item, kind, idempotency_key, payload)
		VALUES ($1, $2, $3, $4, 'move', $5, $6)
		ON CONFLICT (workspace, provider, project, item) WHERE kind = 'move' AND state = 'pending'
		DO UPDATE SET payload = EXCLUDED.payload,
			idempotency_key = EXCLUDED.idempotency_key,
			updated_at = now()
		RETURNING id`,
		workspace, provider, ref.Board, ref.Item, newKey("move"), payload,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("board outbox: enqueue move: %w", err)
	}
	return id, nil
}

// EnqueueComment stores a comment keyed by its idempotency marker. A retry
// with the same marker reuses the existing job; a transient terminal failure
// is reopened so a later workflow retry can try again.
func (q *Postgres) EnqueueComment(
	ctx context.Context, workspace, provider string, ref board.ItemRef, body, marker string,
) (int64, error) {
	payload, err := json.Marshal(map[string]string{"body": body, "marker": marker})
	if err != nil {
		return 0, fmt.Errorf("board outbox: encode comment: %w", err)
	}
	keyMarker := strings.TrimSpace(marker)
	if keyMarker == "" {
		sum := sha256.Sum256([]byte(body))
		keyMarker = "body:" + hex.EncodeToString(sum[:])
	}
	key := strings.Join([]string{"comment", workspace, provider, ref.Board, ref.Item, keyMarker}, ":")
	var id int64
	err = q.db.QueryRow(ctx, `
		INSERT INTO board_outbox (workspace, provider, project, item, kind, idempotency_key, payload)
		VALUES ($1, $2, $3, $4, 'comment', $5, $6)
		ON CONFLICT (idempotency_key) DO UPDATE SET
			state = CASE
				WHEN board_outbox.state = 'failed'
					AND board_outbox.error_code NOT IN ('access_denied', 'column_absent', 'item_absent')
				THEN 'pending' ELSE board_outbox.state END,
			attempts = CASE
				WHEN board_outbox.state = 'failed'
					AND board_outbox.error_code NOT IN ('access_denied', 'column_absent', 'item_absent')
				THEN 0 ELSE board_outbox.attempts END,
			next_attempt_at = CASE
				WHEN board_outbox.state = 'failed'
					AND board_outbox.error_code NOT IN ('access_denied', 'column_absent', 'item_absent')
				THEN now() ELSE board_outbox.next_attempt_at END,
			last_error = CASE
				WHEN board_outbox.state = 'failed'
					AND board_outbox.error_code NOT IN ('access_denied', 'column_absent', 'item_absent')
				THEN '' ELSE board_outbox.last_error END,
			lease_until = CASE
				WHEN board_outbox.state = 'failed'
					AND board_outbox.error_code NOT IN ('access_denied', 'column_absent', 'item_absent')
				THEN NULL ELSE board_outbox.lease_until END,
			updated_at = now()
		RETURNING id`,
		workspace, provider, ref.Board, ref.Item, key, payload,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("board outbox: enqueue comment: %w", err)
	}
	return id, nil
}

// Wait polls until the job reaches a terminal state or ctx ends.
func (q *Postgres) Wait(ctx context.Context, id int64) error {
	interval := q.pollInterval
	if interval <= 0 {
		interval = defaultPoll
	}
	for {
		var state, code, lastError string
		err := q.db.QueryRow(ctx,
			`SELECT state, error_code, last_error FROM board_outbox WHERE id = $1`, id,
		).Scan(&state, &code, &lastError)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("board outbox: job %d not found", id)
			}
			return fmt.Errorf("board outbox: read job %d: %w", id, err)
		}
		switch state {
		case stateDone:
			return nil
		case stateFailed:
			return decodeError(code, lastError)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// ClaimDue leases due pending jobs and jobs whose worker lease expired.
func (q *Postgres) ClaimDue(ctx context.Context, limit int, lease time.Duration) ([]Job, error) {
	if limit <= 0 {
		limit = 1
	}
	if lease <= 0 {
		lease = defaultLease
	}
	rows, err := q.db.Query(ctx, `
		WITH due AS (
			SELECT id FROM board_outbox
			WHERE (state = 'pending' AND next_attempt_at <= now())
			   OR (state = 'inflight' AND lease_until <= now())
			ORDER BY next_attempt_at, id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE board_outbox AS job
		SET state = 'inflight',
			attempts = job.attempts + 1,
			lease_until = now() + ($2::double precision * interval '1 second'),
			updated_at = now()
		FROM due
		WHERE job.id = due.id
		RETURNING job.id, job.workspace, job.provider, job.project, job.item,
			job.kind, job.payload, job.attempts, job.max_attempts`,
		limit, lease.Seconds(),
	)
	if err != nil {
		return nil, fmt.Errorf("board outbox: claim due jobs: %w", err)
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(
			&job.ID, &job.Workspace, &job.Provider, &job.Project, &job.Item,
			&job.Kind, &job.Payload, &job.Attempts, &job.MaxAttempts,
		); err != nil {
			return nil, fmt.Errorf("board outbox: scan job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("board outbox: read claimed jobs: %w", err)
	}
	return jobs, nil
}

// Complete marks a job done.
func (q *Postgres) Complete(ctx context.Context, id int64) error {
	_, err := q.db.Exec(ctx, `
		UPDATE board_outbox
		SET state = 'done', lease_until = NULL, error_code = '', last_error = '', updated_at = now()
		WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("board outbox: complete job %d: %w", id, err)
	}
	return nil
}

// Retry either returns a job to the queue after retryIn or marks it failed
// when terminal is true.
func (q *Postgres) Retry(
	ctx context.Context, id int64, code, message string, retryIn time.Duration, terminal bool,
) error {
	state := statePending
	if terminal {
		state = stateFailed
	}
	if retryIn < 0 {
		retryIn = 0
	}
	_, err := q.db.Exec(ctx, `
		UPDATE board_outbox
		SET state = $2, lease_until = NULL, error_code = $3, last_error = $4,
			next_attempt_at = now() + ($5::double precision * interval '1 second'), updated_at = now()
		WHERE id = $1`,
		id, state, code, message, retryIn.Seconds())
	if err != nil {
		return fmt.Errorf("board outbox: retry job %d: %w", id, err)
	}
	return nil
}

// Release returns a claimed job to pending without counting the attempt.
func (q *Postgres) Release(ctx context.Context, id int64, retryIn time.Duration) error {
	if retryIn < 0 {
		retryIn = 0
	}
	_, err := q.db.Exec(ctx, `
		UPDATE board_outbox
		SET state = 'pending', attempts = GREATEST(attempts - 1, 0), lease_until = NULL,
			next_attempt_at = now() + ($2::double precision * interval '1 second'), updated_at = now()
		WHERE id = $1`, id, retryIn.Seconds())
	if err != nil {
		return fmt.Errorf("board outbox: release job %d: %w", id, err)
	}
	return nil
}

func encodeError(err error) (string, string) {
	switch {
	case errors.Is(err, board.ErrAccessDenied):
		return codeAccessDenied, err.Error()
	case errors.Is(err, board.ErrColumnAbsent):
		return codeColumnAbsent, err.Error()
	case errors.Is(err, board.ErrItemAbsent):
		return codeItemAbsent, err.Error()
	case errors.Is(err, board.ErrUnconfirmed):
		return codeUnconfirmed, err.Error()
	default:
		var limited *board.RateLimitError
		if errors.As(err, &limited) {
			return codeRateLimited, err.Error()
		}
		return codeError, err.Error()
	}
}

func decodeError(code, message string) error {
	var sentinel error
	switch code {
	case codeAccessDenied:
		sentinel = board.ErrAccessDenied
	case codeColumnAbsent:
		sentinel = board.ErrColumnAbsent
	case codeItemAbsent:
		sentinel = board.ErrItemAbsent
	case codeUnconfirmed:
		sentinel = board.ErrUnconfirmed
	case codeRateLimited:
		return &board.RateLimitError{Message: message}
	}
	if sentinel == nil {
		return errors.New(message)
	}
	return fmt.Errorf("%w: %s", sentinel, message)
}

func permanentCode(code string) bool {
	return code == codeAccessDenied || code == codeColumnAbsent || code == codeItemAbsent
}

// Boards resolves the raw adapter that executes one workspace's job.
type Boards func(ctx context.Context, workspace string) (board.Board, error)

// WorkerOptions tune the outbox worker. Zero values use defaults.
type WorkerOptions struct {
	RatePerSecond float64
	Burst         int
	Lease         time.Duration
	PollInterval  time.Duration
	RetryBase     time.Duration
	RetryMax      time.Duration
	JobTimeout    time.Duration
	Logger        *slog.Logger
}

// Worker drains due outbox jobs.
type Worker struct {
	store  Store
	boards Boards
	opts   WorkerOptions

	mu      sync.Mutex
	buckets map[string]*bucket
	now     func() time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// NewWorker builds a worker with defaults applied.
func NewWorker(store Store, boards Boards, opts WorkerOptions) *Worker {
	if opts.RatePerSecond <= 0 {
		opts.RatePerSecond = 2
	}
	if opts.Burst <= 0 {
		opts.Burst = 5
	}
	if opts.Lease <= 0 {
		opts.Lease = defaultLease
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 500 * time.Millisecond
	}
	if opts.RetryBase <= 0 {
		opts.RetryBase = 2 * time.Second
	}
	if opts.RetryMax <= 0 {
		opts.RetryMax = time.Minute
	}
	if opts.JobTimeout <= 0 {
		opts.JobTimeout = defaultJobTimeout
	}
	return &Worker{
		store:   store,
		boards:  boards,
		opts:    opts,
		buckets: map[string]*bucket{},
		now:     time.Now,
	}
}

// Run polls until ctx is canceled.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.opts.PollInterval)
	defer ticker.Stop()
	for {
		if err := w.ProcessOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			if w.opts.Logger != nil {
				w.opts.Logger.Error("board outbox worker tick failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ProcessOnce claims and executes one batch of due jobs.
func (w *Worker) ProcessOnce(ctx context.Context) error {
	jobs, err := w.store.ClaimDue(ctx, 16, w.opts.Lease)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := w.now()
		if !w.allow(job.Workspace, now) {
			if err := w.store.Release(ctx, job.ID, w.rateDelay()); err != nil {
				return err
			}
			continue
		}
		jobCtx, cancel := context.WithTimeout(ctx, w.opts.JobTimeout)
		execErr := w.execute(jobCtx, job)
		cancel()
		if execErr == nil {
			if err := w.store.Complete(ctx, job.ID); err != nil {
				return err
			}
			continue
		}
		code, message := encodeError(execErr)
		maxAttempts := job.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = defaultMaxAttempts
		}
		terminal := permanentCode(code) || job.Attempts >= maxAttempts
		delay := w.retryDelay(job.Attempts)
		var limited *board.RateLimitError
		if errors.As(execErr, &limited) && limited.RetryAfter > delay {
			delay = limited.RetryAfter
			if delay > 5*time.Minute {
				delay = 5 * time.Minute
			}
		}
		if err := w.store.Retry(ctx, job.ID, code, message, delay, terminal); err != nil {
			return err
		}
		if terminal && w.opts.Logger != nil {
			w.opts.Logger.Error("board outbox job failed permanently",
				"id", job.ID, "workspace", job.Workspace, "kind", job.Kind, "error", message)
		}
	}
	return nil
}

func (w *Worker) execute(ctx context.Context, job Job) error {
	if w.boards == nil {
		return errors.New("board outbox: no board resolver configured")
	}
	adapter, err := w.boards(ctx, job.Workspace)
	if err != nil {
		return err
	}
	if adapter == nil {
		return fmt.Errorf("board outbox: workspace %q has no board", job.Workspace)
	}
	ref := board.ItemRef{Board: job.Project, Item: job.Item}
	switch job.Kind {
	case KindMove:
		var payload struct {
			Column string `json:"column"`
		}
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			return fmt.Errorf("board outbox: decode move: %w", err)
		}
		return adapter.Move(ctx, ref, payload.Column)
	case KindComment:
		var payload struct {
			Body   string `json:"body"`
			Marker string `json:"marker"`
		}
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			return fmt.Errorf("board outbox: decode comment: %w", err)
		}
		return adapter.Comment(ctx, ref, payload.Body, payload.Marker)
	default:
		return fmt.Errorf("board outbox: unknown job kind %q", job.Kind)
	}
}

// allow takes one token from a workspace's bucket, refilling by elapsed time.
func (w *Worker) allow(workspace string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	b, ok := w.buckets[workspace]
	if !ok {
		b = &bucket{tokens: float64(w.opts.Burst), last: now}
		w.buckets[workspace] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * w.opts.RatePerSecond
		if b.tokens > float64(w.opts.Burst) {
			b.tokens = float64(w.opts.Burst)
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (w *Worker) rateDelay() time.Duration {
	delay := time.Duration(float64(time.Second) / w.opts.RatePerSecond)
	if delay < 10*time.Millisecond {
		return 10 * time.Millisecond
	}
	return delay
}

func (w *Worker) retryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := w.opts.RetryBase
	for i := 1; i < attempt && delay < w.opts.RetryMax; i++ {
		delay *= 2
	}
	if delay > w.opts.RetryMax {
		delay = w.opts.RetryMax
	}
	return delay
}
