package runtimebuild

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
)

// The agentarch-builder App is the control plane's build credential. It is
// deliberately separate from the lesson and coding Apps. Its platform-repo
// installation can dispatch/read/cancel workflows and read artifacts under
// the actions permission; its config-repo installation has contents and
// pull_requests write plus metadata read, so it can read recipes and open pin
// PRs but can never merge, approve or push the default branch.
//
// Credentials are supplied out of band in a Kubernetes Secret. The values are
// never logged, placed in chart values, or passed to the build workflow.
const (
	BuilderSecretName = "agentarch-builder"

	KeyAppID                  = "app_id"
	KeyPrivateKey             = "private_key"
	KeyPlatformInstallationID = "platform_installation_id"
	KeyConfigInstallationID   = "config_installation_id"
)

// ErrAppNotConfigured marks a deployment with no builder App credential. Only
// the platform owner can create the Secret; a build record fails with the
// bounded app_not_configured reason instead of retrying forever.
var ErrAppNotConfigured = errors.New("runtimebuild: agentarch-builder App credential is not configured")

// AppCredentials are the agentarch-builder App identity read from its Secret.
type AppCredentials struct {
	AppID                  string
	PrivateKey             string
	PlatformInstallationID string
	ConfigInstallationID   string
}

// CredentialProvider reads the platform-owned builder App Secret.
type CredentialProvider interface {
	Credentials(ctx context.Context) (AppCredentials, error)
}

// K8sCredentialProvider reads the agentarch-builder Secret from the
// control-plane namespace.
type K8sCredentialProvider struct {
	Client     kubernetes.Interface
	Namespace  string
	SecretName string
}

var _ CredentialProvider = K8sCredentialProvider{}

// Credentials implements CredentialProvider. Every key is required; a missing
// or invalid key names the Secret and the key, never a value.
func (k K8sCredentialProvider) Credentials(ctx context.Context) (AppCredentials, error) {
	secretName := strings.TrimSpace(k.SecretName)
	if secretName == "" {
		secretName = BuilderSecretName
	}
	if k.Client == nil {
		return AppCredentials{}, fmt.Errorf("%w: no Kubernetes client configured", ErrAppNotConfigured)
	}
	if strings.TrimSpace(k.Namespace) == "" {
		return AppCredentials{}, fmt.Errorf("%w: namespace is required", ErrAppNotConfigured)
	}
	secret, err := k.Client.CoreV1().Secrets(k.Namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return AppCredentials{}, fmt.Errorf("%w: Secret %s/%s: not found", ErrAppNotConfigured, k.Namespace, secretName)
		}
		return AppCredentials{}, fmt.Errorf("runtime builder credential: read Secret %s/%s: %w", k.Namespace, secretName, err)
	}
	creds := AppCredentials{
		AppID:                  strings.TrimSpace(string(secret.Data[KeyAppID])),
		PrivateKey:             strings.TrimSpace(string(secret.Data[KeyPrivateKey])),
		PlatformInstallationID: strings.TrimSpace(string(secret.Data[KeyPlatformInstallationID])),
		ConfigInstallationID:   strings.TrimSpace(string(secret.Data[KeyConfigInstallationID])),
	}
	if err := ValidateAppCredentials(creds, fmt.Sprintf("Secret %s/%s", k.Namespace, secretName)); err != nil {
		return AppCredentials{}, err
	}
	return creds, nil
}

// ValidateAppCredentials checks required keys and their shapes without
// formatting any secret value.
func ValidateAppCredentials(creds AppCredentials, label string) error {
	for _, field := range []struct {
		key   string
		value string
	}{
		{KeyAppID, creds.AppID},
		{KeyPlatformInstallationID, creds.PlatformInstallationID},
		{KeyConfigInstallationID, creds.ConfigInstallationID},
		{KeyPrivateKey, creds.PrivateKey},
	} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%w: %s has no %q", ErrAppNotConfigured, label, field.key)
		}
	}
	for _, field := range []struct {
		key   string
		value string
	}{
		{KeyAppID, creds.AppID},
		{KeyPlatformInstallationID, creds.PlatformInstallationID},
		{KeyConfigInstallationID, creds.ConfigInstallationID},
	} {
		id, err := strconv.ParseInt(field.value, 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("%w: %s has invalid %q: must be a positive integer", ErrAppNotConfigured, label, field.key)
		}
	}
	if !validRSAPrivateKey(creds.PrivateKey) {
		return fmt.Errorf("%w: %s has invalid %q: must be an RSA private key in PEM form", ErrAppNotConfigured, label, KeyPrivateKey)
	}
	return nil
}

func validRSAPrivateKey(raw string) bool {
	block, _ := pem.Decode([]byte(raw))
	if block == nil {
		return false
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key.Validate() == nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return false
	}
	key, ok := parsed.(*rsa.PrivateKey)
	return ok && key.Validate() == nil
}

// PlatformPermissions is the complete platform-repo token grant: workflow
// dispatch, run/job/artifact read, and run cancel. It has no contents write,
// packages write, secrets, issues or administration permission.
func PlatformPermissions() map[string]string {
	return map[string]string{
		"actions":  "write",
		"metadata": "read",
	}
}

// ConfigPermissions is the complete config-repo token grant: read the recipe
// at a commit, create the pin branch and files, and open/update/close pin PRs.
// It has no merge, approve, workflows, secrets or admin permission.
func ConfigPermissions() map[string]string {
	return map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"metadata":      "read",
	}
}

// TokenSource mints repository-scoped builder App tokens. PlatformToken and
// ConfigToken are separate seams so callers cannot widen a scope.
type TokenSource interface {
	PlatformToken(ctx context.Context) (string, error)
	ConfigToken(ctx context.Context, repository string) (string, error)
}

// AppTokenSource implements TokenSource over a CredentialProvider and the
// shared githubapp minting source. Tokens are minted per call, not cached
// across operations, matching the least-privilege credential contract.
type AppTokenSource struct {
	Credentials        CredentialProvider
	Tokens             *githubapp.Source
	PlatformRepository string
	Label              string
}

var _ TokenSource = (*AppTokenSource)(nil)

func (s *AppTokenSource) credentials(ctx context.Context) (AppCredentials, error) {
	if s == nil || s.Credentials == nil || s.Tokens == nil {
		return AppCredentials{}, fmt.Errorf("%w: the builder App credential source is not configured", ErrAppNotConfigured)
	}
	creds, err := s.Credentials.Credentials(ctx)
	if err != nil {
		return AppCredentials{}, err
	}
	label := s.Label
	if label == "" {
		label = "agentarch-builder Secret"
	}
	if err := ValidateAppCredentials(creds, label); err != nil {
		return AppCredentials{}, err
	}
	return creds, nil
}

// PlatformToken mints a token scoped to the platform repository with the
// actions permission set.
func (s *AppTokenSource) PlatformToken(ctx context.Context) (string, error) {
	creds, err := s.credentials(ctx)
	if err != nil {
		return "", err
	}
	owner, name, ok := splitRepo(s.PlatformRepository)
	if !ok {
		return "", fmt.Errorf("runtimebuild: platform repository %q is not owner/name", s.PlatformRepository)
	}
	_ = owner
	token, _, err := s.Tokens.ScopedToken(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.PlatformInstallationID,
		PrivateKey:     creds.PrivateKey,
	}, githubapp.Scope{
		Repositories: []string{name},
		Permissions:  PlatformPermissions(),
	})
	if err != nil {
		return "", fmt.Errorf("runtimebuild: mint platform token: %w", err)
	}
	if strings.TrimSpace(token) == "" {
		return "", errors.New("runtimebuild: platform token source returned an empty token")
	}
	return token, nil
}

// ConfigToken mints a token scoped to one configured config repository with
// the contents and pull_requests permission set.
func (s *AppTokenSource) ConfigToken(ctx context.Context, repository string) (string, error) {
	creds, err := s.credentials(ctx)
	if err != nil {
		return "", err
	}
	_, name, ok := splitRepo(repository)
	if !ok {
		return "", fmt.Errorf("runtimebuild: config repository %q is not owner/name", repository)
	}
	token, _, err := s.Tokens.ScopedToken(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.ConfigInstallationID,
		PrivateKey:     creds.PrivateKey,
	}, githubapp.Scope{
		Repositories: []string{name},
		Permissions:  ConfigPermissions(),
	})
	if err != nil {
		return "", fmt.Errorf("runtimebuild: mint config token for %s: %w", repository, err)
	}
	if strings.TrimSpace(token) == "" {
		return "", errors.New("runtimebuild: config token source returned an empty token")
	}
	return token, nil
}

func splitRepo(repository string) (owner, name string, ok bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	owner, name = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if owner == "" || name == "" || strings.ContainsAny(owner+name, "?# \t\r\n") {
		return "", "", false
	}
	for _, part := range []string{owner, name} {
		if part == "." || part == ".." || strings.Contains(part, "/") || strings.Contains(part, `\`) {
			return "", "", false
		}
	}
	return owner, name, true
}
