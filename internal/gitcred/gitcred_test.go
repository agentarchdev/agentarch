package gitcred

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func secret(workspace string, data map[string]string) *corev1.Secret {
	values := make(map[string][]byte, len(data))
	for key, value := range data {
		values[key] = []byte(value)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: Prefix + workspace, Namespace: "control-plane"},
		Data:       values,
	}
}

func TestCredentialsReadsTheWorkspaceSecret(t *testing.T) {
	client := fake.NewClientset(secret("ws-1", map[string]string{
		KeyAppID:          "1234",
		KeyInstallationID: "5678",
		KeyPrivateKey:     "-----BEGIN RSA PRIVATE KEY-----",
	}))
	reader := K8s{Client: client, Namespace: "control-plane"}

	creds, err := reader.Credentials(context.Background(), "ws-1")
	if err != nil {
		t.Fatalf("Credentials() unexpected error: %v", err)
	}
	if creds.AppID != "1234" || creds.InstallationID != "5678" {
		t.Fatalf("Credentials() = %+v, want the Secret values", creds)
	}
}

func TestCredentialsNamesAMissingSecret(t *testing.T) {
	reader := K8s{Client: fake.NewClientset(), Namespace: "control-plane"}

	_, err := reader.Credentials(context.Background(), "ws-1")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Credentials() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), "control-plane/agentarch-git-ws-1") {
		t.Fatalf("Credentials() error = %v, want the Secret named", err)
	}
}

func TestCredentialsNamesAMissingKey(t *testing.T) {
	client := fake.NewClientset(secret("ws-1", map[string]string{
		KeyAppID:          "1234",
		KeyInstallationID: "5678",
	}))
	reader := K8s{Client: client, Namespace: "control-plane"}

	_, err := reader.Credentials(context.Background(), "ws-1")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Credentials() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), `has no "private_key"`) {
		t.Fatalf("Credentials() error = %v, want the missing key named", err)
	}
}

func TestTokenRequiresAConfiguredSource(t *testing.T) {
	minter := &Minter{}
	_, err := minter.Token(context.Background(), "ws-1", "agentarchdev/agentarch")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Token() error = %v, want ErrNotConfigured", err)
	}
}

func TestTokenRefusesARepositoryThePlatformDidNotChoose(t *testing.T) {
	minter := &Minter{
		Credentials:  stubCredentials{},
		Tokens:       nil,
		Repositories: map[string][]string{"ws-1": {"agentarchdev/agentarch"}},
	}
	// The mapping check runs before any credential work, so a nil token
	// source never panics here.
	minter.Credentials = stubCredentials{}
	_, err := minter.Token(context.Background(), "ws-1", "attacker/agentarch")
	if err == nil || !strings.Contains(err.Error(), "is configured for agentarchdev/agentarch") {
		t.Fatalf("Token() error = %v, want the mapping refusal", err)
	}
}

func TestTokenAllowsAnyRepositoryInWorkspaceAllowlist(t *testing.T) {
	minter := &Minter{
		Credentials:  stubCredentials{},
		Repositories: map[string][]string{"ws-1": {"acme/one", "acme/two"}},
	}
	if !repositoryAllowed(minter.Repositories["ws-1"], "ACME/Two") {
		t.Fatal("repositoryAllowed() = false, want a case-insensitive match")
	}
	_, err := minter.Token(context.Background(), "ws-1", "acme/three")
	if err == nil || !strings.Contains(err.Error(), "acme/one, acme/two") {
		t.Fatalf("Token() error = %v, want the allowlist refusal naming both repositories", err)
	}
}

func TestTokenRefusesAMalformedRepository(t *testing.T) {
	minter := &Minter{Credentials: stubCredentials{}}
	_, err := minter.Token(context.Background(), "ws-1", "agentarchdev")
	if err == nil || !strings.Contains(err.Error(), "is not owner/name") {
		t.Fatalf("Token() error = %v, want the shape refusal", err)
	}
}

func TestSplitRepository(t *testing.T) {
	cases := []struct {
		in    string
		owner string
		name  string
		ok    bool
	}{
		{"agentarchdev/agentarch", "agentarchdev", "agentarch", true},
		{"owner/repo/extra", "", "", false},
		{"agentarchdev/", "", "", false},
		{"/agentarch", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range cases {
		owner, name, ok := splitRepository(tc.in)
		if ok != tc.ok || owner != tc.owner || name != tc.name {
			t.Fatalf("splitRepository(%q) = %q, %q, %v; want %q, %q, %v",
				tc.in, owner, name, ok, tc.owner, tc.name, tc.ok)
		}
	}
}

// The run token must never carry a permission that could change workflows,
// actions, secrets, or the repository itself.
func TestPermissionSetIsTheNarrowGrant(t *testing.T) {
	want := map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"checks":        "read",
		"metadata":      "read",
	}
	if len(permissionSet) != len(want) {
		t.Fatalf("permissionSet = %v, want exactly %v", permissionSet, want)
	}
	for name, level := range want {
		if permissionSet[name] != level {
			t.Fatalf("permissionSet[%q] = %q, want %q", name, permissionSet[name], level)
		}
	}
}

type stubCredentials struct{}

func (stubCredentials) Credentials(context.Context, string) (Credentials, error) {
	return Credentials{AppID: "1", InstallationID: "2", PrivateKey: "key"}, nil
}

// A verify token reads the repository and can never change it.
func TestReadOnlyPermissionSetHasNoWrite(t *testing.T) {
	want := map[string]string{
		"contents": "read",
		"checks":   "read",
		"metadata": "read",
	}
	if len(readOnlyPermissionSet) != len(want) {
		t.Fatalf("readOnlyPermissionSet = %v, want exactly %v", readOnlyPermissionSet, want)
	}
	for name, level := range want {
		if readOnlyPermissionSet[name] != level {
			t.Fatalf("readOnlyPermissionSet[%q] = %q, want %q", name, readOnlyPermissionSet[name], level)
		}
	}
	for name, level := range readOnlyPermissionSet {
		if level != "read" {
			t.Fatalf("readOnlyPermissionSet[%q] = %q, want read-only", name, level)
		}
	}
}
