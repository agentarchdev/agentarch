// Package k8s adapts the sandbox.AgentRun seam to the agent-sandbox CRDs.
//
// Create reads the SandboxTemplate blueprint, copies spec.podTemplate into a
// per-run Sandbox, and mounts the run's key and claims JWT from a Secret it
// owns through an ownerReference. Status maps Sandbox conditions to a run
// state, Cancel suspends the Sandbox, and Delete removes both objects.
package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/agentarchdev/agentarch/internal/mcpconfig"
	"github.com/agentarchdev/agentarch/internal/sandbox"
	"github.com/agentarchdev/agentarch/internal/telemetry"
)

const (
	sandboxAPIVersion  = "agents.x-k8s.io/v1beta1"
	agentContainerName = "agent"

	// Env names the run pod receives. The two credentials come from the
	// per-run Secret; the rest are literals.
	envOpenAIBaseURL    = "OPENAI_BASE_URL"
	envOpenAIAPIKey     = "OPENAI_API_KEY"
	envClaimsJWT        = "AGENTARCH_CLAIMS_JWT"
	envOTELResourceAttr = "OTEL_RESOURCE_ATTRIBUTES"
	envOTLPEndpoint     = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envModel            = "AGENTARCH_MODEL"
	envRuntime          = "AGENTARCH_RUNTIME"
	envConfigVersion    = "AGENTARCH_CONFIG_VERSION"
	envInstructions     = "AGENTARCH_INSTRUCTIONS"
	envLessons          = "AGENTARCH_LESSONS"
	envSkills           = "AGENTARCH_SKILLS"
	envSkillsDir        = "AGENTARCH_SKILLS_DIR"
	envMCPConfig        = "AGENTARCH_MCP_CONFIG"
	// Coding runs carry the card as untrusted input and the repository to
	// clone. The token is mounted as its own key, never a literal value.
	envTask             = "AGENTARCH_TASK"
	envCardTitle        = "AGENTARCH_CARD_TITLE"
	envCardURL          = "AGENTARCH_CARD_URL"
	envRepository       = "AGENTARCH_REPOSITORY"
	envRunID            = "AGENTARCH_RUN_ID"
	envWorkspace        = "AGENTARCH_WORKSPACE"
	envAgent            = "AGENTARCH_AGENT"
	envGitToken         = "GIT_TOKEN"
	envGitTokenFile     = "AGENTARCH_GIT_TOKEN_FILE"
	envTargetRunID      = "AGENTARCH_TARGET_RUN_ID"
	envTargetCommit     = "AGENTARCH_TARGET_COMMIT"
	envTargetPRURL      = "AGENTARCH_TARGET_PR_URL"
	envTargetPRNumber   = "AGENTARCH_TARGET_PR_NUMBER"
	envTargetBaseCommit = "AGENTARCH_TARGET_BASE_COMMIT"
	envVerifyChecks     = "AGENTARCH_VERIFY_COMMANDS"
	envGateCommands     = "AGENTARCH_GATE_COMMANDS"
	envGateFixAttempts  = "AGENTARCH_GATE_FIX_ATTEMPTS"
	// envRunnerRole selects the wrapper the generic harness base dispatcher
	// runs: "coding" or "verify". One runtime image serves both roles.
	envRunnerRole = "AGENTARCH_RUNNER_ROLE"
	envBranch     = "AGENTARCH_BRANCH"
	envFeedback   = "AGENTARCH_FEEDBACK"
	// envHome points $HOME at a writable emptyDir. The root filesystem is
	// read-only, so a harness that writes under the home directory needs one.
	envHome = "HOME"

	// The proxy environment. Both cases are set because curl and git read the
	// lower-case form while Go reads the upper first. NO_PROXY keeps the
	// gateway and the Collector on the direct path the run policy admits.
	envHTTPProxy  = "HTTP_PROXY"
	envHTTPSProxy = "HTTPS_PROXY"
	envNoProxy    = "NO_PROXY"
	// defaultNoProxy covers every in-cluster Service name, plus the two
	// endpoints the adapter injects. config.DefaultEgressNoProxy mirrors it.
	defaultNoProxy = "localhost,127.0.0.1,::1,.svc,.cluster.local,agentgateway.agentgateway-system.svc,agentarch-otel-collector.control-plane.svc"

	// egressSettleInitName is an init container that holds the agent until the
	// CNI has installed the pod's egress rules. k3s's kube-router programs a
	// new pod's policy asynchronously: a connection in the first second or so
	// is refused even though the policy admits the destination. The coding
	// harness clones immediately, so its first network call would fail.
	egressSettleInitName = "agentarch-egress-settle"
	egressSettleImage    = DefaultEgressSettleImage
	egressSettleSeconds  = "3"

	// homePath is where the writable home emptyDir is mounted.
	homePath = "/home/agent"
	// workspacePath is the coding checkout volume. The wrapper clones into
	// it; the size limit keeps a runaway build from filling the node.
	workspacePath      = "/workspace"
	workspaceSizeLimit = "8Gi"

	// Volume names the adapter adds. The template declares tmp and home;
	// skills and mcp are per-run and can only come from here.
	volumeTmp       = "agentarch-tmp"
	volumeHome      = "agentarch-home"
	volumeSkills    = "agentarch-skills"
	volumeMCP       = "agentarch-mcp"
	volumeGitToken  = "agentarch-git-token"
	volumeWorkspace = "agentarch-workspace"

	skillsPath   = "/skills"
	mcpPath      = "/run/secrets"
	mcpFile      = "mcp.json"
	gitTokenPath = "/run/git-token"
	gitTokenFile = "token"
	// The shell runner has no OTel SDK, so the adapter renders the OTLP/JSON
	// forms it needs. Both are JSON-encoded here: an identifier or model
	// cannot break the payload the pod posts.
	//
	// envOTELResource is the resource `attributes` array.
	// envOTELSpanAttrs is the span `attributes` array *contents* (no
	// brackets), so the runner can append its integer usage attributes.
	envOTELResource  = "AGENTARCH_OTEL_RESOURCE"
	envOTELSpanAttrs = "AGENTARCH_OTEL_SPAN_ATTRS"

	secretKeyOpenAI = "OPENAI_API_KEY"
	secretKeyClaims = "AGENTARCH_CLAIMS_JWT"
	secretKeyMCP    = mcpFile
	// secretKeyGit is the run secret's repository token. The pod reads it
	// through secretKeyRef into envGitToken, so the value never appears in a
	// snapshot, a workflow input, or a log.
	secretKeyGit = envGitToken
)

var (
	// reservedEnv names are injected by the adapter and may not be shadowed by
	// a bundle's environment.
	reservedEnv = map[string]bool{
		envOpenAIBaseURL:    true,
		envOpenAIAPIKey:     true,
		envClaimsJWT:        true,
		envOTELResourceAttr: true,
		envOTLPEndpoint:     true,
		envModel:            true,
		envRuntime:          true,
		envConfigVersion:    true,
		envInstructions:     true,
		envLessons:          true,
		envSkills:           true,
		envOTELResource:     true,
		envOTELSpanAttrs:    true,
		envSkillsDir:        true,
		envMCPConfig:        true,
		envHome:             true,
		envTask:             true,
		envCardTitle:        true,
		envCardURL:          true,
		envRepository:       true,
		envRunID:            true,
		envWorkspace:        true,
		envAgent:            true,
		envGitToken:         true,
		envGitTokenFile:     true,
		envTargetRunID:      true,
		envTargetCommit:     true,
		envTargetPRURL:      true,
		envTargetPRNumber:   true,
		envTargetBaseCommit: true,
		envVerifyChecks:     true,
		envGateCommands:     true,
		envGateFixAttempts:  true,
		envRunnerRole:       true,
		envBranch:           true,
		envFeedback:         true,
		envHTTPProxy:        true,
		envHTTPSProxy:       true,
		envNoProxy:          true,
		"http_proxy":        true,
		"https_proxy":       true,
		"no_proxy":          true,
	}
)

var (
	// sandboxGVR is the agents.x-k8s.io group; sandboxTemplateGVR is the
	// extensions group. Both are named below with their real resource kind.
	sandboxGVR = schema.GroupVersionResource{
		Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes",
	}
	sandboxTemplateGVR = schema.GroupVersionResource{
		Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxtemplates",
	}
	secretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	// podGVR is read-only: the adapter inspects the run pod for an image pull
	// failure so a bad reference fails at once instead of at the budget.
	podGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	labelValuePattern = regexp.MustCompile(`[^A-Za-z0-9._-]`)
)

// Config is the adapter's wiring. Every field is required except Now.
type Config struct {
	// Client is the dynamic client the adapter reads and writes through.
	Client dynamic.Interface
	// Namespace holds both the SandboxTemplate and the per-run objects.
	Namespace string
	// TemplateName is the SandboxTemplate the blueprint comes from.
	TemplateName string
	// GatewayURL is the OpenAI-compatible endpoint the pod calls.
	GatewayURL string
	// OTLPEndpoint is the Collector endpoint the pod exports spans to.
	OTLPEndpoint string
	// EgressProxyURL is the CONNECT proxy the pod uses for its internet path.
	// Empty leaves the proxy variables out (a deployment without the proxy).
	EgressProxyURL string
	// EgressNoProxy lists destinations that bypass the proxy. Empty uses the
	// platform default when EgressProxyURL is set.
	EgressNoProxy string
	// InitImage is the egress-settle init container image. Empty uses
	// DefaultEgressSettleImage; a configured image must be digest-pinned or
	// tagged.
	InitImage string
	// Now is injectable for deterministic shutdownTime tests.
	Now func() time.Time
}

// Adapter implements sandbox.AgentRun over agent-sandbox.
type Adapter struct {
	client        dynamic.Interface
	namespace     string
	templateName  string
	gatewayURL    string
	otlpEndpoint  string
	egressProxy   string
	egressNoProxy string
	initImage     string
	now           func() time.Time
}

var _ sandbox.AgentRun = (*Adapter)(nil)

// New validates the configuration and returns an adapter.
func New(cfg Config) (*Adapter, error) {
	switch {
	case cfg.Client == nil:
		return nil, errors.New("sandbox: dynamic client is required")
	case cfg.Namespace == "":
		return nil, errors.New("sandbox: namespace is required")
	case cfg.TemplateName == "":
		return nil, errors.New("sandbox: SandboxTemplate name is required")
	case cfg.GatewayURL == "":
		return nil, errors.New("sandbox: gateway URL is required")
	case cfg.OTLPEndpoint == "":
		return nil, errors.New("sandbox: OTLP endpoint is required")
	}
	initImage := cfg.InitImage
	if initImage == "" {
		initImage = DefaultEgressSettleImage
	}
	if err := ValidateInitImage(initImage); err != nil {
		return nil, fmt.Errorf("sandbox: invalid egress settle init image %q: %w", initImage, err)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Adapter{
		client:        cfg.Client,
		namespace:     cfg.Namespace,
		templateName:  cfg.TemplateName,
		gatewayURL:    cfg.GatewayURL,
		otlpEndpoint:  cfg.OTLPEndpoint,
		egressProxy:   cfg.EgressProxyURL,
		egressNoProxy: cfg.EgressNoProxy,
		initImage:     initImage,
		now:           now,
	}, nil
}

// Create writes the run Secret, creates the Sandbox from the template
// blueprint, then attaches the Secret to the Sandbox with an ownerReference.
// The Secret exists before the pod does, so the agent never starts without its
// credentials, and the ownerReference means Kubernetes deletes it with the
// Sandbox.
func (a *Adapter) Create(ctx context.Context, req sandbox.RunRequest) (sandbox.RunRef, error) {
	if req.RunID == "" {
		return sandbox.RunRef{}, errors.New("sandbox: run id is required")
	}
	if req.Key == "" {
		return sandbox.RunRef{}, errors.New("sandbox: run key is required")
	}
	if req.Timeout <= 0 {
		return sandbox.RunRef{}, errors.New("sandbox: timeout must be positive")
	}
	namespace := req.Namespace
	if namespace == "" {
		namespace = a.namespace
	}
	if namespace != a.namespace {
		return sandbox.RunRef{}, fmt.Errorf(
			"sandbox: namespace %q does not match adapter namespace %q", namespace, a.namespace,
		)
	}

	name := "run-" + req.RunID
	secretName := req.SecretName
	if secretName == "" {
		secretName = name
	}

	blueprint, err := a.podTemplate(ctx)
	if err != nil {
		return sandbox.RunRef{}, err
	}
	if err := injectRunEnv(blueprint, a.runEnv(secretName, req), req, secretName, a.initImage); err != nil {
		return sandbox.RunRef{}, fmt.Errorf("prepare pod template: %w", err)
	}

	labels := runLabels(req)
	shutdownTime := a.now().Add(req.Timeout).UTC().Format(time.RFC3339)

	stringData := map[string]any{
		secretKeyOpenAI: req.Key,
		secretKeyClaims: req.Claims,
	}
	if (req.Kind == "coding" || req.Kind == "verify") && req.GitToken != "" {
		// The repository credential lives only here, for the wrapper. The
		// harness child process never inherits it.
		stringData[secretKeyGit] = req.GitToken
	}
	if len(req.MCPServers) > 0 {
		// mcp.json carries the resolved Authorization headers. It exists only
		// in this Secret, mounted at mcpPath; it never becomes an env value.
		rendered, err := a.renderMCP(ctx, req)
		if err != nil {
			return sandbox.RunRef{}, err
		}
		stringData[secretKeyMCP] = string(rendered)
	}

	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": a.namespace,
			"labels":    labels,
		},
		"type":       "Opaque",
		"stringData": stringData,
	}}
	createdSecret, err := a.client.Resource(secretGVR).Namespace(a.namespace).
		Create(ctx, secret, metav1.CreateOptions{})
	if err != nil {
		return sandbox.RunRef{}, fmt.Errorf("create run Secret %s/%s: %w", a.namespace, secretName, err)
	}

	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sandboxAPIVersion,
		"kind":       "Sandbox",
		"metadata": map[string]any{
			"name":      name,
			"namespace": a.namespace,
			"labels":    labels,
		},
		"spec": map[string]any{
			"operatingMode":  "Running",
			"shutdownTime":   shutdownTime,
			"shutdownPolicy": "Delete",
			"podTemplate":    blueprint,
		},
	}}
	created, err := a.client.Resource(sandboxGVR).Namespace(a.namespace).
		Create(ctx, object, metav1.CreateOptions{})
	if err != nil {
		a.bestEffortDelete(ctx, secretName, "")
		return sandbox.RunRef{}, fmt.Errorf("create Sandbox %s/%s: %w", a.namespace, name, err)
	}

	// The API server assigns the UID; an ownerReference without it is
	// rejected, and the Secret can only be created before the Sandbox.
	uid := created.GetUID()
	if uid == "" {
		a.bestEffortDelete(ctx, secretName, name)
		return sandbox.RunRef{}, errors.New("sandbox: created Sandbox has no uid; cannot own its Secret")
	}
	createdSecret.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: sandboxAPIVersion,
		Kind:       "Sandbox",
		Name:       name,
		UID:        uid,
	}})
	if _, err := a.client.Resource(secretGVR).Namespace(a.namespace).
		Update(ctx, createdSecret, metav1.UpdateOptions{}); err != nil {
		a.bestEffortDelete(ctx, secretName, name)
		return sandbox.RunRef{}, fmt.Errorf("attach run Secret %s/%s to Sandbox: %w", a.namespace, secretName, err)
	}

	return sandbox.RunRef{Namespace: a.namespace, Name: name}, nil
}

// RefreshGitToken updates the run Secret's repository credential in place.
// The pod reads the mounted token file at each git operation, so a refresh
// reaches a long-running run without restarting it.
func (a *Adapter) RefreshGitToken(ctx context.Context, ref sandbox.RunRef, token string) error {
	if strings.TrimSpace(token) == "" {
		return errors.New("sandbox: refreshed git token is empty")
	}
	if ref.Namespace != "" && ref.Namespace != a.namespace {
		return fmt.Errorf("sandbox: namespace %q is outside the adapter namespace %q",
			ref.Namespace, a.namespace)
	}
	if strings.TrimSpace(ref.Name) == "" {
		return errors.New("sandbox: run ref name is required")
	}
	secret, err := a.client.Resource(secretGVR).Namespace(a.namespace).
		Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read run Secret %s/%s for token refresh: %w", a.namespace, ref.Name, err)
	}
	data, _, err := unstructured.NestedStringMap(secret.Object, "data")
	if err != nil {
		return fmt.Errorf("decode run Secret %s/%s: %w", a.namespace, ref.Name, err)
	}
	if data == nil {
		data = map[string]string{}
	}
	data[secretKeyGit] = base64.StdEncoding.EncodeToString([]byte(token))
	if err := unstructured.SetNestedStringMap(secret.Object, data, "data"); err != nil {
		return fmt.Errorf("encode refreshed token: %w", err)
	}
	if _, err := a.client.Resource(secretGVR).Namespace(a.namespace).
		Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update run Secret %s/%s for token refresh: %w", a.namespace, ref.Name, err)
	}
	return nil
}

var _ sandbox.GitTokenRefresher = (*Adapter)(nil)

// Status reads the Sandbox conditions and maps them to a run state. While the
// Sandbox is not terminal it also inspects the run pod, so an image the
// runtime cannot pull reports the reason at once instead of leaving the
// workflow to spend its whole readiness budget.
func (a *Adapter) Status(ctx context.Context, ref sandbox.RunRef) (sandbox.RunState, error) {
	object, err := a.getSandbox(ctx, ref)
	if err != nil {
		return "", err
	}
	conditions, err := conditionsFromStatus(object.Object)
	if err != nil {
		return "", err
	}
	state := StateFromConditions(conditions)
	if state != sandbox.RunSucceeded && state != sandbox.RunFailed && state != sandbox.RunCanceled {
		if err := a.checkImagePull(ctx, ref, object.Object); err != nil {
			return "", err
		}
	}
	return state, nil
}

// checkImagePull reports an unpullable image from the run pod's container
// statuses. A missing pod is normal before the controller creates it, and a
// read failure leaves the normal readiness path in charge rather than turning
// a transient or misconfigured read into a run failure.
func (a *Adapter) checkImagePull(ctx context.Context, ref sandbox.RunRef, sandboxObject map[string]any) error {
	pod, err := a.client.Resource(podGVR).Namespace(a.namespace).
		Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	reason, image := imagePullProblem(pod.Object)
	if reason == "" {
		return nil
	}
	if image == "" {
		image = podTemplateImage(sandboxObject)
	}
	return &sandbox.ImagePullError{Image: image, Reason: reason}
}

// imagePullReasons are the container waiting reasons a pull cannot outgrow.
var imagePullReasons = map[string]bool{
	"ImagePullBackOff": true,
	"ErrImagePull":     true,
	"InvalidImageName": true,
}

func imagePullProblem(pod map[string]any) (reason, image string) {
	for _, list := range []string{"initContainerStatuses", "containerStatuses"} {
		statuses, found, err := unstructured.NestedSlice(pod, "status", list)
		if err != nil || !found {
			continue
		}
		for _, raw := range statuses {
			status, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			waiting, _, _ := unstructured.NestedString(status, "state", "waiting", "reason")
			if !imagePullReasons[waiting] {
				continue
			}
			image, _, _ = unstructured.NestedString(status, "image")
			return waiting, image
		}
	}
	return "", ""
}

// podTemplateImage is the fallback reference when a container status carries
// no image, so the message still names what could not be pulled.
func podTemplateImage(sandboxObject map[string]any) string {
	containers, found, err := unstructured.NestedSlice(
		sandboxObject, "spec", "podTemplate", "spec", "containers",
	)
	if err != nil || !found {
		return ""
	}
	for _, raw := range containers {
		container, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(container, "name"); name != agentContainerName {
			continue
		}
		image, _, _ := unstructured.NestedString(container, "image")
		return image
	}
	return ""
}

// renderMCP resolves each credential slot to the platform-owned Secret and
// renders the mcp.json document. It runs inside the create activity, so the
// resolved header reaches only the run Secret.
func (a *Adapter) renderMCP(ctx context.Context, req sandbox.RunRequest) ([]byte, error) {
	tokens := make(map[string]string, len(req.MCPServers))
	for name, server := range req.MCPServers {
		if server.Credential == "" {
			continue
		}
		secretName := mcpconfig.SecretName(req.Attributes.WorkspaceID, server.Credential)
		data, err := a.secretData(ctx, secretName)
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("mcp server %q needs Secret %s/%s, which is missing",
				name, a.namespace, secretName)
		}
		if err != nil {
			return nil, fmt.Errorf("read mcp credential Secret %s/%s: %w", a.namespace, secretName, err)
		}
		token := strings.TrimSpace(string(data[mcpconfig.CredentialKey]))
		if token == "" {
			return nil, fmt.Errorf("mcp server %q needs key %q in Secret %s/%s",
				name, mcpconfig.CredentialKey, a.namespace, secretName)
		}
		tokens[name] = token
	}
	return mcpconfig.Build(req.Attributes.WorkspaceID, req.MCPServers, tokens)
}

// secretData decodes a Secret's data entries. A missing Secret returns the API
// not-found error so the caller can name it.
func (a *Adapter) secretData(ctx context.Context, name string) (map[string][]byte, error) {
	object, err := a.client.Resource(secretGVR).Namespace(a.namespace).
		Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	encoded, _, err := unstructured.NestedStringMap(object.Object, "data")
	if err != nil {
		return nil, fmt.Errorf("decode Secret %s/%s: %w", a.namespace, name, err)
	}
	data := make(map[string][]byte, len(encoded))
	for key, value := range encoded {
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, fmt.Errorf("decode Secret %s/%s key %q: %w", a.namespace, name, key, err)
		}
		data[key] = decoded
	}
	return data, nil
}

// Cancel suspends the Sandbox without deleting it, so the terminal condition
// remains observable.
func (a *Adapter) Cancel(ctx context.Context, ref sandbox.RunRef) error {
	object, err := a.getSandbox(ctx, ref)
	if err != nil {
		return err
	}
	if err := unstructured.SetNestedField(object.Object, "Suspended", "spec", "operatingMode"); err != nil {
		return fmt.Errorf("set Sandbox %s operatingMode: %w", ref.Name, err)
	}
	if _, err := a.client.Resource(sandboxGVR).Namespace(a.namespace).
		Update(ctx, object, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("suspend Sandbox %s/%s: %w", a.namespace, ref.Name, err)
	}
	return nil
}

// Delete removes the Secret and the Sandbox. Deleting an already absent pair
// is not an error, so the workflow's revoke path stays idempotent.
func (a *Adapter) Delete(ctx context.Context, ref sandbox.RunRef) error {
	background := metav1.DeletePropagationBackground
	options := metav1.DeleteOptions{PropagationPolicy: &background}

	var failures []error
	secretName := ref.Name
	if err := a.client.Resource(secretGVR).Namespace(a.namespace).
		Delete(ctx, secretName, options); err != nil && !apierrors.IsNotFound(err) {
		failures = append(failures, fmt.Errorf("delete run Secret %s/%s: %w", a.namespace, secretName, err))
	}
	if err := a.client.Resource(sandboxGVR).Namespace(a.namespace).
		Delete(ctx, ref.Name, options); err != nil && !apierrors.IsNotFound(err) {
		failures = append(failures, fmt.Errorf("delete Sandbox %s/%s: %w", a.namespace, ref.Name, err))
	}
	return errors.Join(failures...)
}

func (a *Adapter) getSandbox(ctx context.Context, ref sandbox.RunRef) (*unstructured.Unstructured, error) {
	if ref.Namespace != "" && ref.Namespace != a.namespace {
		return nil, fmt.Errorf("sandbox %s: namespace %q is outside the adapter namespace %q",
			ref.Name, ref.Namespace, a.namespace)
	}
	object, err := a.client.Resource(sandboxGVR).Namespace(a.namespace).
		Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("Sandbox %s/%s: %w", a.namespace, ref.Name, sandbox.ErrRunNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get Sandbox %s/%s: %w", a.namespace, ref.Name, err)
	}
	return object, nil
}

// bestEffortDelete rolls back a failed Create. Empty names are skipped.
func (a *Adapter) bestEffortDelete(ctx context.Context, secretName, sandboxName string) {
	background := metav1.DeletePropagationBackground
	options := metav1.DeleteOptions{PropagationPolicy: &background}
	if sandboxName != "" {
		_ = a.client.Resource(sandboxGVR).Namespace(a.namespace).Delete(ctx, sandboxName, options)
	}
	if secretName != "" {
		_ = a.client.Resource(secretGVR).Namespace(a.namespace).Delete(ctx, secretName, options)
	}
}

// runEnv is the per-run environment. The bundle's platform-owned entries come
// first; the adapter's own entries follow, so a bundle cannot shadow a
// server-supplied value.
func (a *Adapter) runEnv(secretName string, req sandbox.RunRequest) []map[string]any {
	env := bundleEnv(req.Env)
	env = append(env,
		map[string]any{
			"name":  envOpenAIBaseURL,
			"value": a.gatewayURL,
		},
		map[string]any{
			"name": envOpenAIAPIKey,
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secretName, "key": secretKeyOpenAI},
			},
		},
		map[string]any{
			"name": envClaimsJWT,
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secretName, "key": secretKeyClaims},
			},
		},
		map[string]any{
			"name":  envOTELResourceAttr,
			"value": otelResourceAttributes(req),
		},
		map[string]any{
			"name":  envOTELResource,
			"value": otelResourceJSON(req),
		},
		map[string]any{
			"name":  envOTELSpanAttrs,
			"value": otelSpanAttrsJSON(req),
		},
		map[string]any{
			"name":  envModel,
			"value": req.Model,
		},
		map[string]any{
			"name":  envOTLPEndpoint,
			"value": a.otlpEndpoint,
		},
	)
	if req.Runtime != "" {
		env = append(env, map[string]any{"name": envRuntime, "value": req.Runtime})
	}
	if req.ConfigVersion != "" {
		env = append(env, map[string]any{"name": envConfigVersion, "value": req.ConfigVersion})
	}
	if req.Instructions != "" {
		env = append(env, map[string]any{"name": envInstructions, "value": req.Instructions})
	}
	if len(req.Skills) > 0 {
		env = append(env, map[string]any{"name": envSkills, "value": strings.Join(req.Skills, ",")})
	}
	if req.SkillsConfigMap != "" {
		env = append(env, map[string]any{"name": envSkillsDir, "value": skillsPath})
	}
	if len(req.MCPServers) > 0 {
		env = append(env, map[string]any{"name": envMCPConfig, "value": mcpPath + "/" + mcpFile})
	}
	if req.Kind == "coding" || req.Kind == "verify" {
		env = append(env,
			map[string]any{"name": envRunnerRole, "value": req.Kind},
			map[string]any{"name": envRunID, "value": req.RunID},
			map[string]any{"name": envWorkspace, "value": req.Attributes.WorkspaceID},
			map[string]any{"name": envAgent, "value": req.Attributes.Agent},
			map[string]any{"name": envRepository, "value": req.Repository},
			// Card text is untrusted input. The wrapper delimits it in the
			// task file and tells the harness so.
			map[string]any{"name": envTask, "value": req.Task},
			map[string]any{"name": envCardTitle, "value": req.CardTitle},
			map[string]any{"name": envCardURL, "value": req.CardURL},
		)
		if req.GitToken != "" {
			env = append(env,
				map[string]any{
					"name": envGitToken,
					"valueFrom": map[string]any{
						"secretKeyRef": map[string]any{"name": secretName, "key": secretKeyGit},
					},
				},
				map[string]any{
					"name":  envGitTokenFile,
					"value": gitTokenPath + "/" + gitTokenFile,
				},
			)
		}
		if req.Kind == "coding" && len(req.Lessons) > 0 {
			if payload, err := json.Marshal(req.Lessons); err == nil {
				env = append(env, map[string]any{"name": envLessons, "value": string(payload)})
			}
		}
		if req.Kind == "coding" && req.Branch != "" {
			env = append(env, map[string]any{"name": envBranch, "value": req.Branch})
		}
		if req.Kind == "coding" && req.Feedback != "" {
			env = append(env, map[string]any{"name": envFeedback, "value": req.Feedback})
		}
		if req.Kind == "coding" && len(req.GateCommands) > 0 {
			if payload, err := json.Marshal(req.GateCommands); err == nil {
				env = append(env, map[string]any{"name": envGateCommands, "value": string(payload)})
			}
		}
		if req.Kind == "coding" {
			env = append(env, map[string]any{"name": envGateFixAttempts, "value": fmt.Sprintf("%d", req.GateFixAttempts)})
		}
		// A coding run receives the acceptance (verify) commands so the
		// wrapper can render them into the task file; only a verify run
		// executes them.
		if len(req.Checks) > 0 {
			if payload, err := json.Marshal(req.Checks); err == nil {
				env = append(env, map[string]any{"name": envVerifyChecks, "value": string(payload)})
			}
		}
		if req.Kind == "verify" {
			env = append(env,
				map[string]any{"name": envTargetRunID, "value": req.TargetRunID},
				map[string]any{"name": envTargetCommit, "value": req.TargetCommit},
				map[string]any{"name": envTargetPRURL, "value": req.TargetPRURL},
				map[string]any{"name": envTargetPRNumber, "value": fmt.Sprintf("%d", req.TargetPRNumber)},
				map[string]any{"name": envTargetBaseCommit, "value": req.TargetBaseCommit},
			)
		}
	}
	// The run pod has no public route: the NetworkPolicy admits the proxy and
	// nothing else, so every internet client must use it. The proxy enforces
	// the host list and never terminates TLS.
	if a.egressProxy != "" {
		for _, name := range []string{envHTTPProxy, "http_proxy", envHTTPSProxy, "https_proxy"} {
			env = append(env, map[string]any{"name": name, "value": a.egressProxy})
		}
		noProxy := a.egressNoProxy
		if noProxy == "" {
			noProxy = defaultNoProxy
		}
		for _, name := range []string{envNoProxy, "no_proxy"} {
			env = append(env, map[string]any{"name": name, "value": noProxy})
		}
	}
	env = append(env, map[string]any{"name": envHome, "value": homePath})
	return env
}

// bundleEnv converts a bundle's entries and drops any name the adapter owns.
// A bundle is platform configuration, but the server's per-run values win.
func bundleEnv(entries []sandbox.EnvVar) []map[string]any {
	if len(entries) == 0 {
		return nil
	}
	env := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		if entry.Name == "" || reservedEnv[entry.Name] {
			continue
		}
		if entry.SecretName != "" {
			env = append(env, map[string]any{
				"name": entry.Name,
				"valueFrom": map[string]any{
					"secretKeyRef": map[string]any{"name": entry.SecretName, "key": entry.SecretKey},
				},
			})
			continue
		}
		env = append(env, map[string]any{"name": entry.Name, "value": entry.Value})
	}
	return env
}

// otelResourceAttributes joins the run identifiers in the
// OTEL_RESOURCE_ATTRIBUTES format. Values are URL-encoded, as the spec
// requires, so an identifier cannot inject another attribute.
func otelResourceAttributes(req sandbox.RunRequest) string {
	pairs := []string{
		telemetry.ResourceWorkspaceID + "=" + url.QueryEscape(req.Attributes.WorkspaceID),
		telemetry.ResourceProjectID + "=" + url.QueryEscape(req.Attributes.ProjectID),
		telemetry.ResourceSpecID + "=" + url.QueryEscape(req.Attributes.SpecID),
		telemetry.ResourceAgentName + "=" + url.QueryEscape(req.Attributes.Agent),
		"agentarch.config.version=" + url.QueryEscape(req.ConfigVersion),
		telemetry.ResourceKeyAlias + "=" + url.QueryEscape(req.KeyAlias),
	}
	return strings.Join(pairs, ",")
}

// otelJSONAttribute is one OTLP/JSON KeyValue with a string value. Only
// strings are needed here; the runner appends its integer usage attributes.
type otelJSONAttribute struct {
	Key   string `json:"key"`
	Value struct {
		StringValue string `json:"stringValue"`
	} `json:"value"`
}

func stringAttribute(key, value string) otelJSONAttribute {
	attribute := otelJSONAttribute{Key: key}
	attribute.Value.StringValue = value
	return attribute
}

// otelResourceJSON renders the resource attributes the run span carries. They
// are the four run identifiers, the key alias that joins the run to LiteLLM's
// spans, the run id itself, and the pod identity that joins the trace to the
// run's log stream in Loki.
func otelResourceJSON(req sandbox.RunRequest) string {
	return marshalOTELAttributes([]otelJSONAttribute{
		stringAttribute("service.name", "agentarch-run"),
		stringAttribute("k8s.namespace.name", req.Namespace),
		stringAttribute("k8s.pod.name", "run-"+req.RunID),
		stringAttribute(telemetry.ResourceWorkspaceID, req.Attributes.WorkspaceID),
		stringAttribute(telemetry.ResourceProjectID, req.Attributes.ProjectID),
		stringAttribute(telemetry.ResourceSpecID, req.Attributes.SpecID),
		stringAttribute(telemetry.ResourceAgentName, req.Attributes.Agent),
		stringAttribute("agentarch.config.version", req.ConfigVersion),
		stringAttribute(telemetry.ResourceKeyAlias, req.KeyAlias),
		stringAttribute(telemetry.ResourceRunID, req.RunID),
	})
}

// otelSpanAttrsJSON renders the span attributes the adapter knows before the
// call. The array has no brackets so the runner can append usage values, which
// are the only attributes it builds itself.
func otelSpanAttrsJSON(req sandbox.RunRequest) string {
	rendered := marshalOTELAttributes([]otelJSONAttribute{
		stringAttribute(telemetry.SpanOperation, "chat"),
		stringAttribute(telemetry.SpanModel, req.Model),
		stringAttribute(telemetry.ResourceRunID, req.RunID),
	})
	return strings.TrimSuffix(strings.TrimPrefix(rendered, "["), "]")
}

func marshalOTELAttributes(attributes []otelJSONAttribute) string {
	raw, err := json.Marshal(attributes)
	if err != nil {
		// The struct holds only strings, so encoding/json cannot fail.
		return "[]"
	}
	return string(raw)
}

func runLabels(req sandbox.RunRequest) map[string]any {
	return map[string]any{
		"agentarch.run/id":          labelValue(req.RunID),
		"agentarch.workspace":       labelValue(req.Attributes.WorkspaceID),
		"agentarch.project":         labelValue(req.Attributes.ProjectID),
		"app.kubernetes.io/part-of": "agentarch",
	}
}

// labelValue keeps a value inside Kubernetes' label grammar.
func labelValue(raw string) string {
	value := labelValuePattern.ReplaceAllString(raw, "-")
	value = strings.Trim(value, "-._")
	if len(value) > 63 {
		value = strings.Trim(value[:63], "-._")
	}
	return value
}
