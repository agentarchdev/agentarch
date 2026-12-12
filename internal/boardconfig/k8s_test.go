package boardconfig

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testNamespace = "control-plane"

func objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: testNamespace}
}

// workspaceObjects builds the pair of objects a provisioned workspace has.
func workspaceObjects(workspaceID string, secretData map[string][]byte) (*corev1.ConfigMap, *corev1.Secret) {
	name := Prefix + workspaceID
	return &corev1.ConfigMap{
		ObjectMeta: objectMeta(name),
		Data: map[string]string{
			KeyProjectNumber: "7",
			KeySuccessColumn: "Review",
			KeyFailureColumn: "Blocked",
		},
	}, &corev1.Secret{
		ObjectMeta: objectMeta(name),
		Data:       secretData,
	}
}

func TestResolveWithStaticToken(t *testing.T) {
	cm, secret := workspaceObjects("ws-1", map[string][]byte{KeyToken: []byte("ghp_local")})
	client := fake.NewSimpleClientset(cm, secret)

	ws, err := (K8s{Client: client, Namespace: testNamespace}).Resolve(context.Background(), "ws-1")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ws.Name != "agentarch-board-ws-1" {
		t.Fatalf("name = %q, want agentarch-board-ws-1", ws.Name)
	}
	if ws.ProjectNumber != "7" || ws.SuccessColumn != "Review" || ws.FailureColumn != "Blocked" {
		t.Fatalf("workspace = %+v, want the configured mapping", ws)
	}
	if ws.Token != "ghp_local" {
		t.Fatalf("token = %q, want the static token", ws.Token)
	}
}

func TestResolveWithAppCredentials(t *testing.T) {
	cm, secret := workspaceObjects("ws-2", map[string][]byte{
		KeyAppID:          []byte("123"),
		KeyInstallationID: []byte("456"),
		KeyPrivateKey:     []byte("-----BEGIN RSA PRIVATE KEY-----\n"),
		KeyWebhookSecret:  []byte("hook"),
	})
	client := fake.NewSimpleClientset(cm, secret)

	ws, err := (K8s{Client: client, Namespace: testNamespace}).Resolve(context.Background(), "ws-2")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ws.AppID != "123" || ws.InstallationID != "456" || ws.WebhookSecret != "hook" {
		t.Fatalf("credentials = %+v, want the App fields", ws.Credentials)
	}
	if ws.Token != "" {
		t.Fatalf("token = %q, want empty so the platform mints one", ws.Token)
	}
}

func TestResolveMissingConfigMapNamesTheObject(t *testing.T) {
	_, err := (K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}).Resolve(context.Background(), "ws-3")
	if err == nil {
		t.Fatal("resolve succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "ConfigMap") || !strings.Contains(err.Error(), "agentarch-board-ws-3") {
		t.Fatalf("error = %q, want the object named", err)
	}
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("error = %q, want a not-configured classification", err)
	}
}

// A read that failed for another reason must stay retryable: a hiccup at the
// API server is not a workspace the owner forgot to create.
func TestResolveKeepsReadFailuresRetryable(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the server is currently unable to handle the request")
	})

	_, err := (K8s{Client: client, Namespace: testNamespace}).Resolve(context.Background(), "ws-6")
	if err == nil {
		t.Fatal("resolve succeeded, want an error")
	}
	if errors.Is(err, ErrNotConfigured) {
		t.Fatalf("error = %q, want a retryable classification", err)
	}
}

func TestResolveMissingKeyNamesTheKey(t *testing.T) {
	cm, secret := workspaceObjects("ws-4", map[string][]byte{KeyToken: []byte("t")})
	delete(cm.Data, KeySuccessColumn)
	client := fake.NewSimpleClientset(cm, secret)

	_, err := (K8s{Client: client, Namespace: testNamespace}).Resolve(context.Background(), "ws-4")
	if err == nil {
		t.Fatal("resolve succeeded, want an error")
	}
	if !strings.Contains(err.Error(), KeySuccessColumn) {
		t.Fatalf("error = %q, want the missing key named", err)
	}
}

func TestResolveMissingSecretKey(t *testing.T) {
	cm, secret := workspaceObjects("ws-5", map[string][]byte{KeyAppID: []byte("123")})
	client := fake.NewSimpleClientset(cm, secret)

	_, err := (K8s{Client: client, Namespace: testNamespace}).Resolve(context.Background(), "ws-5")
	if err == nil {
		t.Fatal("resolve succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "Secret") || !strings.Contains(err.Error(), KeyInstallationID) {
		t.Fatalf("error = %q, want the Secret and key named", err)
	}
}

func TestResolveRejectsAnEmptyWorkspace(t *testing.T) {
	if _, err := (K8s{Namespace: testNamespace}).Resolve(context.Background(), " "); err == nil {
		t.Fatal("resolve succeeded, want an error")
	}
}

// A pinned board mapping needs only the Secret: the deprecated ConfigMap can
// be absent and the credential still resolves.
func TestCredentialsNeedsNoConfigMap(t *testing.T) {
	_, secret := workspaceObjects("ws-1", map[string][]byte{KeyToken: []byte("ghp_local")})
	client := fake.NewSimpleClientset(secret)

	creds, err := (K8s{Client: client, Namespace: testNamespace}).Credentials(context.Background(), "ws-1")
	if err != nil {
		t.Fatalf("credentials: %v", err)
	}
	if creds.Token != "ghp_local" {
		t.Fatalf("token = %q, want the static token", creds.Token)
	}
}

func TestCredentialsMissingSecretIsNotConfigured(t *testing.T) {
	cm, _ := workspaceObjects("ws-1", nil)
	client := fake.NewSimpleClientset(cm)

	_, err := (K8s{Client: client, Namespace: testNamespace}).Credentials(context.Background(), "ws-1")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), "Secret control-plane/agentarch-board-ws-1") {
		t.Fatalf("error = %v, want the Secret named", err)
	}
}

func TestColumnFollowsTheRunStatus(t *testing.T) {
	cfg := Config{SuccessColumn: "Review", FailureColumn: "Blocked"}
	cases := map[string]string{
		"succeeded":        "Review",
		"failed":           "Blocked",
		"canceled":         "Blocked",
		"budget_exhausted": "Blocked",
	}
	for status, want := range cases {
		if got := cfg.Column(status); got != want {
			t.Fatalf("Column(%q) = %q, want %q", status, got, want)
		}
	}
}
