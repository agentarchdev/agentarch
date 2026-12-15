// Package gitcred mints the repository credential for one coding run.
//
// The credential is a GitHub App installation token narrowed to one
// repository, one hour, and only the permissions a branch and a draft pull
// request need. It is minted after approval and written into the run Secret;
// it never enters workflow history, the run record, or the harness's
// environment.
package gitcred

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
)

// Prefix is the per-workspace Secret name prefix. It is deliberately not the
// board's prefix: the board App reads project items and the coding App writes
// one repository, and the two grants should not share an identity.
const Prefix = "agentarch-git-"

// Secret keys. The private key never leaves the control plane.
const (
	KeyAppID          = "app_id"
	KeyInstallationID = "installation_id"
	KeyPrivateKey     = "private_key"
)

// ErrNotConfigured marks a workspace with no repository credential. Only the
// platform owner can create it, so a retry cannot help.
var ErrNotConfigured = errors.New("git access is not configured")

// Credentials are one workspace's coding App identity.
type Credentials struct {
	AppID          string
	InstallationID string
	PrivateKey     string
}

// CredentialProvider reads a workspace's coding App Secret.
type CredentialProvider interface {
	Credentials(ctx context.Context, workspace string) (Credentials, error)
}

// K8s reads the per-workspace Secret from the control-plane namespace.
type K8s struct {
	Client    kubernetes.Interface
	Namespace string
}

var _ CredentialProvider = K8s{}

// Credentials implements CredentialProvider. Every key is required; a missing
// one names the Secret and the key the operator has to add.
func (k K8s) Credentials(ctx context.Context, workspace string) (Credentials, error) {
	if strings.TrimSpace(workspace) == "" {
		return Credentials{}, fmt.Errorf("git access: workspace id is empty")
	}
	if k.Client == nil {
		return Credentials{}, fmt.Errorf("git access: no Kubernetes client configured")
	}
	name := Prefix + workspace
	secret, err := k.Client.CoreV1().Secrets(k.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Credentials{}, fmt.Errorf(
				"%w: Secret %s/%s: not found", ErrNotConfigured, k.Namespace, name,
			)
		}
		return Credentials{}, fmt.Errorf("git access: read Secret %s/%s: %w", k.Namespace, name, err)
	}
	creds := Credentials{}
	for _, key := range []string{KeyAppID, KeyInstallationID, KeyPrivateKey} {
		value := strings.TrimSpace(string(secret.Data[key]))
		if value == "" {
			return Credentials{}, fmt.Errorf(
				"%w: Secret %s/%s has no %q", ErrNotConfigured, k.Namespace, name, key,
			)
		}
		switch key {
		case KeyAppID:
			creds.AppID = value
		case KeyInstallationID:
			creds.InstallationID = value
		case KeyPrivateKey:
			creds.PrivateKey = value
		}
	}
	return creds, nil
}

// Minter mints one narrowed installation token per coding run.
type Minter struct {
	// Credentials reads the workspace's App Secret.
	Credentials CredentialProvider
	// Tokens exchanges the App JWT for an installation token.
	Tokens *githubapp.Source
	// Repositories is the platform-owned workspace-to-repository map. It is
	// the only source of a clone target, so a team file cannot choose one.
	Repositories map[string]string
	// Permissions is the subset the run's token carries. Empty uses the
	// coding set: contents and pull_requests write, checks and metadata read.
	Permissions map[string]string
}

// permissionSet is the coding token's grant. It deliberately has no workflows,
// actions, secrets, administration, or organization permission: GitHub then
// refuses a push that changes .github/workflows and cannot manage the repo.
var permissionSet = map[string]string{
	"contents":      "write",
	"pull_requests": "write",
	"checks":        "read",
	"metadata":      "read",
}

// readOnlyPermissionSet is the verify token's grant. A verifier only fetches
// the exact target commit and reads it: contents read is enough, and there is
// no write permission that could edit, commit, push, or open a pull request.
var readOnlyPermissionSet = map[string]string{
	"contents": "read",
	"checks":   "read",
	"metadata": "read",
}

// Token implements the workflow's GitTokens seam. It mints the coding token.
func (m *Minter) Token(ctx context.Context, workspace, repository string) (string, error) {
	// The handler resolved the repository from the platform map; this check
	// keeps a caller from minting for a repository the platform did not
	// choose.
	if mapped := strings.TrimSpace(m.Repositories[workspace]); mapped != "" && mapped != repository {
		return "", fmt.Errorf(
			"git access: workspace %q is configured for %s, not %s", workspace, mapped, repository,
		)
	}
	if strings.TrimSpace(repository) == "" {
		return "", fmt.Errorf("git access: workspace %q has no repository configured", workspace)
	}
	owner, name, ok := splitRepository(repository)
	if !ok {
		return "", fmt.Errorf("git access: repository %q is not owner/name", repository)
	}
	if m.Credentials == nil || m.Tokens == nil {
		return "", fmt.Errorf("%w: the git credential source is not configured", ErrNotConfigured)
	}
	creds, err := m.Credentials.Credentials(ctx, workspace)
	if err != nil {
		return "", err
	}
	permissions := m.Permissions
	if len(permissions) == 0 {
		permissions = permissionSet
	}
	token, _, err := m.Tokens.ScopedToken(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.InstallationID,
		PrivateKey:     creds.PrivateKey,
	}, githubapp.Scope{
		Repositories: []string{name},
		Permissions:  permissions,
	})
	if err != nil {
		return "", fmt.Errorf("mint git token for workspace %q: %w", workspace, err)
	}
	_ = owner // The token is scoped by installation; owner is checked by the clone.
	return token, nil
}

// ReadOnlyToken implements the workflow's GitTokens seam for verify runs. The
// token reads the one repository and can never write it.
func (m *Minter) ReadOnlyToken(ctx context.Context, workspace, repository string) (string, error) {
	return m.mint(ctx, workspace, repository, readOnlyPermissionSet)
}

// mint resolves the credential and exchanges it for a repository-scoped
// installation token carrying exactly permissions.
func (m *Minter) mint(ctx context.Context, workspace, repository string, permissions map[string]string) (string, error) {
	if mapped := strings.TrimSpace(m.Repositories[workspace]); mapped != "" && mapped != repository {
		return "", fmt.Errorf(
			"git access: workspace %q is configured for %s, not %s", workspace, mapped, repository,
		)
	}
	if strings.TrimSpace(repository) == "" {
		return "", fmt.Errorf("git access: workspace %q has no repository configured", workspace)
	}
	owner, name, ok := splitRepository(repository)
	if !ok {
		return "", fmt.Errorf("git access: repository %q is not owner/name", repository)
	}
	if m.Credentials == nil || m.Tokens == nil {
		return "", fmt.Errorf("%w: the git credential source is not configured", ErrNotConfigured)
	}
	creds, err := m.Credentials.Credentials(ctx, workspace)
	if err != nil {
		return "", err
	}
	token, _, err := m.Tokens.ScopedToken(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.InstallationID,
		PrivateKey:     creds.PrivateKey,
	}, githubapp.Scope{
		Repositories: []string{name},
		Permissions:  permissions,
	})
	if err != nil {
		return "", fmt.Errorf("mint git token for workspace %q: %w", workspace, err)
	}
	_ = owner // The token is scoped by installation; owner is checked by the clone.
	return token, nil
}

// splitRepository separates owner/name and rejects a malformed value.
func splitRepository(repository string) (owner, name string, ok bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// Expiry returns the documented installation-token lifetime. It is exposed so
// a caller can log the bound without inventing one.
const Expiry = time.Hour
