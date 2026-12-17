package factory

import (
	"context"
	"log/slog"
	"time"
)

// DefaultSyncInterval is how often the control plane re-reads its source
// directory when FACTORY_SYNC_INTERVAL is unset.
const DefaultSyncInterval = 30 * time.Second

// Watcher is the control plane's directory-driven sync. A git-sync sidecar or
// a mounted volume refreshes SourceDir; the watcher reloads it on an interval,
// so a merged change reaches the next run with no restart. A missing directory,
// an unreadable file, or an invalid tree logs one line and leaves every pointer
// where it was: a bad merge never empties the factory.
type Watcher struct {
	// SourceDir is the directory to load. Empty disables the watcher; the
	// caller decides that.
	SourceDir string
	// Workspaces is the platform's publication allow-list. Empty publishes
	// nothing: a workspace folder a team merged is not live until the platform
	// names it here.
	Workspaces []string
	// AllowedRegistries, MCPHosts, PolicyMaxTimeoutSeconds and
	// PolicyMaxBudgetUSD are the platform's limits on the tree it publishes.
	// They are loader options so the same findings fail review and publish.
	AllowedRegistries       []string
	MCPHosts                []string
	HarnessBase             string
	PolicyMaxTimeoutSeconds int
	PolicyMaxBudgetUSD      float64
	// Now supplies the clock lesson timestamps are checked against. Nil uses
	// time.Now; tests inject a fixed time.
	Now func() time.Time
	// Syncer writes the snapshots.
	Syncer Syncer
	// Interval is the reload period. Zero uses DefaultSyncInterval.
	Interval time.Duration
	// Logger records one line per pass. Nil discards it.
	Logger *slog.Logger
}

// Run syncs once immediately, then on every tick until ctx is done.
func (w Watcher) Run(ctx context.Context) {
	w.syncAndLog(ctx)
	ticker := time.NewTicker(w.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.syncAndLog(ctx)
		}
	}
}

func (w Watcher) interval() time.Duration {
	if w.Interval <= 0 {
		return DefaultSyncInterval
	}
	return w.Interval
}

func (w Watcher) syncAndLog(ctx context.Context) {
	result, err := w.SyncOnce(ctx)
	if err != nil {
		if w.Logger != nil {
			w.Logger.Error("factory sync failed; keeping the current pointer",
				"source", w.SourceDir, "error", err)
		}
		return
	}
	if w.Logger != nil && (len(result.Written) > 0 || len(result.Unchanged) > 0) {
		attributes := []any{
			"source", w.SourceDir,
			"written", len(result.Written),
			"unchanged", len(result.Unchanged),
		}
		// The sync reports the checkout it read. A missing checkout leaves both
		// fields empty and omits the attributes rather than logging "unknown".
		if result.Provenance.Known() {
			attributes = append(attributes,
				"repository", result.Provenance.Repository,
				"commit", result.Provenance.Commit)
		}
		w.Logger.Info("factory synced", attributes...)
	}
}

// SyncOnce validates the source tree and publishes it. Validation happens
// before any write, so an invalid tree changes nothing. An empty allow-list
// publishes nothing, including nothing for folders a team has merged.
func (w Watcher) SyncOnce(ctx context.Context) (SyncResult, error) {
	if len(w.Workspaces) == 0 {
		return SyncResult{}, nil
	}
	tree, err := Load(w.SourceDir, LoadOptions{
		Workspaces:              w.Workspaces,
		AllowedRegistries:       w.AllowedRegistries,
		MCPHosts:                w.MCPHosts,
		HarnessBase:             w.HarnessBase,
		PolicyMaxTimeoutSeconds: w.PolicyMaxTimeoutSeconds,
		PolicyMaxBudgetUSD:      w.PolicyMaxBudgetUSD,
		Now:                     w.Now,
	})
	if err != nil {
		return SyncResult{}, err
	}
	return w.Syncer.Sync(ctx, tree, false)
}
