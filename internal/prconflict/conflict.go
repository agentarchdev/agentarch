// Package prconflict detects linked pull requests that became conflicted with
// or behind their base branch and signals the card workflow for one bounded
// PRUpdate follow-up on the same branch.
//
// The sweep is best effort and bounded: it only reads recently linked pull
// requests, never merges or pushes itself, and remembers a successful signal
// per pull request head for a cooldown so a slow follow-up run is not asked
// for twice each sweep.
package prconflict

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/postgres"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Defaults for the periodic sweep.
const (
	DefaultInterval = 2 * time.Minute
	DefaultLookback = 7 * 24 * time.Hour
	DefaultCooldown = 10 * time.Minute
	maxCandidates   = 200
)

// LinkedPullRequest is one stored card-owned pull request link.
type LinkedPullRequest struct {
	Workspace     string
	CardKey       string
	Repo          string
	Number        int
	Branch        string
	OriginalRunID string
	LinkedAt      time.Time
}

// Source lists recently linked pull requests.
type Source interface {
	RecentLinkedPullRequests(ctx context.Context, since time.Time) ([]LinkedPullRequest, error)
}

// PRState is the bounded pull-request state the conflict detector reads.
type PRState struct {
	State          string
	Merged         bool
	HeadSHA        string
	HeadRef        string
	HeadRepo       string
	BaseRepo       string
	URL            string
	Mergeable      *bool
	MergeableState string
}

// Reader reads one pull request's state.
type Reader interface {
	PullRequestState(ctx context.Context, workspace, repository string, number int) (PRState, error)
}

// Signaler signals an existing card workflow.
type Signaler interface {
	SignalCard(ctx context.Context, cardKey string, event cardworkflow.CardEvent) error
}

// PostgresSource reads recent claim_pull_requests rows joined to their run's
// workspace.
type PostgresSource struct {
	db postgres.DB
}

// NewPostgresSource returns a source over the control-plane database.
func NewPostgresSource(db postgres.DB) *PostgresSource {
	return &PostgresSource{db: db}
}

// RecentLinkedPullRequests implements Source.
func (s *PostgresSource) RecentLinkedPullRequests(ctx context.Context, since time.Time) ([]LinkedPullRequest, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("prconflict: database is not configured")
	}
	rows, err := s.db.Query(ctx, `
		SELECT r.workspace_id, cp.card_key, cp.repo, cp.number, cp.branch, cp.original_run_id, cp.linked_at
		FROM claim_pull_requests cp
		JOIN runs r ON r.run_id = cp.run_id
		WHERE cp.linked_at >= $1
		  AND cp.branch <> ''
		  AND cp.original_run_id <> ''
		ORDER BY cp.linked_at DESC, cp.repo, cp.number
		LIMIT $2`,
		since, maxCandidates,
	)
	if err != nil {
		return nil, fmt.Errorf("prconflict: list linked pull requests: %w", err)
	}
	defer rows.Close()
	var out []LinkedPullRequest
	for rows.Next() {
		var item LinkedPullRequest
		if err := rows.Scan(
			&item.Workspace, &item.CardKey, &item.Repo, &item.Number,
			&item.Branch, &item.OriginalRunID, &item.LinkedAt,
		); err != nil {
			return nil, fmt.Errorf("prconflict: scan linked pull request: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("prconflict: read linked pull requests: %w", err)
	}
	return out, nil
}

// Config configures one conflict detector.
type Config struct {
	Source   Source
	Reader   Reader
	Signaler Signaler
	Logger   *slog.Logger
	Interval time.Duration
	Lookback time.Duration
	Cooldown time.Duration
	Now      func() time.Time
}

// Reconciler periodically checks linked pull requests for conflicts.
type Reconciler struct {
	source   Source
	reader   Reader
	signaler Signaler
	logger   *slog.Logger
	interval time.Duration
	lookback time.Duration
	cooldown time.Duration
	now      func() time.Time
	signaled map[string]time.Time
}

// New builds a conflict detector with defaults applied.
func New(cfg Config) *Reconciler {
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	lookback := cfg.Lookback
	if lookback <= 0 {
		lookback = DefaultLookback
	}
	cooldown := cfg.Cooldown
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Reconciler{
		source: cfg.Source, reader: cfg.Reader, signaler: cfg.Signaler, logger: cfg.Logger,
		interval: interval, lookback: lookback, cooldown: cooldown, now: now,
		signaled: map[string]time.Time{},
	}
}

// Interval returns the configured sweep interval.
func (r *Reconciler) Interval() time.Duration {
	if r == nil || r.interval <= 0 {
		return DefaultInterval
	}
	return r.interval
}

// Run sweeps until ctx is canceled.
func (r *Reconciler) Run(ctx context.Context) {
	if r == nil || r.source == nil || r.reader == nil || r.signaler == nil {
		return
	}
	run := func() {
		if err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil && r.logger != nil {
			r.logger.Warn("pr conflict sweep failed", "error", err)
		}
	}
	run()
	ticker := time.NewTicker(r.Interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// ReconcileOnce performs one bounded sweep. Per-PR read or signal failures are
// logged and left for a later sweep; only a source read error is returned.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	if r == nil || r.source == nil || r.reader == nil || r.signaler == nil {
		return errors.New("prconflict: source, reader, or signaler is not configured")
	}
	now := r.now().UTC()
	pruneSignaled(r.signaled, now, r.cooldown)
	links, err := r.source.RecentLinkedPullRequests(ctx, now.Add(-r.lookback))
	if err != nil {
		return err
	}
	for _, link := range links {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.checkLink(ctx, link, now)
	}
	return nil
}

func (r *Reconciler) checkLink(ctx context.Context, link LinkedPullRequest, now time.Time) {
	workspace := strings.TrimSpace(link.Workspace)
	repo := strings.TrimSpace(link.Repo)
	cardKey := strings.TrimSpace(link.CardKey)
	branch := strings.TrimSpace(link.Branch)
	original := strings.TrimSpace(link.OriginalRunID)
	if workspace == "" || repo == "" || cardKey == "" || link.Number <= 0 ||
		!runs.ValidRunBranch(branch) || original == "" {
		return
	}
	pr, err := r.reader.PullRequestState(ctx, workspace, repo, link.Number)
	if err != nil {
		if r.logger != nil && !errors.Is(err, cardworkflow.ErrPRNotFound) {
			r.logger.Warn("pr conflict reader failed",
				"workspace", workspace, "repository", repo, "pull_request", link.Number, "error", err)
		}
		return
	}
	if pr.Merged || (strings.TrimSpace(pr.State) != "" && !strings.EqualFold(strings.TrimSpace(pr.State), "open")) {
		return
	}
	if pr.HeadRepo != "" && !strings.EqualFold(strings.TrimSpace(pr.HeadRepo), repo) {
		return
	}
	if pr.BaseRepo != "" && !strings.EqualFold(strings.TrimSpace(pr.BaseRepo), repo) {
		return
	}
	if pr.HeadRef != "" && !strings.EqualFold(strings.TrimSpace(pr.HeadRef), branch) {
		return
	}
	head := strings.TrimSpace(pr.HeadSHA)
	if head == "" {
		return
	}
	source, text, ok := detect(pr)
	if !ok {
		return
	}
	key := strings.ToLower(repo) + "#" + strconv.Itoa(link.Number) + "@" + strings.ToLower(head) + ":" + source
	if last, seen := r.signaled[key]; seen && now.Sub(last) < r.cooldown {
		return
	}
	event := cardworkflow.CardEvent{
		DeliveryID: "pr-conflict:" + key,
		Kind:       cardworkflow.EventPRFeedback,
		Event:      "pull_request",
		Action:     source,
		OccurredAt: now,
		Principal:  principal.System("pr-conflict-detector"),
		PRFeedback: &runs.PRFeedback{
			Source:            source,
			Repository:        repo,
			PullRequestNumber: link.Number,
			Branch:            branch,
			HeadSHA:           head,
			OriginalRunID:     original,
			Text:              text,
		},
	}
	if err := r.signaler.SignalCard(ctx, cardKey, event); err != nil {
		if r.logger != nil {
			r.logger.Warn("pr conflict signal failed",
				"card", cardKey, "repository", repo, "pull_request", link.Number, "error", err)
		}
		return
	}
	r.signaled[key] = now
	if r.logger != nil {
		r.logger.Info("pr conflict follow-up signalled",
			"card", cardKey, "repository", repo, "pull_request", link.Number,
			"head", head, "source", source)
	}
}

func detect(pr PRState) (source, text string, ok bool) {
	state := strings.ToLower(strings.TrimSpace(pr.MergeableState))
	mergeable := true
	if pr.Mergeable != nil {
		mergeable = *pr.Mergeable
	}
	switch state {
	case "dirty":
		return runs.FeedbackSourceMergeConflict, mergeConflictText, true
	case "behind":
		return runs.FeedbackSourceBaseStale, baseStaleText, true
	case "unknown":
		return "", "", false
	}
	if pr.Mergeable != nil && !mergeable {
		return runs.FeedbackSourceMergeConflict, mergeConflictText, true
	}
	return "", "", false
}

const mergeConflictText = "The pull request is conflicted with its base branch. " +
	"Merge the current base branch into the pull request branch, resolve the conflicts, " +
	"keep the existing branch history, rerun the gate and checks, and push the update to the same pull request. " +
	"Do not open a new pull request."

const baseStaleText = "The pull request branch is behind its base branch. " +
	"Merge the current base branch into the pull request branch (a merge commit on top of the branch head; do not rewrite history), " +
	"resolve any conflicts, rerun the gate and checks, and push the update to the same pull request. " +
	"Do not open a new pull request."

func pruneSignaled(signaled map[string]time.Time, now time.Time, cooldown time.Duration) {
	for key, at := range signaled {
		if now.Sub(at) >= cooldown {
			delete(signaled, key)
		}
	}
}
