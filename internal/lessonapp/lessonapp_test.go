package lessonapp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
)

func testLessonSecret(data map[string]string) *corev1.Secret {
	values := make(map[string][]byte, len(data))
	for key, value := range data {
		values[key] = []byte(value)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: SecretName, Namespace: "control-plane"},
		Data:       values,
	}
}

func testPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return string(pem.EncodeToMemory(block))
}

func TestCredentialsReadsTheLessonSecret(t *testing.T) {
	key := testPrivateKey(t)
	client := fake.NewClientset(testLessonSecret(map[string]string{
		KeyAppID:          "1234",
		KeyInstallationID: "5678",
		KeyPrivateKey:     key,
	}))
	reader := K8s{Client: client, Namespace: "control-plane"}

	creds, err := reader.Credentials(context.Background())
	if err != nil {
		t.Fatalf("Credentials() unexpected error: %v", err)
	}
	if creds.AppID != "1234" || creds.InstallationID != "5678" ||
		creds.PrivateKey != strings.TrimSpace(key) {
		t.Fatalf("Credentials() = %+v, want the Secret values", creds)
	}
}

func TestCredentialsRejectsMalformedValuesWithoutPrintingThem(t *testing.T) {
	otherKey := testPrivateKey(t)
	cases := map[string]struct {
		key   string
		value string
	}{
		"non-numeric app id":       {KeyAppID, "not-a-number"},
		"negative app id":          {KeyAppID, "-12"},
		"non-numeric installation": {KeyInstallationID, "install-abc"},
		"no private key pem":       {KeyPrivateKey, "not-a-pem-private-key"},
		"truncated private key":    {KeyPrivateKey, "-----BEGIN RSA PRIVATE KEY-----"},
		"non-rsa private key":      {KeyPrivateKey, testECPrivateKey(t)},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			data := map[string]string{
				KeyAppID:          "1234",
				KeyInstallationID: "5678",
				KeyPrivateKey:     otherKey,
			}
			data[tt.key] = tt.value
			reader := K8s{Client: fake.NewClientset(testLessonSecret(data)), Namespace: "control-plane"}
			_, err := reader.Credentials(context.Background())
			if !errors.Is(err, ErrNotConfigured) {
				t.Fatalf("Credentials() error = %v, want ErrNotConfigured", err)
			}
			if !strings.Contains(err.Error(), "control-plane/agentarch-lessons") ||
				!strings.Contains(err.Error(), `"`+tt.key+`"`) {
				t.Fatalf("Credentials() error = %v, want the Secret and %q named", err, tt.key)
			}
			if strings.Contains(err.Error(), tt.value) {
				t.Fatalf("Credentials() error leaked the malformed value: %v", err)
			}
			for _, other := range []string{"1234", "5678"} {
				if strings.Contains(err.Error(), other) {
					t.Fatalf("Credentials() error leaked a Secret value: %v", err)
				}
			}
		})
	}
}

func testECPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal EC key: %v", err)
	}
	block := &pem.Block{Type: "PRIVATE KEY", Bytes: der}
	return string(pem.EncodeToMemory(block))
}

func TestCredentialsNamesAMissingSecret(t *testing.T) {
	reader := K8s{Client: fake.NewClientset(), Namespace: "control-plane"}
	_, err := reader.Credentials(context.Background())
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Credentials() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), "control-plane/agentarch-lessons") {
		t.Fatalf("Credentials() error = %v, want the Secret named", err)
	}
}

func TestCredentialsNamesAMissingKeyWithoutLeakingValues(t *testing.T) {
	client := fake.NewClientset(testLessonSecret(map[string]string{
		KeyAppID:          "1234",
		KeyInstallationID: "5678",
		// The Secret exists with other values; none may appear in the error.
		KeyPrivateKey: "   ",
	}))
	reader := K8s{Client: client, Namespace: "control-plane"}
	_, err := reader.Credentials(context.Background())
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Credentials() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), `has no "private_key"`) {
		t.Fatalf("Credentials() error = %v, want the missing key named", err)
	}
	for _, secret := range []string{"1234", "5678"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("Credentials() error leaked a Secret value: %v", err)
		}
	}
}

func TestCredentialsRequiresClientAndNamespace(t *testing.T) {
	if _, err := (K8s{}).Credentials(context.Background()); err == nil {
		t.Fatal("Credentials() without a client succeeded")
	}
	if _, err := (K8s{Client: fake.NewClientset()}).Credentials(context.Background()); err == nil {
		t.Fatal("Credentials() without a namespace succeeded")
	}
}

func TestTokenSourceMintsOnlyTheConfigurationRepositoryGrant(t *testing.T) {
	var (
		gotPath   string
		gotMethod string
		gotAuth   string
		scope     map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotAuth = r.URL.Path, r.Method, r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&scope); err != nil {
			t.Errorf("decode token scope: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_lesson","expires_at":"2026-12-14T17:00:00Z"}`))
	}))
	defer server.Close()

	source := TokenSource{
		Credentials: staticLessonCredentials{creds: Credentials{
			AppID: "1234", InstallationID: "5678", PrivateKey: testPrivateKey(t),
		}},
		Tokens: githubapp.New(server.URL, server.Client()),
	}
	token, err := source.Token(context.Background())
	if err != nil {
		t.Fatalf("Token() unexpected error: %v", err)
	}
	if token != "ghs_lesson" {
		t.Fatalf("token = %q, want minted token", token)
	}
	if gotMethod != http.MethodPost || gotPath != "/app/installations/5678/access_tokens" {
		t.Fatalf("token request = %s %s", gotMethod, gotPath)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") {
		t.Fatalf("Authorization = %q, want a Bearer App JWT", gotAuth)
	}
	repositories, ok := scope["repositories"].([]any)
	if !ok || len(repositories) != 1 || repositories[0] != ConfigRepositoryName {
		t.Fatalf("scope repositories = %#v, want only %q", scope["repositories"], ConfigRepositoryName)
	}
	permissions, ok := scope["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("scope permissions = %#v, want an object", scope["permissions"])
	}
	want := map[string]string{
		"contents": "write", "pull_requests": "write", "metadata": "read",
	}
	if len(permissions) != len(want) {
		t.Fatalf("scope permissions = %v, want exactly %v", permissions, want)
	}
	for name, level := range want {
		if permissions[name] != level {
			t.Fatalf("scope permission %q = %v, want %q", name, permissions[name], level)
		}
	}
	for _, forbidden := range []string{
		"workflows", "actions", "secrets", "administration", "members", "issues",
	} {
		if _, exists := permissions[forbidden]; exists {
			t.Fatalf("scope carries forbidden permission %q: %v", forbidden, permissions)
		}
	}
}

func TestTokenSourceValidatesProviderCredentialsWithoutLeakingValues(t *testing.T) {
	source := TokenSource{
		Credentials: staticLessonCredentials{creds: Credentials{
			AppID: "not-an-app-id", InstallationID: "5678", PrivateKey: testPrivateKey(t),
		}},
		Tokens: githubapp.New("http://127.0.0.1:1", nil),
	}
	_, err := source.Token(context.Background())
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Token() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), "Secret control-plane/agentarch-lessons") ||
		!strings.Contains(err.Error(), `"app_id"`) {
		t.Fatalf("Token() error = %v, want the namespaced Secret and app_id named", err)
	}
	if strings.Contains(err.Error(), "not-an-app-id") {
		t.Fatalf("Token() error leaked the malformed value: %v", err)
	}
}

func TestTokenSourceUsesItsNamespaceInProviderValidationErrors(t *testing.T) {
	source := TokenSource{
		Credentials: staticLessonCredentials{creds: Credentials{
			AppID: "1234", InstallationID: "5678", PrivateKey: "not-a-pem",
		}},
		Tokens:    githubapp.New("http://127.0.0.1:1", nil),
		Namespace: "lesson-ops",
	}
	_, err := source.Token(context.Background())
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Token() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), `Secret lesson-ops/agentarch-lessons has invalid "private_key"`) {
		t.Fatalf("Token() error = %v, want the configured namespace and key named", err)
	}
}

func TestTokenSourceRequiresConfigurationAndCredentials(t *testing.T) {
	if _, err := (TokenSource{}).Token(context.Background()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Token() error = %v, want ErrNotConfigured", err)
	}
	source := TokenSource{
		Credentials: failingLessonCredentials{},
		Tokens:      githubapp.New("http://127.0.0.1:1", nil),
	}
	if _, err := source.Token(context.Background()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Token() error = %v, want ErrNotConfigured from credentials", err)
	}
}

func TestPermissionsIsTheExactLeastPrivilegeGrant(t *testing.T) {
	permissions := Permissions()
	want := map[string]string{
		"contents": "write", "pull_requests": "write", "metadata": "read",
	}
	if len(permissions) != len(want) {
		t.Fatalf("Permissions() = %v, want exactly %v", permissions, want)
	}
	for name, level := range want {
		if permissions[name] != level {
			t.Fatalf("Permissions()[%q] = %q, want %q", name, permissions[name], level)
		}
	}
	// A caller mutating the returned map must not change the package grant.
	permissions["administration"] = "write"
	if _, exists := Permissions()["administration"]; exists {
		t.Fatal("Permissions() returned a shared map")
	}
}

type staticLessonCredentials struct{ creds Credentials }

func (s staticLessonCredentials) Credentials(context.Context) (Credentials, error) {
	return s.creds, nil
}

type failingLessonCredentials struct{}

func (failingLessonCredentials) Credentials(context.Context) (Credentials, error) {
	return Credentials{}, ErrNotConfigured
}
