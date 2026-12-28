// Package specialistreconcile re-signals specialist results whose card event
// was missed. The card result event is idempotent; this sweep only runs for
// stored results that have no specialist_result decision yet.
package specialistreconcile

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

// Sweep defaults.
const (
	DefaultInterval = 30 * time.Second
	DefaultLookback = 24 * time.Hour
	DefaultCooldown = 10 * time.Minute
	maxCandidates   = 200
)

// Source lists recent stored specialist results.
type Source interface {
	ListRecent(ctx context.Context, since time.Time, limit int) ([]specialist.Record, error)
}

// Signaler signals the card workflow.
type Signaler interface {
	SignalCard(ctx context.Context, cardKey string, event cardworkflow.CardEvent) error
}

// DecisionChecker reports whether a ledger decision id exists.
type DecisionChecker interface {
	Has(ctx context.Context, id string) (bool, error)
}

// Config configures one reconciler.
type Config struct {
	Source    Source
	Signaler  Signaler
	Decisions DecisionChecker
	Logger    *slog.Logger
	Interval  time.Duration
	Lookback  time.Duration
	Cooldown  time.Duration
	Now       func() time.Time
}

// Reconciler scans recent results and signals unhandled card results.
type Reconciler struct {
	source    Source
	signaler  Signaler
	decisions DecisionChecker
	logger    *slog.Logger
	interval  time.Duration
	lookback  time.Duration
	cooldown  time.Duration
	now       func() time.Time
	signaled  map[string]time.Time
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
	cooldown := cfg.Cooldown
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Reconciler{
		source: cfg.Source, signaler: cfg.Signaler, decisions: cfg.Decisions, logger: cfg.Logger,
		interval: interval, lookback: lookback, cooldown: cooldown, now: now,
		signaled: map[string]time.Time{},
	}
}

// Interval returns the sweep interval.
func (r *Reconciler) Interval() time.Duration {
	if r == nil || r.interval <= 0 {
		return DefaultInterval
	}
	return r.interval
}

// Run sweeps until ctx is canceled.
func (r *Reconciler) Run(ctx context.Context) {
	if r == nil || r.source == nil || r.signaler == nil {
		return
	}
	run := func() {
		if err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil && r.logger != nil {
			r.logger.Warn("specialist result sweep failed", "error", err)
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

// ReconcileOnce performs one bounded sweep. Per-result errors are logged and
// left for a later sweep; only a source read error is returned.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	if r == nil || r.source == nil || r.signaler == nil {
		return errors.New("specialistreconcile: source or signaler is not configured")
	}
	now := r.now().UTC()
	prune(r.signaled, now, r.cooldown)
	records, err := r.source.ListRecent(ctx, now.Add(-r.lookback), maxCandidates)
	if err != nil {
		return err
	}
	for _, record := range records {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.check(ctx, record, now)
	}
	return nil
}

func (r *Reconciler) check(ctx context.Context, record specialist.Record, now time.Time) {
	cardKey := strings.TrimSpace(record.CardKey)
	if cardKey == "" || strings.TrimSpace(record.ID) == "" || strings.TrimSpace(record.Workflow) == "" {
		return
	}
	if last, seen := r.signaled[record.ID]; seen && now.Sub(last) < r.cooldown {
		return
	}
	if r.decisions != nil {
		handled, err := r.decisions.Has(ctx, "specialist_result:"+record.ID)
		if err != nil {
			if r.logger != nil {
				r.logger.Warn("specialist result decision check failed",
					"result", record.ID, "error", err)
			}
			return
		}
		if handled {
			return
		}
	}
	event := cardworkflow.CardEvent{
		DeliveryID: "specialist-result:" + record.ID,
		Kind:       cardworkflow.EventSpecialistResult,
		Event:      "specialist_result",
		Action:     record.Status,
		OccurredAt: now,
		Principal:  principal.System("specialist:" + record.Workflow),
		Specialist: &cardworkflow.SpecialistEvent{
			ResultID:        record.ID,
			Workflow:        record.Workflow,
			WorkflowVersion: record.WorkflowVersion,
			Status:          record.Status,
			Trigger:         record.Trigger,
			TriggerKey:      record.TriggerKey,
		},
	}
	if err := r.signaler.SignalCard(ctx, cardKey, event); err != nil {
		if r.logger != nil {
			r.logger.Warn("specialist result signal failed",
				"card", cardKey, "result", record.ID, "error", err)
		}
		return
	}
	r.signaled[record.ID] = now
	if r.logger != nil {
		r.logger.Info("specialist result re-signalled",
			"card", cardKey, "result", record.ID, "workflow", record.Workflow)
	}
}

func prune(signaled map[string]time.Time, now time.Time, cooldown time.Duration) {
	for id, at := range signaled {
		if now.Sub(at) >= cooldown {
			delete(signaled, id)
		}
	}
}
