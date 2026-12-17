package runtimebuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/agentarchdev/agentarch/internal/postgres"
)

// buildColumns is the fixed column list scanned by scanBuild.
const buildColumns = `
	id, idempotency_key, request_hash, content_key,
	repository, recipe_commit, recipe_path, runtime_name, recipe_digest, recipe_yaml,
	base_image, base_digest, requested_platforms, trigger, previous_base_digest,
	requested_by_subject, requested_by_login,
	status, stage, stage_history,
	failure_stage, failure_reason, failure_step, failure_platform, failure_message,
	image_repository, image_digest, platform_digests, image_ref,
	provenance_ref, sbom_ref, signature_status, signature_ref,
	workflow_run_id, workflow_run_url, workflow_job_id, artifact_id,
	dispatch_started_at, built_at, poll_after, poll_failures, lease_owner, lease_until,
	cancel_pending,
	pin_state, pin_repository, pin_branch, pin_pr_url, pin_pr_number, pin_error,
	log_text, created_at, updated_at, terminal_at`

// PostgresStore is the durable runtime build store.
type PostgresStore struct {
	db postgres.DB
}

// NewPostgresStore returns a Postgres-backed runtime build store.
func NewPostgresStore(db postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

var _ Store = (*PostgresStore)(nil)

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *PostgresStore) scanBuild(row rowScanner) (Build, error) {
	var b Build
	var platformsRaw, historyRaw, digestsRaw []byte
	var failureStage, failureReason, failurePlatform, failureMessage *string
	var failureStep *int32
	var pinPRNumber *int32
	var workflowRunID, workflowJobID, artifactID *int64
	var dispatchStartedAt, builtAt, pollAfter, leaseUntil, terminalAt *time.Time
	err := row.Scan(
		&b.ID, &b.IdempotencyKey, &b.RequestHash, &b.ContentKey,
		&b.Recipe.Repository, &b.Recipe.Commit, &b.Recipe.Path, &b.Recipe.Name, &b.Recipe.Digest, &b.RecipeYAML,
		&b.Base.Image, &b.Base.Digest, &platformsRaw, &b.Trigger, &b.PreviousBaseDigest,
		&b.RequestedBy.Subject, &b.RequestedBy.Login,
		&b.Status, &b.Stage, &historyRaw,
		&failureStage, &failureReason, &failureStep, &failurePlatform, &failureMessage,
		&b.ImageRepository, &b.Image.Digest, &digestsRaw, &b.Image.Reference,
		&b.ProvenanceRef, &b.SBOMRef, &b.Signature, &b.SignatureRef,
		&workflowRunID, &b.WorkflowRunURL, &workflowJobID, &artifactID,
		&dispatchStartedAt, &builtAt, &pollAfter, &b.PollFailures, &b.LeaseOwner, &leaseUntil,
		&b.CancelPending,
		&b.Pin.State, &b.Pin.Repository, &b.Pin.Branch, &b.Pin.PRURL, &pinPRNumber, &b.PinError,
		&b.LogText, &b.CreatedAt, &b.UpdatedAt, &terminalAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Build{}, ErrNotFound
		}
		return Build{}, err
	}
	if err := json.Unmarshal(platformsRaw, &b.Platforms.Requested); err != nil {
		return Build{}, fmt.Errorf("decode requested_platforms: %w", err)
	}
	if err := json.Unmarshal(historyRaw, &b.StageHistory); err != nil {
		return Build{}, fmt.Errorf("decode stage_history: %w", err)
	}
	if err := json.Unmarshal(digestsRaw, &b.Image.PlatformDigests); err != nil {
		return Build{}, fmt.Errorf("decode platform_digests: %w", err)
	}
	if failureStage != nil || failureReason != nil {
		failure := &Failure{}
		if failureStage != nil {
			failure.Stage = *failureStage
		}
		if failureReason != nil {
			failure.Reason = *failureReason
		}
		if failureStep != nil {
			step := int(*failureStep)
			failure.Step = &step
		}
		if failurePlatform != nil {
			failure.Platform = *failurePlatform
		}
		if failureMessage != nil {
			failure.Message = *failureMessage
		}
		b.Failure = failure
	}
	if workflowRunID != nil {
		b.WorkflowRunID = *workflowRunID
	}
	if workflowJobID != nil {
		b.WorkflowJobID = *workflowJobID
	}
	if artifactID != nil {
		b.ArtifactID = *artifactID
	}
	if pinPRNumber != nil {
		b.Pin.PRNumber = int(*pinPRNumber)
	}
	b.DispatchStartedAt = dispatchStartedAt
	b.BuiltAt = builtAt
	b.PollAfter = pollAfter
	b.LeaseUntil = leaseUntil
	b.TerminalAt = terminalAt
	if b.Platforms.Requested == nil {
		b.Platforms.Requested = []string{}
	}
	if b.StageHistory == nil {
		b.StageHistory = []StageEvent{}
	}
	b.SyncDerived()
	return b, nil
}

func (s *PostgresStore) getWhere(ctx context.Context, where string, arg any) (Build, error) {
	row := s.db.QueryRow(ctx, `SELECT `+buildColumns+` FROM runtime_builds WHERE `+where, arg)
	return s.scanBuild(row)
}

func recordIdempotencyKey(ctx context.Context, tx pgx.Tx, key, buildID, requestHash string, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO runtime_build_idempotency (idempotency_key, build_id, request_hash, created_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (idempotency_key) DO NOTHING`, key, buildID, requestHash, now); err != nil {
		return fmt.Errorf("record runtime build idempotency key: %w", err)
	}
	return nil
}

func (s *PostgresStore) CreateBuild(ctx context.Context, prepared PreparedBuild, idempotencyKey string, now time.Time) (Build, bool, error) {
	var out Build
	var created bool
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		// Advisory-lock keys must be valid UTF-8 text; Postgres rejects NUL bytes.
		locks := []string{"rb:idem:" + idempotencyKey, "rb:rt:" + prepared.Repository + "|" + prepared.Runtime}
		sort.Strings(locks)
		for _, lock := range locks {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, lock); err != nil {
				return fmt.Errorf("lock runtime build: %w", err)
			}
		}
		var aliasBuildID, aliasRequestHash string
		err := tx.QueryRow(ctx, `
			SELECT build_id, request_hash FROM runtime_build_idempotency
			WHERE idempotency_key = $1`, idempotencyKey).Scan(&aliasBuildID, &aliasRequestHash)
		if err == nil {
			if aliasRequestHash != prepared.RequestHash {
				return ErrIdempotencyConflict
			}
			existing, err := scanTxBuild(ctx, tx, `id = $1`, aliasBuildID)
			if err == nil {
				out = existing
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		existing, err := scanTxBuild(ctx, tx, `idempotency_key = $1`, idempotencyKey)
		if err == nil {
			if existing.RequestHash != prepared.RequestHash {
				return ErrIdempotencyConflict
			}
			if err := recordIdempotencyKey(ctx, tx, idempotencyKey, existing.ID, prepared.RequestHash, now); err != nil {
				return err
			}
			out = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		existing, err = scanTxBuild(ctx, tx, `content_key = $1`, prepared.ContentKey())
		if err == nil {
			if err := recordIdempotencyKey(ctx, tx, idempotencyKey, existing.ID, prepared.RequestHash, now); err != nil {
				return err
			}
			out = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		existing, err = scanTxBuild(ctx, tx,
			`repository = $1 AND runtime_name = $2 AND status IN ('queued','dispatching','building','pinning')`,
			prepared.Repository, prepared.Runtime)
		if err == nil {
			return ErrActiveConflict
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		build := NewBuildFromPrepared(prepared, idempotencyKey, now)
		if err := insertBuild(ctx, tx, build); err != nil {
			return err
		}
		if err := recordIdempotencyKey(ctx, tx, idempotencyKey, build.ID, prepared.RequestHash, now); err != nil {
			return err
		}
		out = build
		created = true
		return nil
	})
	if err != nil {
		return Build{}, false, err
	}
	return out, created, nil
}

// MarkPinsSuperseded updates prior build records in repository whose pin PR
// was closed by a newer pin proposal.
func (s *PostgresStore) MarkPinsSuperseded(ctx context.Context, repository string, prNumbers []int, now time.Time) error {
	if len(prNumbers) == 0 {
		return nil
	}
	return postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		for _, number := range prNumbers {
			if _, err := tx.Exec(ctx, `
				UPDATE runtime_builds SET pin_state = 'superseded', updated_at = $1
				WHERE pin_repository = $2 AND pin_pr_number = $3 AND pin_state IN ('open', 'pending')`,
				now, repository, number); err != nil {
				return fmt.Errorf("mark superseded pin PR %d: %w", number, err)
			}
		}
		return nil
	})
}

func scanTxBuild(ctx context.Context, tx pgx.Tx, where string, args ...any) (Build, error) {
	row := tx.QueryRow(ctx, `SELECT `+buildColumns+` FROM runtime_builds WHERE `+where, args...)
	return (&PostgresStore{}).scanBuild(row)
}

func jsonBytes(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return raw
}

func insertBuild(ctx context.Context, tx pgx.Tx, b Build) error {
	var failureStage, failureReason, failurePlatform, failureMessage *string
	var failureStep *int32
	if b.Failure != nil {
		failureStage = nonEmptyPtr(b.Failure.Stage)
		failureReason = nonEmptyPtr(b.Failure.Reason)
		failurePlatform = nonEmptyPtr(b.Failure.Platform)
		failureMessage = nonEmptyPtr(b.Failure.Message)
		if b.Failure.Step != nil {
			step := int32(*b.Failure.Step)
			failureStep = &step
		}
	}
	var workflowRunID, workflowJobID, artifactID *int64
	if b.WorkflowRunID != 0 {
		v := b.WorkflowRunID
		workflowRunID = &v
	}
	if b.WorkflowJobID != 0 {
		v := b.WorkflowJobID
		workflowJobID = &v
	}
	if b.ArtifactID != 0 {
		v := b.ArtifactID
		artifactID = &v
	}
	var pinPRNumber *int32
	if b.Pin.PRNumber != 0 {
		v := int32(b.Pin.PRNumber)
		pinPRNumber = &v
	}
	platformsRaw := jsonBytes(b.Platforms.Requested)
	historyRaw := jsonBytes(b.StageHistory)
	digestsRaw := jsonBytes(b.Image.PlatformDigests)
	if b.Image.PlatformDigests == nil {
		digestsRaw = []byte("{}")
	}
	if b.Platforms.Requested == nil {
		platformsRaw = []byte("[]")
	}
	if b.StageHistory == nil {
		historyRaw = []byte("[]")
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO runtime_builds (`+buildColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,
			$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,
			$34,$35,$36,$37,$38,$39,$40,$41,$42,$43,$44,$45,$46,$47,$48,$49,
			$50,$51,$52,$53,$54)`,
		b.ID, b.IdempotencyKey, b.RequestHash, b.ContentKey,
		b.Recipe.Repository, b.Recipe.Commit, b.Recipe.Path, b.Recipe.Name, b.Recipe.Digest, b.RecipeYAML,
		b.Base.Image, b.Base.Digest, platformsRaw, b.Trigger, b.PreviousBaseDigest,
		b.RequestedBy.Subject, b.RequestedBy.Login,
		b.Status, b.Stage, historyRaw,
		failureStage, failureReason, failureStep, failurePlatform, failureMessage,
		b.ImageRepository, b.Image.Digest, digestsRaw, b.Image.Reference,
		b.ProvenanceRef, b.SBOMRef, b.Signature, b.SignatureRef,
		workflowRunID, b.WorkflowRunURL, workflowJobID, artifactID,
		b.DispatchStartedAt, b.BuiltAt, b.PollAfter, b.PollFailures, b.LeaseOwner, b.LeaseUntil,
		b.CancelPending,
		b.Pin.State, b.Pin.Repository, b.Pin.Branch, b.Pin.PRURL, pinPRNumber, b.PinError,
		b.LogText, b.CreatedAt, b.UpdatedAt, b.TerminalAt,
	)
	if err != nil {
		return fmt.Errorf("insert runtime build %s: %w", b.ID, err)
	}
	return nil
}

func nonEmptyPtr(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func updateBuild(ctx context.Context, tx pgx.Tx, b Build) error {
	var failureStage, failureReason, failurePlatform, failureMessage *string
	var failureStep *int32
	if b.Failure != nil {
		failureStage = nonEmptyPtr(b.Failure.Stage)
		failureReason = nonEmptyPtr(b.Failure.Reason)
		failurePlatform = nonEmptyPtr(b.Failure.Platform)
		failureMessage = nonEmptyPtr(b.Failure.Message)
		if b.Failure.Step != nil {
			step := int32(*b.Failure.Step)
			failureStep = &step
		}
	}
	var workflowRunID, workflowJobID, artifactID *int64
	if b.WorkflowRunID != 0 {
		v := b.WorkflowRunID
		workflowRunID = &v
	}
	if b.WorkflowJobID != 0 {
		v := b.WorkflowJobID
		workflowJobID = &v
	}
	if b.ArtifactID != 0 {
		v := b.ArtifactID
		artifactID = &v
	}
	var pinPRNumber *int32
	if b.Pin.PRNumber != 0 {
		v := int32(b.Pin.PRNumber)
		pinPRNumber = &v
	}
	digestsRaw := jsonBytes(b.Image.PlatformDigests)
	if b.Image.PlatformDigests == nil {
		digestsRaw = []byte("{}")
	}
	platformsRaw := jsonBytes(b.Platforms.Requested)
	if b.Platforms.Requested == nil {
		platformsRaw = []byte("[]")
	}
	historyRaw := jsonBytes(b.StageHistory)
	if b.StageHistory == nil {
		historyRaw = []byte("[]")
	}
	tag, err := tx.Exec(ctx, `
		UPDATE runtime_builds SET
			request_hash=$1, content_key=$2, repository=$3, recipe_commit=$4, recipe_path=$5,
			runtime_name=$6, recipe_digest=$7, recipe_yaml=$8, base_image=$9, base_digest=$10,
			requested_platforms=$11, trigger=$12, previous_base_digest=$13,
			requested_by_subject=$14, requested_by_login=$15,
			status=$16, stage=$17, stage_history=$18,
			failure_stage=$19, failure_reason=$20, failure_step=$21, failure_platform=$22, failure_message=$23,
			image_repository=$24, image_digest=$25, platform_digests=$26, image_ref=$27,
			provenance_ref=$28, sbom_ref=$29, signature_status=$30, signature_ref=$31,
			workflow_run_id=$32, workflow_run_url=$33, workflow_job_id=$34, artifact_id=$35,
			dispatch_started_at=$36, built_at=$37, poll_after=$38, poll_failures=$39, lease_owner=$40, lease_until=$41,
			cancel_pending=$42,
			pin_state=$43, pin_repository=$44, pin_branch=$45, pin_pr_url=$46, pin_pr_number=$47,
			pin_error=$48, log_text=$49, updated_at=$50, terminal_at=$51
		WHERE id=$52`,
		b.RequestHash, b.ContentKey, b.Recipe.Repository, b.Recipe.Commit, b.Recipe.Path,
		b.Recipe.Name, b.Recipe.Digest, b.RecipeYAML, b.Base.Image, b.Base.Digest,
		platformsRaw, b.Trigger, b.PreviousBaseDigest,
		b.RequestedBy.Subject, b.RequestedBy.Login,
		b.Status, b.Stage, historyRaw,
		failureStage, failureReason, failureStep, failurePlatform, failureMessage,
		b.ImageRepository, b.Image.Digest, digestsRaw, b.Image.Reference,
		b.ProvenanceRef, b.SBOMRef, b.Signature, b.SignatureRef,
		workflowRunID, b.WorkflowRunURL, workflowJobID, artifactID,
		b.DispatchStartedAt, b.BuiltAt, b.PollAfter, b.PollFailures, b.LeaseOwner, b.LeaseUntil,
		b.CancelPending,
		b.Pin.State, b.Pin.Repository, b.Pin.Branch, b.Pin.PRURL, pinPRNumber,
		b.PinError, b.LogText, b.UpdatedAt, b.TerminalAt,
		b.ID,
	)
	if err != nil {
		return fmt.Errorf("update runtime build %s: %w", b.ID, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) GetBuild(ctx context.Context, id string) (Build, error) {
	return s.getWhere(ctx, "id = $1", id)
}

func (s *PostgresStore) ListBuilds(ctx context.Context, filter ListFilter) (BuildList, error) {
	filter, failure := NormalizeListFilter(filter)
	if failure != nil {
		return BuildList{}, failure
	}
	args := []any{}
	where := []string{"true"}
	add := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	if filter.Runtime != "" {
		where = append(where, "runtime_name = "+add(filter.Runtime))
	}
	if filter.Status != "" {
		where = append(where, "status = "+add(filter.Status))
	}
	if filter.Cursor != "" {
		at, id, err := decodeCursor(filter.Cursor)
		if err != nil {
			return BuildList{}, err
		}
		atArg := add(at)
		idArg := add(id)
		where = append(where, fmt.Sprintf("(created_at, id) < (%s, %s)", atArg, idArg))
	}
	limitArg := add(filter.Limit + 1)
	query := `SELECT ` + buildColumns + ` FROM runtime_builds WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY created_at DESC, id DESC LIMIT ` + limitArg
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return BuildList{}, err
	}
	defer rows.Close()
	result := BuildList{Items: []Build{}}
	for rows.Next() {
		build, err := s.scanBuild(rows)
		if err != nil {
			return BuildList{}, err
		}
		result.Items = append(result.Items, build)
	}
	if err := rows.Err(); err != nil {
		return BuildList{}, err
	}
	if len(result.Items) > filter.Limit {
		result.Items = result.Items[:filter.Limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	return result, nil
}

func (s *PostgresStore) leaseCandidate(ctx context.Context, owner string, now time.Time, until time.Time, query string, args ...any) (Build, bool, error) {
	var out Build
	var claimed bool
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, args...)
		build, err := s.scanBuild(row)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		build.LeaseOwner = owner
		build.LeaseUntil = &until
		build.UpdatedAt = now
		if err := updateBuild(ctx, tx, build); err != nil {
			return err
		}
		out = build
		claimed = true
		return nil
	})
	if err != nil {
		return Build{}, false, err
	}
	return out, claimed, nil
}

func (s *PostgresStore) ClaimQueued(ctx context.Context, owner string, now time.Time, lease time.Duration, concurrency int) (Build, bool, error) {
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	until := now.Add(lease)
	var out Build
	var claimed bool
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('rb:coordinator')::bigint)`); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM runtime_builds
			WHERE status IN ('dispatching','building','pinning')
			   OR (status = 'queued' AND lease_owner <> '' AND lease_until > $1)`, now).Scan(&active); err != nil {
			return err
		}
		if active >= concurrency {
			return nil
		}
		row := tx.QueryRow(ctx, `
			SELECT `+buildColumns+` FROM runtime_builds
			WHERE status = 'queued' AND (lease_owner = '' OR lease_until IS NULL OR lease_until <= $1)
			ORDER BY created_at, id
			LIMIT 1
			FOR UPDATE SKIP LOCKED`, now)
		build, err := s.scanBuild(row)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		build.LeaseOwner = owner
		build.LeaseUntil = &until
		build.UpdatedAt = now
		if err := updateBuild(ctx, tx, build); err != nil {
			return err
		}
		out = build
		claimed = true
		return nil
	})
	if err != nil {
		return Build{}, false, err
	}
	return out, claimed, nil
}

func (s *PostgresStore) ClaimPoll(ctx context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	until := now.Add(lease)
	return s.leaseCandidate(ctx, owner, now, until, `
		SELECT `+buildColumns+` FROM runtime_builds
		WHERE status IN ('dispatching','building')
		  AND (lease_owner = '' OR lease_until IS NULL OR lease_until <= $1)
		  AND (poll_after IS NULL OR poll_after <= $1)
		ORDER BY created_at, id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`, now)
}

func (s *PostgresStore) ClaimPinning(ctx context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	until := now.Add(lease)
	return s.leaseCandidate(ctx, owner, now, until, `
		SELECT `+buildColumns+` FROM runtime_builds
		WHERE status = 'pinning'
		  AND (lease_owner = '' OR lease_until IS NULL OR lease_until <= $1)
		ORDER BY created_at, id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`, now)
}

func (s *PostgresStore) UpdateLeased(ctx context.Context, id, owner string, now time.Time, lease time.Duration, fn func(*Build) error) (Build, error) {
	until := now.Add(lease)
	var out Build
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+buildColumns+` FROM runtime_builds WHERE id = $1 FOR UPDATE`, id)
		existing, err := s.scanBuild(row)
		if err != nil {
			return err
		}
		if existing.LeaseOwner != owner || existing.LeaseOwner == "" || Terminal(existing.Status) {
			return ErrLeaseLost
		}
		next := cloneBuild(existing)
		if err := fn(&next); err != nil {
			return err
		}
		if next.LeaseOwner == "" {
			next.LeaseUntil = nil
		} else {
			next.LeaseOwner = owner
			next.LeaseUntil = &until
		}
		next.UpdatedAt = now
		next.SyncDerived()
		if err := updateBuild(ctx, tx, next); err != nil {
			return err
		}
		out = next
		return nil
	})
	if err != nil {
		return Build{}, err
	}
	return out, nil
}

func (s *PostgresStore) CancelBuild(ctx context.Context, id string, now time.Time) (Build, error) {
	var out Build
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+buildColumns+` FROM runtime_builds WHERE id = $1 FOR UPDATE`, id)
		existing, err := s.scanBuild(row)
		if err != nil {
			return err
		}
		if Terminal(existing.Status) {
			return ErrNotCancelable
		}
		wasQueued := existing.Status == StatusQueued
		existing.Status = StatusCanceled
		existing.Stage = StageRunner
		existing.TerminalAt = timePtr(now.UTC())
		existing.CancelPending = !wasQueued && existing.WorkflowRunID != 0
		existing.LeaseOwner = ""
		existing.LeaseUntil = nil
		existing.UpdatedAt = now
		existing.AddStage(StageRunner, "canceled by request", now)
		if existing.Failure == nil {
			existing.Failure = &Failure{Stage: StageRunner, Reason: "canceled", Message: "canceled by request"}
		}
		existing.SyncDerived()
		if err := updateBuild(ctx, tx, existing); err != nil {
			return err
		}
		out = existing
		return nil
	})
	if err != nil {
		return Build{}, err
	}
	return out, nil
}

func (s *PostgresStore) TakeCancelPending(ctx context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	until := now.Add(lease)
	return s.leaseCandidate(ctx, owner, now, until, `
		SELECT `+buildColumns+` FROM runtime_builds
		WHERE status = 'canceled' AND cancel_pending
		  AND (lease_owner = '' OR lease_until IS NULL OR lease_until <= $1)
		ORDER BY updated_at, id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`, now)
}

func (s *PostgresStore) FinishCancel(ctx context.Context, id, owner string, now time.Time) error {
	return postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runtime_builds SET cancel_pending = false, lease_owner = '', lease_until = NULL, updated_at = $1
			WHERE id = $2 AND lease_owner = $3`, now, id, owner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *PostgresStore) ClearCancelPending(ctx context.Context, id string, now time.Time) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE runtime_builds SET cancel_pending = false, lease_owner = '', lease_until = NULL, updated_at = $1
		WHERE id = $2 AND status = 'canceled'`, now, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) RetryPin(ctx context.Context, id, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	until := now.Add(lease)
	var out Build
	var retried bool
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+buildColumns+` FROM runtime_builds WHERE id = $1 FOR UPDATE`, id)
		existing, err := s.scanBuild(row)
		if err != nil {
			return err
		}
		if existing.Status == StatusSucceeded && (existing.Pin.State == PinOpen || existing.Pin.State == PinMerged) {
			out = existing
			return nil
		}
		recoverable := existing.Status == StatusPinning &&
			(existing.LeaseOwner == "" || existing.LeaseUntil == nil || !existing.LeaseUntil.After(now))
		retryable := existing.Status == StatusFailed && existing.Failure != nil &&
			existing.Failure.Stage == StagePin && existing.Image.Digest != ""
		if !retryable && !recoverable {
			return ErrPinNotRetryable
		}
		next := cloneBuild(existing)
		next.Status = StatusPinning
		next.Stage = StagePin
		next.Failure = nil
		next.Pin.State = PinPending
		next.PinError = ""
		next.TerminalAt = nil
		next.AddStage(StagePin, "pin retry", now)
		next.LeaseOwner = owner
		next.LeaseUntil = &until
		next.UpdatedAt = now
		next.SyncDerived()
		if err := updateBuild(ctx, tx, next); err != nil {
			return err
		}
		out = next
		retried = true
		return nil
	})
	if err != nil {
		return Build{}, false, err
	}
	return out, retried, nil
}

func (s *PostgresStore) GetBaseState(ctx context.Context) (BaseState, error) {
	var state BaseState
	var appliedAt *time.Time
	err := s.db.QueryRow(ctx, `
		SELECT current_base_digest, last_seen_digest, applied_at
		FROM runtime_base_state WHERE id = true`).Scan(
		&state.CurrentBaseDigest, &state.LastSeenDigest, &appliedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return BaseState{}, nil
		}
		return BaseState{}, err
	}
	state.AppliedAt = appliedAt
	return state, nil
}

func (s *PostgresStore) ClaimBaseSweep(ctx context.Context, owner string, now time.Time, lease time.Duration) (bool, error) {
	until := now.Add(lease)
	var claimed bool
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runtime_base_state
			SET sweep_lease_owner = $1, sweep_lease_until = $2, updated_at = $3
			WHERE id = true
			  AND (sweep_lease_owner = '' OR sweep_lease_owner = $1 OR sweep_lease_until IS NULL OR sweep_lease_until <= $3)`,
			owner, until, now)
		if err != nil {
			return err
		}
		claimed = tag.RowsAffected() > 0
		return nil
	})
	return claimed, err
}

func (s *PostgresStore) CompleteBaseSweep(ctx context.Context, owner string, now time.Time, state BaseState) error {
	if state.AppliedAt == nil {
		state.AppliedAt = timePtr(now.UTC())
	}
	return postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runtime_base_state
			SET current_base_digest = $1, last_seen_digest = $2, applied_at = $3,
			    sweep_lease_owner = '', sweep_lease_until = NULL, updated_at = $4
			WHERE id = true AND sweep_lease_owner = $5`,
			state.CurrentBaseDigest, state.LastSeenDigest, state.AppliedAt, now, owner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *PostgresStore) ReleaseBaseSweep(ctx context.Context, owner string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE runtime_base_state SET sweep_lease_owner = '', sweep_lease_until = NULL, updated_at = now()
		WHERE id = true AND sweep_lease_owner = $1`, owner)
	return err
}
