package factory

import (
	"context"
	"errors"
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
