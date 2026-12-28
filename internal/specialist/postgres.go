package specialist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/agentarchdev/agentarch/internal/postgres"
)

// PostgresStore stores specialist workflow results in the control-plane
// database.
type PostgresStore struct {
	db postgres.DB
}

// NewPostgresStore returns a durable result store over db.
func NewPostgresStore(db postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

func (s *PostgresStore) requireDB() error {
	if s == nil || s.db == nil {
		return errors.New("specialist: database is not configured")
	}
	return nil
}

// Put inserts a validated record. A retry with identical content returns the
// stored record with Duplicate true; different content under one id returns
// ErrConflict.
func (s *PostgresStore) Put(ctx context.Context, record Record) (PutResult, error) {
	if err := s.requireDB(); err != nil {
		return PutResult{}, err
	}
	if _, err := NormalizeAndValidate(&record); err != nil {
		return PutResult{}, err
	}
	digest, err := Digest(record)
	if err != nil {
		return PutResult{}, err
	}
	encoded, err := json.Marshal(record.Result)
	if err != nil {
		return PutResult{}, fmt.Errorf("specialist: encode result: %w", err)
	}
	created := record.CreatedAt.UTC()
	if created.IsZero() {
		created = time.Now().UTC()
	}
	var stored time.Time
	err = s.db.QueryRow(ctx, `
		INSERT INTO workflow_results (
			id, workspace, workflow, workflow_version, trigger, trigger_key,
			card_key, repository, pull_request_number, head_sha, branch, original_run_id,
			status, result, digest, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14::jsonb, $15, $16)
		ON CONFLICT (id) DO NOTHING
		RETURNING created_at`,
		record.ID, record.Workspace, record.Workflow, record.WorkflowVersion,
		record.Trigger, record.TriggerKey, record.CardKey, record.Repository,
		record.PullRequestNumber, record.HeadSHA, record.Branch, record.OriginalRunID,
		record.Status, string(encoded), digest, created,
	).Scan(&stored)
	if err == nil {
		record.CreatedAt = stored.UTC()
		return PutResult{Record: record}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return PutResult{}, fmt.Errorf("specialist: insert result: %w", err)
	}
	var storedDigest string
	var storedCreated time.Time
	if err := s.db.QueryRow(ctx,
		`SELECT digest, created_at FROM workflow_results WHERE id = $1`, record.ID,
	).Scan(&storedDigest, &storedCreated); err != nil {
		return PutResult{}, fmt.Errorf("specialist: read existing result: %w", err)
	}
	if storedDigest != digest {
		return PutResult{}, ErrConflict
	}
	record.CreatedAt = storedCreated.UTC()
	return PutResult{Record: record, Duplicate: true}, nil
}

// Get returns one stored record by id.
func (s *PostgresStore) Get(ctx context.Context, id string) (Record, error) {
	if err := s.requireDB(); err != nil {
		return Record{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return Record{}, fmt.Errorf("%w: id is required", ErrInvalid)
	}
	row := s.db.QueryRow(ctx, `
		SELECT id, workspace, workflow, workflow_version, trigger, trigger_key,
		       card_key, repository, pull_request_number, head_sha, branch, original_run_id,
		       status, result, created_at
		FROM workflow_results WHERE id = $1`, id)
	record, err := scanRecord(row.Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, fmt.Errorf("specialist: read result: %w", err)
	}
	return record, nil
}

// ListForCard returns records for one card, newest first.
func (s *PostgresStore) ListForCard(ctx context.Context, cardKey string, limit int) ([]Record, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	cardKey = strings.TrimSpace(cardKey)
	if cardKey == "" {
		return nil, fmt.Errorf("%w: card key is required", ErrInvalid)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, workspace, workflow, workflow_version, trigger, trigger_key,
		       card_key, repository, pull_request_number, head_sha, branch, original_run_id,
		       status, result, created_at
		FROM workflow_results
		WHERE card_key = $1
		ORDER BY created_at DESC, id ASC
		LIMIT $2`, cardKey, limit)
	if err != nil {
		return nil, fmt.Errorf("specialist: list card results: %w", err)
	}
	defer rows.Close()
	return collectRecords(rows.Scan, rows)
}

// ListRecent returns records created at or after since, newest first.
func (s *PostgresStore) ListRecent(ctx context.Context, since time.Time, limit int) ([]Record, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, workspace, workflow, workflow_version, trigger, trigger_key,
		       card_key, repository, pull_request_number, head_sha, branch, original_run_id,
		       status, result, created_at
		FROM workflow_results
		WHERE created_at >= $1
		ORDER BY created_at DESC, id ASC
		LIMIT $2`, since.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("specialist: list recent results: %w", err)
	}
	defer rows.Close()
	return collectRecords(rows.Scan, rows)
}

// ListForHead returns records for one repository, pull request and head,
// ordered by workflow then newest first.
func (s *PostgresStore) ListForHead(ctx context.Context, repository string, pullRequest int, headSHA string) ([]Record, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	repository = strings.ToLower(strings.TrimSpace(repository))
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	if repository == "" || pullRequest <= 0 || headSHA == "" {
		return nil, fmt.Errorf("%w: repository, pull request and head are required", ErrInvalid)
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, workspace, workflow, workflow_version, trigger, trigger_key,
		       card_key, repository, pull_request_number, head_sha, branch, original_run_id,
		       status, result, created_at
		FROM workflow_results
		WHERE repository = $1 AND pull_request_number = $2 AND head_sha = $3
		ORDER BY workflow ASC, created_at DESC, id ASC`, repository, pullRequest, headSHA)
	if err != nil {
		return nil, fmt.Errorf("specialist: list head results: %w", err)
	}
	defer rows.Close()
	return collectRecords(rows.Scan, rows)
}

func scanRecord(scan func(dest ...any) error) (Record, error) {
	var record Record
	var raw []byte
	if err := scan(
		&record.ID, &record.Workspace, &record.Workflow, &record.WorkflowVersion,
		&record.Trigger, &record.TriggerKey, &record.CardKey, &record.Repository,
		&record.PullRequestNumber, &record.HeadSHA, &record.Branch, &record.OriginalRunID,
		&record.Status, &raw, &record.CreatedAt,
	); err != nil {
		return Record{}, err
	}
	if err := json.Unmarshal(raw, &record.Result); err != nil {
		return Record{}, fmt.Errorf("decode result: %w", err)
	}
	record.CreatedAt = record.CreatedAt.UTC()
	return record, nil
}

type rowsScanner interface {
	Next() bool
	Err() error
}

func collectRecords(scan func(dest ...any) error, rows rowsScanner) ([]Record, error) {
	var records []Record
	for rows.Next() {
		record, err := scanRecord(scan)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("specialist: read results: %w", err)
	}
	return records, nil
}
