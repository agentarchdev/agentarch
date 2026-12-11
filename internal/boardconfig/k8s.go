package boardconfig

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// K8s reads the per-workspace Secret and ConfigMap from one namespace.
//
// It reads at handoff time rather than at startup so a workspace provisioned
// later works without restarting the control plane.
type K8s struct {
	// Client is the typed Kubernetes client. A nil client makes every resolve
	// fail, which keeps a misconfigured control plane from running a handoff
	// without credentials.
	Client kubernetes.Interface
	// Namespace holds the per-workspace objects. The control plane's own
	// namespace is the only supported value in this slice.
	Namespace string
}

var _ Provider = K8s{}

// Resolve reads both objects and validates every required key.
func (k K8s) Resolve(ctx context.Context, workspaceID string) (Workspace, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return Workspace{}, fmt.Errorf("board config: workspace id is empty")
	}
	if k.Client == nil {
		return Workspace{}, fmt.Errorf("board config: no Kubernetes client configured")
	}
	name := Prefix + workspaceID

	cm, err := k.Client.CoreV1().ConfigMaps(k.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return Workspace{}, objectError("ConfigMap", k.Namespace, name, err)
	}
	secret, err := k.Client.CoreV1().Secrets(k.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return Workspace{}, objectError("Secret", k.Namespace, name, err)
	}

	ws := Workspace{Name: name}
	for _, key := range ConfigMapKeys {
		value, ok := cm.Data[key]
		if !ok || strings.TrimSpace(value) == "" {
			return Workspace{}, missing(name, "ConfigMap", key)
		}
		switch key {
		case KeyProjectNumber:
			ws.ProjectNumber = value
		case KeySuccessColumn:
			ws.SuccessColumn = value
		case KeyFailureColumn:
			ws.FailureColumn = value
		}
	}

	ws.Token = string(secret.Data[KeyToken])
	if ws.Token != "" {
		// A static token replaces the App fields, so a migration to a real
		// installation does not need both.
		return ws, nil
	}
	for _, key := range SecretKeys {
		value := secret.Data[key]
		if len(value) == 0 {
			return Workspace{}, missing(name, "Secret", key)
		}
		switch key {
		case KeyAppID:
			ws.AppID = string(value)
		case KeyInstallationID:
			ws.InstallationID = string(value)
		case KeyPrivateKey:
			ws.PrivateKey = string(value)
		case KeyWebhookSecret:
			ws.WebhookSecret = string(value)
		}
	}
	return ws, nil
}

// missing names the object and the key, because the operator has to create it
// and a generic "not configured" message sends them to the wrong place.
func missing(name, kind, key string) error {
	return fmt.Errorf("%w: %s %s has no %q", ErrNotConfigured, kind, name, key)
}

// objectError keeps a missing object distinguishable from a read that failed:
// the first is the owner's to fix, the second is worth another attempt.
func objectError(kind, namespace, name string, err error) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: %s %s/%s: %v", ErrNotConfigured, kind, namespace, name, err)
	}
	return fmt.Errorf("board config: %s %s/%s: %w", kind, namespace, name, err)
}
