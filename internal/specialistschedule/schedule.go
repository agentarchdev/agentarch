// Package specialistschedule starts specialist workflows on deterministic
// schedule slots from team workflow definitions.
package specialistschedule

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/specialistworkflow"
)

// DefaultInterval is how often the scheduler looks for due slots.
const DefaultInterval = time.Minute

// RefReader resolves a repository ref to its head commit SHA.
type RefReader interface {
	CommitHead(ctx context.Context, workspace, repository, ref string) (string, error)
}

// Starter starts one scheduled specialist workflow.
type Starter interface {
	StartSchedule(ctx context.Context, req specialistworkflow.ScheduleRequest) (string, error)
}

// Config configures one scheduler.
type Config struct {
	Workspaces   []string
	Factory      factory.Provider
	Refs         RefReader
	Starter      Starter
	Repositories map[string][]string
	Logger       *slog.Logger
	Interval     time.Duration
	Now          func() time.Time
}

// Reconciler schedules due specialist workflow slots.
type Reconciler struct {
	workspaces   []string
	factory      factory.Provider
	refs         RefReader
	starter      Starter
	repositories map[string][]string
	logger       *slog.Logger
	interval     time.Duration
	now          func() time.Time
	lastSlot     map[string]string
}

// New builds a scheduler with defaults applied.
func New(cfg Config) *Reconciler {
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	workspaces := append([]string(nil), cfg.Workspaces...)
	sort.Strings(workspaces)
	return &Reconciler{
		workspaces: workspaces, factory: cfg.Factory, refs: cfg.Refs, starter: cfg.Starter,
		repositories: cfg.Repositories, logger: cfg.Logger, interval: interval, now: now,
		lastSlot: map[string]string{},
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
	if r == nil || r.factory == nil || r.refs == nil || r.starter == nil {
		return
	}
	run := func() {
		if err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil && r.logger != nil {
			r.logger.Warn("specialist schedule sweep failed", "error", err)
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

// ReconcileOnce starts every due schedule slot that is allowed and readable.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	if r == nil || r.factory == nil || r.refs == nil || r.starter == nil {
		return errors.New("specialistschedule: factory, ref reader or starter is not configured")
	}
	now := r.now().UTC()
	for _, workspace := range r.workspaces {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		snapshot, err := r.factory.Current(ctx, workspace)
		if err != nil {
			if errors.Is(err, factory.ErrNotConfigured) {
				continue
			}
			return err
		}
		if snapshot.Workspace != "" && snapshot.Workspace != workspace {
			continue
		}
		names := make([]string, 0, len(snapshot.Workflows))
		for name := range snapshot.Workflows {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			definition := snapshot.Workflows[name]
			for _, trigger := range definition.ScheduleTriggers() {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				r.check(ctx, snapshot, workspace, name, definition, trigger, now)
			}
		}
	}
	return nil
}

func (r *Reconciler) check(
	ctx context.Context, snapshot factory.Snapshot, workspace, name string,
	definition factory.Workflow, trigger factory.WorkflowTrigger, now time.Time,
) {
	every, err := time.ParseDuration(strings.TrimSpace(trigger.Every))
	if err != nil || every <= 0 {
		return
	}
	repository := strings.ToLower(strings.TrimSpace(trigger.Repository))
	if !repositoryAllowed(r.repositories[workspace], repository) {
		return
	}
	ref := strings.TrimSpace(trigger.Ref)
	if ref == "" {
		ref = "main"
	}
	slot := strconv.FormatInt(now.Truncate(every).Unix(), 10)
	key := workspace + "\x00" + name + "\x00" + repository + "\x00" + ref
	if r.lastSlot[key] == slot {
		return
	}
	head, err := r.refs.CommitHead(ctx, workspace, repository, ref)
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("specialist schedule ref read failed",
				"workspace", workspace, "workflow", name, "repository", repository, "ref", ref, "error", err)
		}
		return
	}
	workflowID, err := r.starter.StartSchedule(ctx, specialistworkflow.ScheduleRequest{
		Workspace:       workspace,
		Workflow:        name,
		WorkflowVersion: snapshot.Version,
		Definition:      definition,
		Repository:      repository,
		Ref:             ref,
		HeadSHA:         head,
		Slot:            slot,
	})
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("specialist schedule start failed",
				"workspace", workspace, "workflow", name, "repository", repository, "ref", ref, "error", err)
		}
		return
	}
	r.lastSlot[key] = slot
	if r.logger != nil {
		r.logger.Info("specialist schedule started",
			"workspace", workspace, "workflow", name, "repository", repository, "ref", ref,
			"head", head, "slot", slot, "workflow_id", workflowID)
	}
}

func repositoryAllowed(allowed []string, repository string) bool {
	for _, raw := range allowed {
		if strings.EqualFold(strings.TrimSpace(raw), repository) {
			return true
		}
	}
	return false
}
