// Package cardreconciler heals a card whose terminal stage run moved the
// board but whose webhook delivery never reached the card workflow.
//
// It scans recent terminal card stage runs, queries the card workflow state,
// and signals EventReconcile only when the run still owns the card's current
// stage and attempt. The card workflow converts that signal into the same
// column move a normal board delivery would have carried. Human approval
// moves are never synthesized: they require a sender identity from a real
// delivery.
package cardreconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/converter"

	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Defaults for the periodic sweep.
const (
	DefaultInterval   = 30 * time.Second
	DefaultLookback   = 24 * time.Hour
	DefaultStaleAfter = 5 * time.Minute
)

// ErrCardNotRunning reports a card workflow that is closed or no longer
// visible; the reconciler skips it rather than starting a second execution.
var ErrCardNotRunning = errors.New("cardreconciler: card workflow is not running")

// CardRunSource lists recent terminal card stage runs.
type CardRunSource interface {
	RecentCardStageRuns(ctx context.Context, since, until time.Time) ([]runs.Run, error)
}

// CardGateway reads card workflow state and signals existing card workflows.
type CardGateway interface {
	QueryCard(ctx context.Context, cardKey string) (cardworkflow.CardState, error)
	SignalCard(ctx context.Context, cardKey string, event cardworkflow.CardEvent) error
}

// TemporalClient is the subset of the Temporal client the gateway uses.
// client.Client satisfies it.
type TemporalClient interface {
	QueryWorkflow(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error)
	SignalWorkflow(ctx context.Context, workflowID, runID, signalName string, arg any) error
}

// TemporalGateway reaches card workflows through Temporal.
type TemporalGateway struct {
	Client TemporalClient
}

// QueryCard reads the card workflow's current state.
func (g *TemporalGateway) QueryCard(ctx context.Context, cardKey string) (cardworkflow.CardState, error) {
	if g == nil || g.Client == nil {
		return cardworkflow.CardState{}, errors.New("cardreconciler: temporal client is not configured")
	}
	value, err := g.Client.QueryWorkflow(ctx, cardKey, "", cardworkflow.QueryCard)
	if err != nil {
		if temporalNotFound(err) {
			return cardworkflow.CardState{}, ErrCardNotRunning
		}
		return cardworkflow.CardState{}, fmt.Errorf("cardreconciler: query card %s: %w", cardKey, err)
	}
	var state cardworkflow.CardState
	if err := value.Get(&state); err != nil {
		return cardworkflow.CardState{}, fmt.Errorf("cardreconciler: decode card %s query: %w", cardKey, err)
	}
	return state, nil
}

// SignalCard signals the existing card workflow. It never starts one.
func (g *TemporalGateway) SignalCard(ctx context.Context, cardKey string, event cardworkflow.CardEvent) error {
	if g == nil || g.Client == nil {
		return errors.New("cardreconciler: temporal client is not configured")
	}
	if err := g.Client.SignalWorkflow(ctx, cardKey, "", cardworkflow.SignalCardEvent, event); err != nil {
		if temporalNotFound(err) {
			return ErrCardNotRunning
		}
		return fmt.Errorf("cardreconciler: signal card %s: %w", cardKey, err)
	}
	return nil
}

func temporalNotFound(err error) bool {
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound)
}

// Config configures one reconciler.
type Config struct {
	Source     CardRunSource
	Cards      CardGateway
	Logger     *slog.Logger
	Interval   time.Duration
	Lookback   time.Duration
	StaleAfter time.Duration
	Metrics    *metrics.Metrics
	Now        func() time.Time
}

// Reconciler periodically heals missed card deliveries.
type Reconciler struct {
	source     CardRunSource
	cards      CardGateway
	logger     *slog.Logger
	interval   time.Duration
	lookback   time.Duration
	staleAfter time.Duration
	metrics    *metrics.Metrics
	now        func() time.Time
}

// New builds a reconciler with defaults applied.
func New(cfg Config) *Reconciler {
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	lookback := cfg.Lookback
	if lookback <= 0 {
		lookback = DefaultLookback
	}
	staleAfter := cfg.StaleAfter
	if staleAfter <= 0 {
		staleAfter = DefaultStaleAfter
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Reconciler{
		source: cfg.Source, cards: cfg.Cards, logger: cfg.Logger,
		interval: interval, lookback: lookback, staleAfter: staleAfter,
		metrics: cfg.Metrics, now: now,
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
	if r == nil || r.source == nil || r.cards == nil {
		return
	}
	run := func() {
		if err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil && r.logger != nil {
			r.logger.Warn("card reconciler sweep failed", "error", err)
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

// ReconcileOnce performs one bounded sweep and returns only a source error;
// per-card failures are logged and left for the next sweep.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	if r == nil || r.source == nil || r.cards == nil {
		return errors.New("cardreconciler: source or card gateway is not configured")
	}
	now := r.now().UTC()
	recent, err := r.source.RecentCardStageRuns(ctx, now.Add(-r.lookback), now)
	if err != nil {
		return err
	}
	for _, run := range recent {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.reconcileRun(ctx, run, now)
	}
	return nil
}

func (r *Reconciler) reconcileRun(ctx context.Context, run runs.Run, now time.Time) {
	if run.ExternalRef == nil || strings.TrimSpace(run.Parent) != "" ||
		strings.TrimSpace(run.Stage) == "" || !run.Status.Terminal() {
		return
	}
	attempt := run.Attempt
	if attempt < 1 {
		attempt = 1
	}
	cardKey := cardref.Ref{
		Workspace: run.WorkspaceID,
		Project:   run.ExternalRef.Board,
		Item:      run.ExternalRef.Item,
	}.Key()
	if cardKey == "" {
		return
	}
	state, err := r.cards.QueryCard(ctx, cardKey)
	if err != nil {
		if !errors.Is(err, ErrCardNotRunning) && r.logger != nil {
			r.logger.Warn("card reconciler could not query card", "card", cardKey, "run_id", run.ID, "error", err)
		}
		return
	}
	if !runStillOwnsCard(state, run, attempt) {
		return
	}
	event := cardworkflow.CardEvent{
		DeliveryID: "reconcile:" + run.ID + ":" + string(run.Status),
		Kind:       cardworkflow.EventReconcile,
		Event:      "reconcile",
		Action:     "run_terminal",
		OccurredAt: now,
		Principal:  principal.System("card-reconciler"),
		Reconcile: &cardworkflow.ReconcileFacts{
			RunID:   run.ID,
			Status:  string(run.Status),
			Stage:   strings.TrimSpace(run.Stage),
			Attempt: attempt,
		},
	}
	if err := r.cards.SignalCard(ctx, cardKey, event); err != nil {
		if !errors.Is(err, ErrCardNotRunning) && r.logger != nil {
			r.logger.Warn("card reconciler could not signal card", "card", cardKey, "run_id", run.ID, "error", err)
		}
		return
	}
	age := now.Sub(run.UpdatedAt)
	result := "healed"
	if age >= r.staleAfter {
		result = "stale"
	}
	r.metrics.CardReconcile(result, age)
	if r.logger != nil {
		if result == "stale" {
			r.logger.Warn("reconciled stale card run",
				"card", cardKey, "run_id", run.ID, "status", run.Status,
				"stage", run.Stage, "age", age.String())
		} else {
			r.logger.Info("reconciled missed card delivery",
				"card", cardKey, "run_id", run.ID, "status", run.Status,
				"stage", run.Stage)
		}
	}
}

func runStillOwnsCard(state cardworkflow.CardState, run runs.Run, attempt int) bool {
	if state.Failure != nil {
		return false
	}
	if strings.TrimSpace(state.Stage) != strings.TrimSpace(run.Stage) {
		return false
	}
	stateAttempt := state.Attempt
	if stateAttempt < 1 {
		stateAttempt = 1
	}
	if stateAttempt != attempt {
		return false
	}
	if value, ok := state.Runs[cardworkflow.AttemptKey(strings.TrimSpace(run.Stage), attempt)]; ok {
		return strings.TrimSpace(value) == run.ID
	}
	if attempt <= 1 {
		value, ok := state.Runs[strings.TrimSpace(run.Stage)]
		return ok && strings.TrimSpace(value) == run.ID
	}
	return false
}
