package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/agentarchdev/agentarch/internal/mcpconfig"
	"github.com/agentarchdev/agentarch/internal/sandbox"
)

const (
	testNamespace    = "control-plane"
	testTemplate     = "agent-run"
	testRunID        = "abc-123"
	testGatewayURL   = "http://agentgateway.agentgateway-system.svc/v1"
	testOTLPEndpoint = "http://otel-collector.control-plane.svc:4318"
	testSecretKey    = "sk-test-provider-key-never-log"
	testClaimsJWT    = "eyJhbGciOiJFUzI1NiJ9.test.signature"
	testModel        = "deepseek-chat"
	testKeyAlias     = "run-" + testRunID
)

var fixedNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func templateObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sandboxTemplateAPIVersion,
		"kind":       "SandboxTemplate",
		"metadata": map[string]any{
			"name":      testTemplate,
			"namespace": testNamespace,
		},
		"spec": map[string]any{
			"podTemplate": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"template": "agent-run"}},
				"spec": map[string]any{
					"automountServiceAccountToken": false,
					"restartPolicy":                "Never",
					"containers": []any{
						map[string]any{
							"name":    "agent",
							"image":   "busybox:1.36",
							"command": []any{"sh", "-c", "echo agentarch-run-started; sleep 20"},
							"env": []any{
								map[string]any{"name": "TEMPLATE_MARKER", "value": "kept"},
								// A drifted template entry must be replaced, not duplicated.
								map[string]any{"name": "OPENAI_API_KEY", "value": "would-be-wrong"},
							},
						},
					},
				},
			},
		},
	}}
}

func newFakeClient(t *testing.T, objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schemaGVR]string{
			sandboxGVR:         "SandboxList",
			sandboxTemplateGVR: "SandboxTemplateList",
			secretGVR:          "SecretList",
			podGVR:             "PodList",
		},
		objects...,
	)
	// The API server assigns the Sandbox UID; the fake does not. Without it
	// the adapter would (correctly) refuse to write the ownerReference.
	client.PrependReactor("create", "sandboxes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if !ok {
			return false, nil, nil
		}
		object.SetUID(types.UID("sandbox-uid-1"))
		return false, nil, nil
	})
	return client
}

func newTestAdapter(t *testing.T, client *dynamicfake.FakeDynamicClient) *Adapter {
	t.Helper()
	adapter, err := New(Config{
		Client:       client,
		Namespace:    testNamespace,
		TemplateName: testTemplate,
		GatewayURL:   testGatewayURL,
		OTLPEndpoint: testOTLPEndpoint,
		Now:          func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	return adapter
}

func testRequest() sandbox.RunRequest {
	return sandbox.RunRequest{
		RunID:      testRunID,
		Namespace:  testNamespace,
		SecretName: "run-" + testRunID,
		Key:        testSecretKey,
		Claims:     testClaimsJWT,
		Model:      testModel,
		KeyAlias:   testKeyAlias,
		Attributes: sandbox.Attributes{
			WorkspaceID: "ws-1",
			ProjectID:   "proj-1",
			SpecID:      "spec-1",
			Agent:       "coder",
		},
		Timeout: 10 * time.Minute,
	}
}

func TestCreateWritesSecretAndSandbox(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()

	ref, err := adapter.Create(ctx, testRequest())
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	wantName := "run-" + testRunID
	if ref.Namespace != testNamespace || ref.Name != wantName {
		t.Fatalf("Create() ref = %+v, want %s/%s", ref, testNamespace, wantName)
	}

	secret, err := client.Resource(secretGVR).Namespace(testNamespace).
		Get(ctx, "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Secret unexpected error: %v", err)
	}
	stringData, found, err := unstructured.NestedStringMap(secret.Object, "stringData")
	if err != nil || !found {
		t.Fatalf("Secret stringData missing: %v", err)
	}
	if stringData[secretKeyOpenAI] != testSecretKey {
		t.Fatalf("Secret %s = %q, want the run key", secretKeyOpenAI, stringData[secretKeyOpenAI])
	}
	if stringData[secretKeyClaims] != testClaimsJWT {
		t.Fatalf("Secret %s = %q, want the claims JWT", secretKeyClaims, stringData[secretKeyClaims])
	}
	owners := secret.GetOwnerReferences()
	if len(owners) != 1 {
		t.Fatalf("Secret ownerReferences = %+v, want exactly one", owners)
	}
	owner := owners[0]
	if owner.APIVersion != sandboxAPIVersion || owner.Kind != "Sandbox" ||
		owner.Name != wantName || owner.UID != "sandbox-uid-1" {
		t.Fatalf("Secret ownerReference = %+v, want Sandbox %s with the platform uid", owner, wantName)
	}

	object, err := client.Resource(sandboxGVR).Namespace(testNamespace).
		Get(ctx, wantName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Sandbox unexpected error: %v", err)
	}
	if mode, _, _ := unstructured.NestedString(object.Object, "spec", "operatingMode"); mode != "Running" {
		t.Fatalf("spec.operatingMode = %q, want Running", mode)
	}
	if policy, _, _ := unstructured.NestedString(object.Object, "spec", "shutdownPolicy"); policy != "Delete" {
		t.Fatalf("spec.shutdownPolicy = %q, want Delete", policy)
	}
	wantShutdown := fixedNow.Add(10 * time.Minute).Format(time.RFC3339)
	if shutdown, _, _ := unstructured.NestedString(object.Object, "spec", "shutdownTime"); shutdown != wantShutdown {
		t.Fatalf("spec.shutdownTime = %q, want %q", shutdown, wantShutdown)
	}
	labels := object.GetLabels()
	if labels["agentarch.run/id"] != testRunID || labels["agentarch.workspace"] != "ws-1" ||
		labels["agentarch.project"] != "proj-1" {
		t.Fatalf("Sandbox labels = %v, want the run identifiers", labels)
	}

	containers, found, err := unstructured.NestedSlice(object.Object, "spec", "podTemplate", "spec", "containers")
	if err != nil || !found || len(containers) != 1 {
		t.Fatalf("copied containers = %v (found %v, err %v), want one", containers, found, err)
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		t.Fatal("container is not an object")
	}
	if image, _, _ := unstructured.NestedString(container, "image"); image != "busybox:1.36" {
		t.Fatalf("container.image = %q, want the template image", image)
	}
	if restart, _, _ := unstructured.NestedString(object.Object, "spec", "podTemplate", "spec", "restartPolicy"); restart != "Never" {
		t.Fatalf("restartPolicy = %q, want the copied Never", restart)
	}
	if automount, _, _ := unstructured.NestedBool(object.Object, "spec", "podTemplate", "spec", "automountServiceAccountToken"); automount {
		t.Fatal("automountServiceAccountToken = true, want the copied false")
	}

	env := envByName(t, container)
	if got := env["OPENAI_BASE_URL"]["value"]; got != testGatewayURL {
		t.Fatalf("OPENAI_BASE_URL = %v, want %q", got, testGatewayURL)
	}
	assertSecretRef(t, env, "OPENAI_API_KEY", "run-"+testRunID, "OPENAI_API_KEY")
	assertSecretRef(t, env, "AGENTARCH_CLAIMS_JWT", "run-"+testRunID, "AGENTARCH_CLAIMS_JWT")
	if _, literal := env["OPENAI_API_KEY"]["value"]; literal {
		t.Fatal("OPENAI_API_KEY has a literal value, want valueFrom.secretKeyRef")
	}
	if got := env["OTEL_EXPORTER_OTLP_ENDPOINT"]["value"]; got != testOTLPEndpoint {
		t.Fatalf("OTEL_EXPORTER_OTLP_ENDPOINT = %v, want %q", got, testOTLPEndpoint)
	}
	resourceAttrs, _ := env["OTEL_RESOURCE_ATTRIBUTES"]["value"].(string)
	for _, want := range []string{
		"org.workspace_id=ws-1",
		"app.project_id=proj-1",
		"app.spec_id=spec-1",
		"gen_ai.agent.name=coder",
		"user_api_key_alias=" + testKeyAlias,
	} {
		if !strings.Contains(resourceAttrs, want) {
			t.Fatalf("OTEL_RESOURCE_ATTRIBUTES = %q, want %q", resourceAttrs, want)
		}
	}
	otelResource, _ := env["AGENTARCH_OTEL_RESOURCE"]["value"].(string)
	for _, want := range []string{
		`"key":"org.workspace_id","value":{"stringValue":"ws-1"}`,
		`"key":"app.project_id","value":{"stringValue":"proj-1"}`,
		`"key":"gen_ai.agent.name","value":{"stringValue":"coder"}`,
		`"key":"user_api_key_alias","value":{"stringValue":"` + testKeyAlias + `"}`,
		`"key":"agentarch.run.id","value":{"stringValue":"` + testRunID + `"}`,
		`"key":"k8s.namespace.name","value":{"stringValue":"` + testNamespace + `"}`,
		`"key":"k8s.pod.name","value":{"stringValue":"run-` + testRunID + `"}`,
	} {
		if !strings.Contains(otelResource, want) {
			t.Fatalf("AGENTARCH_OTEL_RESOURCE = %q, want %q", otelResource, want)
		}
	}
	if got := env["AGENTARCH_MODEL"]["value"]; got != testModel {
		t.Fatalf("AGENTARCH_MODEL = %v, want %q", got, testModel)
	}
	spanAttrs, _ := env["AGENTARCH_OTEL_SPAN_ATTRS"]["value"].(string)
	if strings.HasPrefix(spanAttrs, "[") || strings.HasSuffix(spanAttrs, "]") {
		t.Fatalf("AGENTARCH_OTEL_SPAN_ATTRS = %q, want array contents without brackets", spanAttrs)
	}
	for _, want := range []string{
		`"key":"gen_ai.operation.name","value":{"stringValue":"chat"}`,
		`"key":"gen_ai.request.model","value":{"stringValue":"` + testModel + `"}`,
	} {
		if !strings.Contains(spanAttrs, want) {
			t.Fatalf("AGENTARCH_OTEL_SPAN_ATTRS = %q, want %q", spanAttrs, want)
		}
	}
	if _, kept := env["TEMPLATE_MARKER"]; !kept {
		t.Fatal("template env TEMPLATE_MARKER was dropped, want it preserved")
	}
	// An unresolved agent leaves the template's stub behavior: no instruction
	// or skill env is injected, so the runner's shell default applies.
	if _, ok := env[envInstructions]; ok {
		t.Fatal("AGENTARCH_INSTRUCTIONS is set for an empty agent")
	}
	if _, ok := env[envSkills]; ok {
		t.Fatal("AGENTARCH_SKILLS is set for an empty agent")
	}

	// The provider key must exist only in the Secret, never in the Sandbox
	// spec or its env literals.
	rendered, err := json.Marshal(object.Object)
	if err != nil {
		t.Fatalf("marshal Sandbox: %v", err)
	}
	if strings.Contains(string(rendered), testSecretKey) {
		t.Fatal("Sandbox spec contains the provider key, want no literal")
	}
}

func TestCreateOverridesImage(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	req := testRequest()
	req.Image = "busybox:custom"

	if _, err := adapter.Create(context.Background(), req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	containers, _, _ := unstructured.NestedSlice(
		mustGetSandbox(t, client).Object, "spec", "podTemplate", "spec", "containers",
	)
	container := containers[0].(map[string]any)
	if image, _, _ := unstructured.NestedString(container, "image"); image != "busybox:custom" {
		t.Fatalf("container.image = %q, want the request override", image)
	}
}

// The template's shell runner belongs to a catalogue image. A team image is
// the harness, so the adapter must not force the shell over its entrypoint.
func TestCreateKeepsTheTemplateCommandForACatalogueImage(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	req := testRequest()
	req.Image = "busybox:custom"
	req.TeamImage = false

	if _, err := adapter.Create(context.Background(), req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	container := agentContainer(t, mustGetSandbox(t, client))
	command, found, _ := unstructured.NestedSlice(container, "command")
	if !found || len(command) == 0 {
		t.Fatal("catalogue image lost the template command")
	}
}

func TestCreateOmitsTheTemplateCommandForATeamImage(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	req := testRequest()
	req.Image = "ghcr.io/acme/runner@sha256:" + strings.Repeat("a", 64)
	req.TeamImage = true

	if _, err := adapter.Create(context.Background(), req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	container := agentContainer(t, mustGetSandbox(t, client))
	if _, found := container["command"]; found {
		t.Fatal("team image kept the template command, want the image entrypoint")
	}
	if _, found := container["args"]; found {
		t.Fatal("team image kept the template args, want the image entrypoint")
	}
}

// A run with skill content and MCP servers mounts both read-only, sets the
// env that points at them, and renders mcp.json only into the run Secret.
func TestCreateMountsSkillsAndMCP(t *testing.T) {
	const token = "s3cret-mcp-token-never-in-the-spec"
	client := newFakeClient(t, templateObject(), credentialSecret("agentarch-mcp-ws-1-github", token))
	adapter := newTestAdapter(t, client)
	req := testRequest()
	req.Image = "ghcr.io/acme/runner@sha256:" + strings.Repeat("a", 64)
	req.TeamImage = true
	req.Skills = []string{"go-testing"}
	req.SkillsConfigMap = "agentarch-factory-skills-ws-1-abc123"
	req.MCPServers = map[string]mcpconfig.Server{
		"github": {
			Endpoint:   "https://mcp.acme.internal/github",
			Transport:  "http",
			Credential: "github",
		},
	}

	if _, err := adapter.Create(context.Background(), req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}

	secret, err := client.Resource(secretGVR).Namespace(testNamespace).
		Get(context.Background(), "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Secret unexpected error: %v", err)
	}
	stringData, _, _ := unstructured.NestedStringMap(secret.Object, "stringData")
	rendered := stringData[secretKeyMCP]
	for _, want := range []string{
		`"mcpServers"`, `"url": "https://mcp.acme.internal/github"`,
		`"Authorization": "Bearer ` + token + `"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("mcp.json = %q, want %q", rendered, want)
		}
	}

	sandbox := mustGetSandbox(t, client)
	container := agentContainer(t, sandbox)
	env := envByName(t, container)
	if got := env[envSkillsDir]["value"]; got != skillsPath {
		t.Fatalf("%s = %v, want %q", envSkillsDir, got, skillsPath)
	}
	if got := env[envMCPConfig]["value"]; got != mcpPath+"/"+mcpFile {
		t.Fatalf("%s = %v, want the mounted path", envMCPConfig, got)
	}
	if got := env[envHome]["value"]; got != homePath {
		t.Fatalf("%s = %v, want %q", envHome, got, homePath)
	}

	mounts := mountsByPath(t, container)
	for path, wantReadOnly := range map[string]bool{
		"/tmp":     false,
		homePath:   false,
		skillsPath: true,
		mcpPath:    true,
	} {
		mount, ok := mounts[path]
		if !ok {
			t.Fatalf("no mount at %s; mounts = %v", path, mounts)
		}
		readOnly, _ := mount["readOnly"].(bool)
		if readOnly != wantReadOnly {
			t.Fatalf("mount %s readOnly = %v, want %v", path, readOnly, wantReadOnly)
		}
	}

	volumes := volumesByName(t, sandbox)
	skillsVolume, _ := volumes[volumeSkills]["configMap"].(map[string]any)
	if skillsVolume["name"] != req.SkillsConfigMap {
		t.Fatalf("skills volume = %v, want ConfigMap %q", volumes[volumeSkills], req.SkillsConfigMap)
	}
	for _, name := range []string{volumeTmp, volumeHome} {
		if _, ok := volumes[name]["emptyDir"]; !ok {
			t.Fatalf("volume %s is not an emptyDir: %v", name, volumes[name])
		}
	}
	mcpVolume, _ := volumes[volumeMCP]["secret"].(map[string]any)
	if mcpVolume["secretName"] != "run-"+testRunID {
		t.Fatalf("mcp volume = %v, want the run Secret", mcpVolume)
	}
	items, _ := mcpVolume["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("mcp volume items = %v, want only mcp.json", items)
	}
	item, _ := items[0].(map[string]any)
	if item["key"] != mcpFile || item["path"] != mcpFile {
		t.Fatalf("mcp volume item = %v, want key and path %q", item, mcpFile)
	}

	serialized, err := json.Marshal(sandbox.Object)
	if err != nil {
		t.Fatalf("marshal Sandbox: %v", err)
	}
	if strings.Contains(string(serialized), token) {
		t.Fatal("the Sandbox spec carries the MCP token, want it only in the run Secret")
	}
}

func TestCreateMissingMCPCredentialSecretNamesIt(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	req := testRequest()
	req.MCPServers = map[string]mcpconfig.Server{
		"github": {
			Endpoint:   "https://mcp.acme.internal/github",
			Transport:  "http",
			Credential: "github",
		},
	}
	_, err := adapter.Create(context.Background(), req)
	if err == nil {
		t.Fatal("Create() succeeded without the credential Secret")
	}
	for _, want := range []string{`mcp server "github"`, "agentarch-mcp-ws-1-github"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
	if _, err := client.Resource(secretGVR).Namespace(testNamespace).
		Get(context.Background(), "run-"+testRunID, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("run Secret was created: %v", err)
	}
}

// An unpullable image is reported from the pod at once, with the reference and
// the waiting reason, instead of waiting out the readiness budget.
func TestStatusReportsAnUnpullableImage(t *testing.T) {
	image := "ghcr.io/acme/runner@sha256:" + strings.Repeat("a", 64)
	client := newFakeClient(t, templateObject())
	seedSandbox(t, client, runSandboxObject())
	if _, err := client.Resource(podGVR).Namespace(testNamespace).
		Create(context.Background(), runPodObject(image, "ImagePullBackOff"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed Pod unexpected error: %v", err)
	}
	adapter := newTestAdapter(t, client)

	_, err := adapter.Status(context.Background(), sandbox.RunRef{Name: "run-" + testRunID})
	var pullErr *sandbox.ImagePullError
	if !errors.As(err, &pullErr) {
		t.Fatalf("Status() error = %v, want an ImagePullError", err)
	}
	if pullErr.Image != image || pullErr.Reason != "ImagePullBackOff" {
		t.Fatalf("ImagePullError = %+v, want the image and reason", pullErr)
	}
	if got := pullErr.Error(); got != "run pod cannot pull image "+image+": ImagePullBackOff" {
		t.Fatalf("message = %q, want the documented failure text", got)
	}
}

func TestImagePullProblemRecognisesEveryReason(t *testing.T) {
	for _, reason := range []string{"ImagePullBackOff", "ErrImagePull", "InvalidImageName"} {
		pod := map[string]any{
			"status": map[string]any{
				"containerStatuses": []any{
					map[string]any{
						"image": "ghcr.io/acme/runner:latest",
						"state": map[string]any{"waiting": map[string]any{"reason": reason}},
					},
				},
			},
		}
		got, image := imagePullProblem(pod)
		if got != reason || image != "ghcr.io/acme/runner:latest" {
			t.Fatalf("imagePullProblem() = %q, %q for %q", got, image, reason)
		}
	}
	creating := map[string]any{
		"status": map[string]any{
			"containerStatuses": []any{
				map[string]any{
					"state": map[string]any{"waiting": map[string]any{"reason": "ContainerCreating"}},
				},
			},
		},
	}
	if reason, _ := imagePullProblem(creating); reason != "" {
		t.Fatalf("imagePullProblem() = %q for a normal start, want none", reason)
	}
}

func TestCreateInjectsResolvedAgent(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	req := testRequest()
	req.Image = "ghcr.io/example/runner:1"
	req.Runtime = "stub-shell"
	req.ConfigVersion = "abc123def456"
	req.Instructions = "Reply with exactly: agentarch-run-ok"
	req.Skills = []string{"go-testing", "review"}
	req.Env = []sandbox.EnvVar{
		{Name: "AGENTARCH_RUNNER", Value: "stub-shell"},
		{Name: "BUNDLE_SECRET", SecretName: "bundle-secret", SecretKey: "token"},
		// A bundle entry cannot shadow a server-supplied value.
		{Name: "AGENTARCH_MODEL", Value: "should-not-win"},
	}

	if _, err := adapter.Create(context.Background(), req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	containers, _, _ := unstructured.NestedSlice(
		mustGetSandbox(t, client).Object, "spec", "podTemplate", "spec", "containers",
	)
	container := containers[0].(map[string]any)
	if image, _, _ := unstructured.NestedString(container, "image"); image != req.Image {
		t.Fatalf("container.image = %q, want the bundle image %q", image, req.Image)
	}
	env := envByName(t, container)
	want := map[string]string{
		"AGENTARCH_RUNNER": "stub-shell",
		envInstructions:    req.Instructions,
		envSkills:          "go-testing,review",
		envConfigVersion:   req.ConfigVersion,
		envRuntime:         req.Runtime,
		"AGENTARCH_MODEL":  testModel,
	}
	for name, value := range want {
		if got := env[name]["value"]; got != value {
			t.Fatalf("%s = %v, want %q", name, got, value)
		}
	}
	assertSecretRef(t, env, "BUNDLE_SECRET", "bundle-secret", "token")
}

func TestCreateWithoutTemplate(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t))
	_, err := adapter.Create(context.Background(), testRequest())
	if !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("Create() error = %v, want ErrTemplateNotFound", err)
	}
}

func TestCreateRollsBackSecretWhenSandboxFails(t *testing.T) {
	client := newFakeClient(t, templateObject())
	client.PrependReactor("create", "sandboxes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("admission rejected"))
	})
	adapter := newTestAdapter(t, client)

	if _, err := adapter.Create(context.Background(), testRequest()); err == nil {
		t.Fatal("Create() succeeded, want the admission error")
	}
	_, err := client.Resource(secretGVR).Namespace(testNamespace).
		Get(context.Background(), "run-"+testRunID, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Secret still exists after a failed Create: err = %v", err)
	}
}

func TestCreateRequiresKeyAndTimeout(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t, templateObject()))
	missingKey := testRequest()
	missingKey.Key = ""
	if _, err := adapter.Create(context.Background(), missingKey); err == nil {
		t.Fatal("Create() without a key succeeded")
	}
	noTimeout := testRequest()
	noTimeout.Timeout = 0
	if _, err := adapter.Create(context.Background(), noTimeout); err == nil {
		t.Fatal("Create() without a timeout succeeded")
	}
}

func TestStatusMapsObservedConditions(t *testing.T) {
	tests := []struct {
		name       string
		conditions []any
		want       sandbox.RunState
	}{
		{name: "pending", want: sandbox.RunPending},
		{
			name: "running",
			conditions: []any{
				condition("Ready", "True", "DependenciesReady"),
			},
			want: sandbox.RunRunning,
		},
		{
			name: "succeeded",
			conditions: []any{
				condition("Ready", "False", "PodSucceeded"),
				condition("Finished", "True", "PodSucceeded"),
			},
			want: sandbox.RunSucceeded,
		},
		{
			name: "failed",
			conditions: []any{
				condition("Finished", "True", "PodFailed"),
			},
			want: sandbox.RunFailed,
		},
		{
			name: "canceled",
			conditions: []any{
				condition("Suspended", "True", "Suspended"),
			},
			want: sandbox.RunCanceled,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			object := sandboxObject("run-" + testRunID)
			if test.conditions != nil {
				object.Object["status"] = map[string]any{"conditions": test.conditions}
			}
			client := newFakeClient(t)
			seedSandbox(t, client, object)
			adapter := newTestAdapter(t, client)

			got, err := adapter.Status(context.Background(), sandbox.RunRef{
				Namespace: testNamespace, Name: "run-" + testRunID,
			})
			if err != nil {
				t.Fatalf("Status() unexpected error: %v", err)
			}
			if got != test.want {
				t.Fatalf("Status() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestStatusUnknownRun(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t))
	_, err := adapter.Status(context.Background(), sandbox.RunRef{Name: "run-missing"})
	if !errors.Is(err, sandbox.ErrRunNotFound) {
		t.Fatalf("Status() error = %v, want ErrRunNotFound", err)
	}
}

func TestStatusRejectsMalformedConditions(t *testing.T) {
	object := sandboxObject("run-" + testRunID)
	object.Object["status"] = map[string]any{"conditions": "not-a-list"}
	client := newFakeClient(t)
	seedSandbox(t, client, object)
	adapter := newTestAdapter(t, client)
	if _, err := adapter.Status(context.Background(), sandbox.RunRef{Name: "run-" + testRunID}); err == nil {
		t.Fatal("Status() with malformed conditions succeeded")
	}
}

func TestCancelSuspendsSandbox(t *testing.T) {
	object := sandboxObject("run-" + testRunID)
	client := newFakeClient(t)
	seedSandbox(t, client, object)
	adapter := newTestAdapter(t, client)

	if err := adapter.Cancel(context.Background(), sandbox.RunRef{Name: "run-" + testRunID}); err != nil {
		t.Fatalf("Cancel() unexpected error: %v", err)
	}
	got, err := client.Resource(sandboxGVR).Namespace(testNamespace).
		Get(context.Background(), "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Sandbox unexpected error: %v", err)
	}
	if mode, _, _ := unstructured.NestedString(got.Object, "spec", "operatingMode"); mode != "Suspended" {
		t.Fatalf("spec.operatingMode = %q, want Suspended", mode)
	}
}

func TestCancelUnknownRun(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t))
	err := adapter.Cancel(context.Background(), sandbox.RunRef{Name: "run-missing"})
	if !errors.Is(err, sandbox.ErrRunNotFound) {
		t.Fatalf("Cancel() error = %v, want ErrRunNotFound", err)
	}
}

func TestDeleteRemovesSecretAndSandboxAndIsIdempotent(t *testing.T) {
	object := sandboxObject("run-" + testRunID)
	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "run-" + testRunID,
			"namespace": testNamespace,
		},
	}}
	client := newFakeClient(t)
	seedSandbox(t, client, object)
	if _, err := client.Resource(secretGVR).Namespace(testNamespace).
		Create(context.Background(), secret, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed Secret unexpected error: %v", err)
	}
	adapter := newTestAdapter(t, client)
	ref := sandbox.RunRef{Namespace: testNamespace, Name: "run-" + testRunID}
	ctx := context.Background()

	if err := adapter.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete() unexpected error: %v", err)
	}
	for _, resource := range []schemaGVR{sandboxGVR, secretGVR} {
		if _, err := client.Resource(resource).Namespace(testNamespace).
			Get(ctx, ref.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%s still exists after Delete: err = %v", resource.Resource, err)
		}
	}
	if err := adapter.Delete(ctx, ref); err != nil {
		t.Fatalf("second Delete() unexpected error: %v", err)
	}
}

func envByName(t *testing.T, container map[string]any) map[string]map[string]any {
	t.Helper()
	raw, found, err := unstructured.NestedSlice(container, "env")
	if err != nil || !found {
		t.Fatalf("container env missing: found=%v err=%v", found, err)
	}
	out := make(map[string]map[string]any, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, entry := range raw {
		object, ok := entry.(map[string]any)
		if !ok {
			t.Fatal("env entry is not an object")
		}
		name, _ := object["name"].(string)
		if seen[name] {
			t.Fatalf("env name %q appears twice, want one entry", name)
		}
		seen[name] = true
		out[name] = object
	}
	return out
}

// TestOTELJSONEscapesValues keeps a model or identifier from breaking the
// OTLP/JSON payload the shell runner posts: the adapter encodes it first.
func TestOTELJSONEscapesValues(t *testing.T) {
	req := testRequest()
	req.Model = `deep"seek`
	req.KeyAlias = `run-"quoted"`
	req.Attributes.Agent = `coder\naut`

	resource := otelResourceJSON(req)
	var resourceAttrs []map[string]any
	if err := json.Unmarshal([]byte(resource), &resourceAttrs); err != nil {
		t.Fatalf("AGENTARCH_OTEL_RESOURCE is not valid JSON: %v", err)
	}
	span := "[" + otelSpanAttrsJSON(req) + "]"
	var spanAttrs []map[string]any
	if err := json.Unmarshal([]byte(span), &spanAttrs); err != nil {
		t.Fatalf("AGENTARCH_OTEL_SPAN_ATTRS is not valid JSON: %v", err)
	}
	if value := attributeValue(t, spanAttrs, "gen_ai.request.model"); value != req.Model {
		t.Fatalf("model attribute = %q, want %q", value, req.Model)
	}
	if value := attributeValue(t, resourceAttrs, "user_api_key_alias"); value != req.KeyAlias {
		t.Fatalf("alias attribute = %q, want %q", value, req.KeyAlias)
	}
	if value := attributeValue(t, resourceAttrs, "gen_ai.agent.name"); value != req.Attributes.Agent {
		t.Fatalf("agent attribute = %q, want %q", value, req.Attributes.Agent)
	}
}

func attributeValue(t *testing.T, attributes []map[string]any, key string) string {
	t.Helper()
	for _, attribute := range attributes {
		if attribute["key"] != key {
			continue
		}
		value, _ := attribute["value"].(map[string]any)
		text, _ := value["stringValue"].(string)
		return text
	}
	t.Fatalf("attribute %s is missing from %v", key, attributes)
	return ""
}

func assertSecretRef(t *testing.T, env map[string]map[string]any, name, secret, key string) {
	t.Helper()
	entry, ok := env[name]
	if !ok {
		t.Fatalf("env %s is missing", name)
	}
	ref, found, err := unstructured.NestedString(entry, "valueFrom", "secretKeyRef", "name")
	if err != nil || !found || ref != secret {
		t.Fatalf("env %s secretKeyRef.name = %q (found %v, err %v), want %q", name, ref, found, err, secret)
	}
	refKey, _, _ := unstructured.NestedString(entry, "valueFrom", "secretKeyRef", "key")
	if refKey != key {
		t.Fatalf("env %s secretKeyRef.key = %q, want %q", name, refKey, key)
	}
}

func condition(conditionType, status, reason string) map[string]any {
	return map[string]any{
		"type":               conditionType,
		"status":             status,
		"reason":             reason,
		"message":            "",
		"lastTransitionTime": "2026-12-11T12:00:00Z",
	}
}

func sandboxObject(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sandboxAPIVersion,
		"kind":       "Sandbox",
		"metadata": map[string]any{
			"name":      name,
			"namespace": testNamespace,
		},
		"spec": map[string]any{"operatingMode": "Running"},
	}}
}

// seedSandbox creates a fixture through the client's explicit GVR. Presetting
// it in the fake tracker is unreliable: the tracker guesses "sandboxs" from
// the kind, while the real resource is "sandboxes".
func seedSandbox(t *testing.T, client *dynamicfake.FakeDynamicClient, object *unstructured.Unstructured) {
	t.Helper()
	if _, err := client.Resource(sandboxGVR).Namespace(testNamespace).
		Create(context.Background(), object, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed Sandbox unexpected error: %v", err)
	}
}

func mustGetSandbox(t *testing.T, client *dynamicfake.FakeDynamicClient) *unstructured.Unstructured {
	t.Helper()
	object, err := client.Resource(sandboxGVR).Namespace(testNamespace).
		Get(context.Background(), "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Sandbox unexpected error: %v", err)
	}
	return object
}

func agentContainer(t *testing.T, object *unstructured.Unstructured) map[string]any {
	t.Helper()
	containers, found, err := unstructured.NestedSlice(
		object.Object, "spec", "podTemplate", "spec", "containers")
	if err != nil || !found {
		t.Fatalf("read containers: found %v err %v", found, err)
	}
	for _, raw := range containers {
		container, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(container, "name"); name == agentContainerName {
			return container
		}
	}
	t.Fatalf("no %s container", agentContainerName)
	return nil
}

func mountsByPath(t *testing.T, container map[string]any) map[string]map[string]any {
	t.Helper()
	mounts, _, err := unstructured.NestedSlice(container, "volumeMounts")
	if err != nil {
		t.Fatalf("read volumeMounts: %v", err)
	}
	byPath := make(map[string]map[string]any, len(mounts))
	for _, raw := range mounts {
		mount, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		path, _ := mount["mountPath"].(string)
		byPath[path] = mount
	}
	return byPath
}

func volumesByName(t *testing.T, object *unstructured.Unstructured) map[string]map[string]any {
	t.Helper()
	volumes, _, err := unstructured.NestedSlice(object.Object, "spec", "podTemplate", "spec", "volumes")
	if err != nil {
		t.Fatalf("read volumes: %v", err)
	}
	byName := make(map[string]map[string]any, len(volumes))
	for _, raw := range volumes {
		volume, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := volume["name"].(string)
		byName[name] = volume
	}
	return byName
}

func credentialSecret(name, token string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      name,
			"namespace": testNamespace,
		},
		"data": map[string]any{
			mcpconfig.CredentialKey: base64.StdEncoding.EncodeToString([]byte(token)),
		},
	}}
}

func runSandboxObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sandboxAPIVersion,
		"kind":       "Sandbox",
		"metadata": map[string]any{
			"name":      "run-" + testRunID,
			"namespace": testNamespace,
		},
		"spec": map[string]any{
			"operatingMode": "Running",
			"podTemplate": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{
							"name":  agentContainerName,
							"image": "ghcr.io/acme/runner:latest",
						},
					},
				},
			},
		},
	}}
}

func runPodObject(image, reason string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "run-" + testRunID,
			"namespace": testNamespace,
		},
		"status": map[string]any{
			"containerStatuses": []any{
				map[string]any{
					"name":  agentContainerName,
					"image": image,
					"state": map[string]any{
						"waiting": map[string]any{"reason": reason},
					},
				},
			},
		},
	}}
}

// schemaGVR keeps the list-kind map readable without another import in the
// test body.
type schemaGVR = schema.GroupVersionResource

func TestRunEnvInjectsEgressProxy(t *testing.T) {
	const proxyURL = "http://agentarch-egress-proxy.control-plane.svc:8080"
	const noProxy = "localhost,.svc,gateway.internal"
	adapter, err := New(Config{
		Client:         newFakeClient(t, templateObject()),
		Namespace:      testNamespace,
		TemplateName:   testTemplate,
		GatewayURL:     testGatewayURL,
		OTLPEndpoint:   testOTLPEndpoint,
		EgressProxyURL: proxyURL,
		EgressNoProxy:  noProxy,
		Now:            func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}

	env := envMap(adapter.runEnv("run-"+testRunID, testRequest()))
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		if got := env[name]; got != proxyURL {
			t.Errorf("%s = %q, want %q", name, got, proxyURL)
		}
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if got := env[name]; got != noProxy {
			t.Errorf("%s = %q, want %q", name, got, noProxy)
		}
	}
}

func TestRunEnvNeverSetsTheGoldenGitHubAPIOverride(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t, templateObject()))
	entries := adapter.runEnv("run-"+testRunID, testRequest())
	env := envMap(entries)
	if _, found := env["AGENTARCH_GITHUB_API"]; found {
		t.Fatal("the production run env must not set AGENTARCH_GITHUB_API")
	}
	for _, entry := range entries {
		if name, _ := entry["name"].(string); name == "AGENTARCH_GITHUB_API" {
			t.Fatal("the production run env must not carry the golden GitHub API override")
		}
	}
}

func TestRunEnvOmitsEgressProxyWhenDisabled(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t, templateObject()))
	env := envMap(adapter.runEnv("run-"+testRunID, testRequest()))
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		if _, found := env[name]; found {
			t.Errorf("%s is set with no proxy configured", name)
		}
	}
}

func TestRunEnvUsesDefaultNoProxy(t *testing.T) {
	const proxyURL = "http://agentarch-egress-proxy.control-plane.svc:8080"
	adapter, err := New(Config{
		Client:         newFakeClient(t, templateObject()),
		Namespace:      testNamespace,
		TemplateName:   testTemplate,
		GatewayURL:     testGatewayURL,
		OTLPEndpoint:   testOTLPEndpoint,
		EgressProxyURL: proxyURL,
		Now:            func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	env := envMap(adapter.runEnv("run-"+testRunID, testRequest()))
	if got := env["NO_PROXY"]; got != defaultNoProxy {
		t.Fatalf("NO_PROXY = %q, want %q", got, defaultNoProxy)
	}
}

// Verify commands travel as a JSON list. A verify run executes them; a coding
// run receives them only to render acceptance criteria into the task file.
func TestRunEnvInjectsVerifyChecksForVerifyAndCodingRuns(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t, templateObject()))
	req := testRequest()
	req.Kind = "verify"
	req.Checks = []string{"make verify", "go test ./..."}
	env := envMap(adapter.runEnv("run-"+testRunID, req))
	want, _ := json.Marshal(req.Checks)
	if got := env[envVerifyChecks]; got != string(want) {
		t.Fatalf("%s = %q, want %q", envVerifyChecks, got, want)
	}

	coding := testRequest()
	coding.Kind = "coding"
	coding.Checks = []string{"npm test"}
	coding.GateCommands = []string{"npm run build", "npm test"}
	coding.GateFixAttempts = 3
	codingEnv := envMap(adapter.runEnv("run-"+testRunID, coding))
	if got := codingEnv[envVerifyChecks]; got != `["npm test"]` {
		t.Fatalf("coding %s = %q, want acceptance commands", envVerifyChecks, got)
	}
	if got := codingEnv[envGateCommands]; got != `["npm run build","npm test"]` {
		t.Fatalf("coding %s = %q, want gate commands", envGateCommands, got)
	}
	if got := codingEnv[envGateFixAttempts]; got != "3" {
		t.Fatalf("coding %s = %q, want 3", envGateFixAttempts, got)
	}
	if _, found := env[envGateCommands]; found {
		t.Fatalf("verify run received %s, want gate commands only on coding runs", envGateCommands)
	}
	if _, found := env[envGateFixAttempts]; found {
		t.Fatalf("verify run received %s, want gate fix attempts only on coding runs", envGateFixAttempts)
	}
}

// One runtime image serves coding and verification; the adapter tells the
// harness-base dispatcher which wrapper to exec through AGENTARCH_RUNNER_ROLE.
// A bundle cannot override the role the server selected.
func TestRunEnvInjectsRunnerRoleAndRefusesBundleOverride(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t, templateObject()))
	coding := testRequest()
	coding.Kind = "coding"
	coding.Env = []sandbox.EnvVar{
		{Name: envRunnerRole, Value: "verify"},
		{Name: "TOOL_HOME", Value: "/opt/tools"},
	}
	codingEnv := envMap(adapter.runEnv("run-"+testRunID, coding))
	if got := codingEnv[envRunnerRole]; got != "coding" {
		t.Fatalf("coding %s = %q, want coding", envRunnerRole, got)
	}
	if got := codingEnv["TOOL_HOME"]; got != "/opt/tools" {
		t.Fatalf("coding TOOL_HOME = %q, want bundle env preserved", got)
	}

	verify := testRequest()
	verify.Kind = "verify"
	verify.Env = []sandbox.EnvVar{{Name: envRunnerRole, Value: "coding"}}
	if got := envMap(adapter.runEnv("run-"+testRunID, verify))[envRunnerRole]; got != "verify" {
		t.Fatalf("verify %s = %q, want verify", envRunnerRole, got)
	}

	other := testRequest()
	other.Kind = "probe"
	if got, found := envMap(adapter.runEnv("run-"+testRunID, other))[envRunnerRole]; found {
		t.Fatalf("non-runner request received %s = %q, want none", envRunnerRole, got)
	}
}

// Verify runs receive the target pull request base commit; coding runs never
// receive the verify-only variable even if a request carries it.
func TestRunEnvInjectsVerifyBaseCommitOnlyForVerifyRuns(t *testing.T) {
	adapter := newTestAdapter(t, newFakeClient(t, templateObject()))
	req := testRequest()
	req.Kind = "verify"
	req.TargetBaseCommit = "b9880a6f97a51840d6abb0168eea31af35c0dc84"
	env := envMap(adapter.runEnv("run-"+testRunID, req))
	if got := env[envTargetBaseCommit]; got != req.TargetBaseCommit {
		t.Fatalf("%s = %q, want %q", envTargetBaseCommit, got, req.TargetBaseCommit)
	}

	coding := testRequest()
	coding.Kind = "coding"
	coding.TargetBaseCommit = req.TargetBaseCommit
	if got, found := envMap(adapter.runEnv("run-"+testRunID, coding))[envTargetBaseCommit]; found {
		t.Fatalf("coding run received %s = %q, want none", envTargetBaseCommit, got)
	}
}

// envMap flattens a pod env list into name -> literal value. Secret-backed
// entries have no value and are skipped.
func envMap(entries []map[string]any) map[string]string {
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, _ := entry["name"].(string)
		value, _ := entry["value"].(string)
		if name != "" && entry["value"] != nil {
			out[name] = value
		}
	}
	return out
}

func TestCreateAddsEgressSettleInitContainer(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()
	if _, err := adapter.Create(ctx, testRequest()); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}

	created, err := client.Resource(sandboxGVR).Namespace(testNamespace).
		Get(ctx, "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Sandbox: %v", err)
	}
	initContainers, found, err := unstructured.NestedSlice(created.Object, "spec", "podTemplate", "spec", "initContainers")
	if err != nil || !found {
		t.Fatalf("initContainers missing (found=%v err=%v)", found, err)
	}
	if len(initContainers) != 1 {
		t.Fatalf("initContainers = %d, want 1", len(initContainers))
	}
	container, ok := initContainers[0].(map[string]any)
	if !ok {
		t.Fatalf("initContainers[0] is not an object: %T", initContainers[0])
	}
	if name, _, _ := unstructured.NestedString(container, "name"); name != egressSettleInitName {
		t.Errorf("init container name = %q, want %q", name, egressSettleInitName)
	}
	if image, _, _ := unstructured.NestedString(container, "image"); image != egressSettleImage {
		t.Errorf("init container image = %q, want %q", image, egressSettleImage)
	}
	command, _, _ := unstructured.NestedStringSlice(container, "command")
	if len(command) != 2 || command[0] != "sleep" || command[1] != egressSettleSeconds {
		t.Errorf("init container command = %v, want [sleep %s]", command, egressSettleSeconds)
	}
}

func TestEnsureEgressSettleInitIsIdempotent(t *testing.T) {
	podTemplate := map[string]any{
		"spec": map[string]any{
			"initContainers": []any{
				map[string]any{"name": egressSettleInitName, "image": "custom"},
			},
		},
	}
	if err := ensureEgressSettleInit(podTemplate); err != nil {
		t.Fatalf("ensureEgressSettleInit: %v", err)
	}
	initContainers, _, _ := unstructured.NestedSlice(podTemplate, "spec", "initContainers")
	if len(initContainers) != 1 {
		t.Fatalf("initContainers = %d, want the existing one left alone", len(initContainers))
	}
	container := initContainers[0].(map[string]any)
	if image, _, _ := unstructured.NestedString(container, "image"); image != "custom" {
		t.Fatalf("init container image = %q, want the existing custom image", image)
	}
}
