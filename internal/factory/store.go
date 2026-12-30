package factory

import (
	"context"
	"errors"
	"time"
)

// ErrNotConfigured marks a workspace whose snapshot is missing or malformed.
// It is a configuration problem the platform owner or the workspace's team can
// fix, so run creation reports it as a rejected request instead of retrying.
var ErrNotConfigured = errors.New("factory config: workspace is not configured")

// Provider resolves the snapshot current at the moment of use.
//
// The Kubernetes implementation is the one the control plane serves; tests
// supply a fake. A missing snapshot fails the unit of work that needed it and
// names the object, never startup.
type Provider interface {
	Current(ctx context.Context, workspace string) (Snapshot, error)
}

// SnapshotVersion is one retained immutable snapshot for a workspace.
type SnapshotVersion struct {
	Version    string     `json:"version"`
	ConfigMap  string     `json:"configmap"`
	Current    bool       `json:"current"`
	CreatedAt  time.Time  `json:"created_at,omitzero"`
	Provenance Provenance `json:"provenance,omitzero"`
}

// VersionLister lists the retained snapshot versions visible for a workspace.
type VersionLister interface {
	ListVersions(ctx context.Context, workspace string) ([]SnapshotVersion, error)
}

// VersionReader reads one immutable snapshot by its full version digest.
type VersionReader interface {
	ByVersion(ctx context.Context, workspace, version string) (Snapshot, error)
}
