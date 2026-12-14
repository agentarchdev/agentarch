// Package lessonapp mints the configuration-repository credential for the
// lesson publisher.
//
// The lesson App is deliberately separate from the coding App. It is installed
// on the configuration repository only, and each token is narrowed to that one
// repository with contents and pull_requests write plus metadata read. The
// lesson turn itself never sees this credential; only the publish and retire
// activities do.
package lessonapp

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

// SecretName is the fixed Secret in the control-plane namespace. It is not
// per workspace: the lesson App writes only the configuration repository.
const SecretName = "agentarch-lessons"

// Secret keys. The private key never leaves the control plane.
const (
	KeyAppID          = "app_id"
	KeyInstallationID = "installation_id"
	KeyPrivateKey     = "private_key"
)

// Configuration repository constants. ScopedToken takes the repository name
// without the owner; the publisher checks the full owner/name when it builds
// API paths.
const (
	ConfigRepository     = "agentarchdev/agentarch-config"
	ConfigRepositoryName = "agentarch-config"
)

// ErrNotConfigured marks a deployment with no lesson publisher credential.
// Only the platform owner can create the Secret, so a retry cannot help; the
// workflow records the failure instead of retrying.
var ErrNotConfigured = errors.New("lesson publisher credential is not configured")

// Credentials are the lesson App identity read from agentarch-lessons.
type Credentials struct {
	AppID          string
	InstallationID string
	PrivateKey     string
}

// CredentialProvider reads the platform-owned lesson App Secret.
type CredentialProvider interface {
	Credentials(ctx context.Context) (Credentials, error)
}

// K8s reads the agentarch-lessons Secret from the control-plane namespace.
type K8s struct {
	Client    kubernetes.Interface
	Namespace string
}

var _ CredentialProvider = K8s{}

// Credentials implements CredentialProvider. Every key is required; a missing
// one names the Secret and the key the operator has to add, and never includes
// a value from the Secret.
func (k K8s) Credentials(ctx context.Context) (Credentials, error) {
	if k.Client == nil {
		return Credentials{}, fmt.Errorf("lesson publisher credential: no Kubernetes client configured")
	}
	if strings.TrimSpace(k.Namespace) == "" {
		return Credentials{}, fmt.Errorf("lesson publisher credential: namespace is required")
	}
	secret, err := k.Client.CoreV1().Secrets(k.Namespace).Get(ctx, SecretName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Credentials{}, fmt.Errorf(
				"%w: Secret %s/%s: not found", ErrNotConfigured, k.Namespace, SecretName,
			)
		}
		return Credentials{}, fmt.Errorf(
			"lesson publisher credential: read Secret %s/%s: %w", k.Namespace, SecretName, err,
		)
	}
	creds := Credentials{}
	for _, key := range []string{KeyAppID, KeyInstallationID, KeyPrivateKey} {
		value := strings.TrimSpace(string(secret.Data[key]))
		if value == "" {
			return Credentials{}, fmt.Errorf(
				"%w: Secret %s/%s has no %q", ErrNotConfigured, k.Namespace, SecretName, key,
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
	if err := validateCredentials(creds, fmt.Sprintf("Secret %s/%s", k.Namespace, SecretName)); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

// validateCredentials checks the required keys and their shapes without ever
// formatting a value. secret is the display label used in the error.
func validateCredentials(creds Credentials, secret string) error {
	for _, field := range []struct {
		key   string
		value string
	}{
		{KeyAppID, creds.AppID},
		{KeyInstallationID, creds.InstallationID},
		{KeyPrivateKey, creds.PrivateKey},
	} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%w: %s has no %q", ErrNotConfigured, secret, field.key)
		}
	}
	for _, field := range []struct {
		key   string
		value string
	}{
		{KeyAppID, creds.AppID},
		{KeyInstallationID, creds.InstallationID},
	} {
		id, parseErr := strconv.ParseInt(field.value, 10, 64)
		if parseErr != nil || id <= 0 {
			return fmt.Errorf(
				"%w: %s has invalid %q: must be a positive integer",
				ErrNotConfigured, secret, field.key,
			)
		}
	}
	if !validRSAPrivateKey(creds.PrivateKey) {
		return fmt.Errorf(
			"%w: %s has invalid %q: must be an RSA private key in PEM form",
			ErrNotConfigured, secret, KeyPrivateKey,
		)
	}
	return nil
}

// validRSAPrivateKey accepts the PKCS#1 and PKCS#8 PEM forms GitHub hands out.
// It deliberately does not return or format the key value or the parse error,
// which could contain key bytes.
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

// Permissions is the complete token grant for the lesson publisher. It has no
// workflows, actions, secrets, issues, administration or organization
// permission; PR labels are omitted because the token cannot write issues.
func Permissions() map[string]string {
	return map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"metadata":      "read",
	}
}

// TokenSource mints one repository-scoped installation token for the lesson
// publisher. lessonpublish consumes the narrow Token(ctx) seam so it cannot
// choose another repository or permission set.
type TokenSource struct {
	Credentials CredentialProvider
	Tokens      *githubapp.Source
	// Namespace is the control-plane namespace used only to label credential
	// validation errors from a custom provider; K8s validates with its own
	// namespace first. Empty defaults to "control-plane".
	Namespace string
}

// Token implements the publish client's token seam.
func (s TokenSource) Token(ctx context.Context) (string, error) {
	if s.Credentials == nil || s.Tokens == nil {
		return "", fmt.Errorf("%w: the lesson publisher credential source is not configured", ErrNotConfigured)
	}
	creds, err := s.Credentials.Credentials(ctx)
	if err != nil {
		return "", err
	}
	creds.AppID = strings.TrimSpace(creds.AppID)
	creds.InstallationID = strings.TrimSpace(creds.InstallationID)
	creds.PrivateKey = strings.TrimSpace(creds.PrivateKey)
	namespace := strings.TrimSpace(s.Namespace)
	if namespace == "" {
		namespace = "control-plane"
	}
	if err := validateCredentials(creds, fmt.Sprintf("Secret %s/%s", namespace, SecretName)); err != nil {
		return "", err
	}
	token, _, err := s.Tokens.ScopedToken(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.InstallationID,
		PrivateKey:     creds.PrivateKey,
	}, githubapp.Scope{
		Repositories: []string{ConfigRepositoryName},
		Permissions:  Permissions(),
	})
	if err != nil {
		return "", fmt.Errorf("lessonapp: mint publisher token for %s: %w", ConfigRepository, err)
	}
	if strings.TrimSpace(token) == "" {
		return "", errors.New("lessonapp: token source returned an empty token")
	}
	return token, nil
}
