// Package boardconfig resolves a workspace's board connection from the cluster.
//
// A workspace's non-secret mapping lives in a ConfigMap named
// agentarch-board-<workspace_id> next to the platform, and its credentials live in
// a Secret of the same name. The handoff reads both at handoff time, so a
// workspace provisioned after startup works without a restart, and a missing
// object fails the handoff with the object's name instead of a guess.
package boardconfig

import (
	"context"
	"errors"
)

// Prefix is the shared name prefix of the per-workspace Secret and ConfigMap.
const Prefix = "agentarch-board-"

// ErrNotConfigured marks a workspace whose objects or keys are missing. Only
// the workspace's owner can create them, so a retry cannot help. A read that
// fails for another reason, such as an unreachable API server, is a different
// failure and is not wrapped with this.
var ErrNotConfigured = errors.New("board config: workspace is not configured")

// Secret keys. An App installation is the recorded identity: the platform
// mints an installation token from these. Token is the escape hatch the local
// stub uses, and it short-circuits minting when set.
const (
	KeyAppID          = "app_id"
	KeyInstallationID = "installation_id"
	KeyPrivateKey     = "private_key"
	KeyWebhookSecret  = "webhook_secret"
	KeyToken          = "token"
)

// ConfigMap keys. There is deliberately no run-id field key: writing the run
// id onto the card belongs to the inbound phase, where a card is looked up by
// run. The comment marker is the run id in this slice, so a key nothing reads
// would be a key the acceptance had to invent.
const (
	KeyProjectNumber = "project_number"
	KeySuccessColumn = "success_column"
	KeyFailureColumn = "failure_column"
)

// Config is the non-secret part of one workspace's board mapping.
//
// ProjectNumber is the GitHub project number. The run's external reference
// carries the same number; the handoff checks they agree rather than moving a
// card on a different board.
type Config struct {
	ProjectNumber string
	SuccessColumn string
	FailureColumn string
}

// Column returns the column a run in status should land in. A successful run
// lands in the success column; every other terminal status lands in the
// failure column, because the card has to show that the work did not land.
func (c Config) Column(status string) string {
	if status == "succeeded" {
		return c.SuccessColumn
	}
	return c.FailureColumn
}

// Credentials is the secret part of one workspace's connection.
//
// Token is optional. When it is set the platform uses it as-is, which is what
// the local stub needs; otherwise it mints an installation token from the App
// fields.
type Credentials struct {
	AppID          string
	InstallationID string
	PrivateKey     string
	WebhookSecret  string
	Token          string
}

// Workspace is one workspace's resolved connection.
type Workspace struct {
	// Name is the Secret and ConfigMap name the values came from.
	Name string
	Config
	Credentials
}

// Provider resolves the configuration for one workspace. The Kubernetes
// implementation is the one the control plane serves; tests supply a fake.
type Provider interface {
	Resolve(ctx context.Context, workspaceID string) (Workspace, error)
}

// CredentialProvider resolves only the Secret half of a workspace's board
// connection. A run whose board mapping was pinned at create needs no
// ConfigMap, so the handoff uses this instead of Resolve.
type CredentialProvider interface {
	Credentials(ctx context.Context, workspaceID string) (Credentials, error)
}

// SecretKeys and ConfigMapKeys are the key sets a workspace must provide,
// unless the Secret carries Token instead of the App fields.
var (
	SecretKeys    = []string{KeyAppID, KeyInstallationID, KeyPrivateKey, KeyWebhookSecret}
	ConfigMapKeys = []string{KeyProjectNumber, KeySuccessColumn, KeyFailureColumn}
)
