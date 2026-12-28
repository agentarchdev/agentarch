package ledger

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

// Store is the SQL implementation of the decision ledger.
type Store struct {
	db postgres.DB
}

// New returns a ledger store over db.
func New(db postgres.DB) *Store {
	return &Store{db: db}
}

// Append writes one entry in its own transaction.
func (s *Store) Append(ctx context.Context, entry Entry) (AppendResult, error) {
	return s.AppendTx(ctx, s.db, entry)
}

// AppendTx writes one entry using the supplied querier, which can be a
// transaction shared with a claim update.
func (s *Store) AppendTx(ctx context.Context, q postgres.Querier, entry Entry) (AppendResult, error) {
	if err := validateEntry(entry); err != nil {
		return AppendResult{}, err
	}
	digest, err := Digest(entry)
	if err != nil {
		return AppendResult{}, err
	}
	outcome, err := jsonParam(entry.Outcome)
	if err != nil {
		return AppendResult{}, fmt.Errorf("encode outcome: %w", err)
	}
	options, err := jsonParam(entry.Options)
	if err != nil {
		return AppendResult{}, fmt.Errorf("encode options: %w", err)
	}
	entry.Digest = digest
	var recorded time.Time
	err = q.QueryRow(ctx, `
		INSERT INTO decisions (
			id, kind, occurred_at,
			card_key, card_provider, card_project, card_item,
			run_id, pull_request_repo, pull_request_number, pull_request_url,
			actor_kind, actor_id, actor_login, actor_type, actor_resolution,
			outcome, why, options,
			source_delivery_id, source_run_id, source_turn_id, digest
		) VALUES (
			$1, $2, $3,
			$4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14, $15, $16,
			$17::jsonb, $18, $19::jsonb,
			$20, $21, $22, $23
		)
		ON CONFLICT (id) DO NOTHING
		RETURNING recorded_at`,
		entry.ID, entry.Kind, entry.OccurredAt,
		nullString(entry.CardKey), nullString(entry.CardProvider), nullString(entry.CardProject), nullString(entry.CardItem),
		nullString(entry.RunID), nullString(entry.PullRequestRepo), nullInt(entry.PullRequestNumber), nullString(entry.PullRequestURL),
		nullString(entry.ActorKind), nullString(entry.ActorID), nullString(entry.ActorLogin), nullString(entry.ActorType), nullString(entry.ActorResolution),
		outcome, nullString(entry.Why), options,
		nullString(entry.SourceDeliveryID), nullString(entry.SourceRunID), nullString(entry.SourceTurnID), digest,
	).Scan(&recorded)
	if err == nil {
		entry.RecordedAt = recorded
		return AppendResult{Entry: entry}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return AppendResult{}, fmt.Errorf("insert decision: %w", err)
	}

	var storedDigest string
	var storedRecorded time.Time
	if err := q.QueryRow(ctx,
		`SELECT digest, recorded_at FROM decisions WHERE id = $1`, entry.ID,
	).Scan(&storedDigest, &storedRecorded); err != nil {
		return AppendResult{}, fmt.Errorf("read existing decision: %w", err)
	}
	if storedDigest != digest {
		return AppendResult{}, ErrConflict
	}
	entry.RecordedAt = storedRecorded
	return AppendResult{Entry: entry, Duplicate: true}, nil
}

// Has reports whether an entry with id exists.
func (s *Store) Has(ctx context.Context, id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("%w: id is required", ErrInvalid)
	}
	var exists bool
	if err := s.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM decisions WHERE id = $1)`, id,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("read decision existence: %w", err)
	}
	return exists, nil
}

// List returns one page of entries in recorded time order, oldest first.
func (s *Store) List(ctx context.Context, filter Filter) ([]Entry, string, error) {
	conditions, args, err := filterConditions(filter)
	if err != nil {
		return nil, "", err
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	cursor, err := DecodeCursor(filter.Cursor)
	if err != nil {
		return nil, "", err
	}
	if !cursor.RecordedAt.IsZero() {
		args = append(args, cursor.RecordedAt, cursor.ID)
		conditions = append(conditions,
			fmt.Sprintf("(recorded_at, id) > ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	query := selectColumns + ` FROM decisions WHERE ` + strings.Join(conditions, ` AND `) +
		fmt.Sprintf(` ORDER BY recorded_at ASC, id ASC LIMIT $%d`, len(args))

	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("list decisions: %w", err)
	}
	defer rows.Close()

	entries := make([]Entry, 0, limit)
	for rows.Next() {
		entry, err := scanEntry(rows.Scan)
		if err != nil {
			return nil, "", err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("read decisions: %w", err)
	}
	next := ""
	if len(entries) > limit {
		entries = entries[:limit]
		last := entries[len(entries)-1]
		next = EncodeCursor(Cursor{RecordedAt: last.RecordedAt, ID: last.ID})
	}
	return entries, next, nil
}

const selectColumns = `SELECT
	id, kind, recorded_at, occurred_at,
	card_key, card_provider, card_project, card_item,
	run_id, pull_request_repo, pull_request_number, pull_request_url,
	actor_kind, actor_id, actor_login, actor_type, actor_resolution,
	COALESCE(outcome::text, ''), why, COALESCE(options::text, ''),
	source_delivery_id, source_run_id, source_turn_id, digest`

func filterConditions(filter Filter) ([]string, []any, error) {
	set := 0
	conditions := []string{}
	args := []any{}
	if filter.CardKey != "" {
		set++
		args = append(args, filter.CardKey)
		conditions = append(conditions, fmt.Sprintf("card_key = $%d", len(args)))
	}
	if filter.RunID != "" {
		set++
		args = append(args, filter.RunID)
		conditions = append(conditions, fmt.Sprintf("run_id = $%d", len(args)))
	}
	if filter.PullRequestRepo != "" || filter.PullRequestNumber != 0 {
		if filter.PullRequestRepo == "" || filter.PullRequestNumber <= 0 {
			return nil, nil, fmt.Errorf("%w: pull request filter needs repo and positive number", ErrInvalid)
		}
		set++
		args = append(args, filter.PullRequestRepo)
		repoArg := len(args)
		args = append(args, filter.PullRequestNumber)
		numberArg := len(args)
		conditions = append(conditions, fmt.Sprintf("(pull_request_repo = $%d AND pull_request_number = $%d)", repoArg, numberArg))
	}
	if set != 1 {
		return nil, nil, fmt.Errorf("%w: exactly one of card, run, or pull_request is required", ErrInvalid)
	}
	return conditions, args, nil
}

func validateEntry(entry Entry) error {
	if strings.TrimSpace(entry.ID) == "" {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}
	if strings.TrimSpace(entry.Kind) == "" {
		return fmt.Errorf("%w: kind is required", ErrInvalid)
	}
	if entry.OccurredAt.IsZero() {
		return fmt.Errorf("%w: occurred_at is required", ErrInvalid)
	}
	return nil
}

func scanEntry(scan func(dest ...any) error) (Entry, error) {
	var entry Entry
	var cardKey, cardProvider, cardProject, cardItem *string
	var runID, prRepo, prURL *string
	var prNumber *int64
	var actorKind, actorID, actorLogin, actorType, actorResolution *string
	var outcomeText, why, optionsText *string
	var sourceDelivery, sourceRun, sourceTurn *string
	if err := scan(
		&entry.ID, &entry.Kind, &entry.RecordedAt, &entry.OccurredAt,
		&cardKey, &cardProvider, &cardProject, &cardItem,
		&runID, &prRepo, &prNumber, &prURL,
		&actorKind, &actorID, &actorLogin, &actorType, &actorResolution,
		&outcomeText, &why, &optionsText,
		&sourceDelivery, &sourceRun, &sourceTurn, &entry.Digest,
	); err != nil {
		return Entry{}, fmt.Errorf("scan decision: %w", err)
	}
	entry.CardKey = deref(cardKey)
	entry.CardProvider = deref(cardProvider)
	entry.CardProject = deref(cardProject)
	entry.CardItem = deref(cardItem)
	entry.RunID = deref(runID)
	entry.PullRequestRepo = deref(prRepo)
	if prNumber != nil {
		entry.PullRequestNumber = *prNumber
	}
	entry.PullRequestURL = deref(prURL)
	entry.ActorKind = deref(actorKind)
	entry.ActorID = deref(actorID)
	entry.ActorLogin = deref(actorLogin)
	entry.ActorType = deref(actorType)
	entry.ActorResolution = deref(actorResolution)
	if outcomeText != nil && *outcomeText != "" {
		if err := json.Unmarshal([]byte(*outcomeText), &entry.Outcome); err != nil {
			return Entry{}, fmt.Errorf("decode decision outcome: %w", err)
		}
	}
	entry.Why = deref(why)
	if optionsText != nil && *optionsText != "" {
		if err := json.Unmarshal([]byte(*optionsText), &entry.Options); err != nil {
			return Entry{}, fmt.Errorf("decode decision options: %w", err)
		}
	}
	entry.SourceDeliveryID = deref(sourceDelivery)
	entry.SourceRunID = deref(sourceRun)
	entry.SourceTurnID = deref(sourceTurn)
	return entry, nil
}

func jsonParam(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return string(body), nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
