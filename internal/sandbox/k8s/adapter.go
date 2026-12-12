// Package k8s adapts the sandbox.AgentRun seam to the agent-sandbox CRDs.
//
// Create reads the SandboxTemplate blueprint, copies spec.podTemplate into a
// per-run Sandbox, and mounts the run's key and claims JWT from a Secret it
// owns through an ownerReference. Status maps Sandbox conditions to a run
// state, Cancel suspends the Sandbox, and Delete removes both objects.
package k8s

import (
	"context"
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

	"github.com/bolacha/agento/internal/sandbox"
)

const (
	sandboxAPIVersion  = "agents.x-k8s.io/v1beta1"
	agentContainerName = "agent"

	// Env names the run pod receives. The two credentials come from the
	// per-run Secret; the rest are literals.
	envOpenAIBaseURL    = "OPENAI_BASE_URL"
	envOpenAIAPIKey     = "OPENAI_API_KEY"
	envClaimsJWT        = "AGENTO_CLAIMS_JWT"
	envOTELResourceAttr = "OTEL_RESOURCE_ATTRIBUTES"
	envOTLPEndpoint     = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envModel            = "AGENTO_MODEL"
	envRuntime          = "AGENTO_RUNTIME"
	envConfigVersion    = "AGENTO_CONFIG_VERSION"
	envInstructions     = "AGENTO_INSTRUCTIONS"
	envSkills           = "AGENTO_SKILLS"
	// The shell runner has no OTel SDK, so the adapter renders the OTLP/JSON
	// forms it needs. Both are JSON-encoded here: an identifier or model
	// cannot break the payload the pod posts.
	//
	// envOTELResource is the resource `attributes` array.
	// envOTELSpanAttrs is the span `attributes` array *contents* (no
	// brackets), so the runner can append its integer usage attributes.
	envOTELResource  = "AGENTO_OTEL_RESOURCE"
	envOTELSpanAttrs = "AGENTO_OTEL_SPAN_ATTRS"

	secretKeyOpenAI = "OPENAI_API_KEY"
	secretKeyClaims = "AGENTO_CLAIMS_JWT"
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
		envSkills:           true,
		envOTELResource:     true,
		envOTELSpanAttrs:    true,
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
	// Now is injectable for deterministic shutdownTime tests.
	Now func() time.Time
}

// Adapter implements sandbox.AgentRun over agent-sandbox.
type Adapter struct {
	client       dynamic.Interface
	namespace    string
	templateName string
	gatewayURL   string
	otlpEndpoint string
	now          func() time.Time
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
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Adapter{
		client:       cfg.Client,
		namespace:    cfg.Namespace,
		templateName: cfg.TemplateName,
		gatewayURL:   cfg.GatewayURL,
		otlpEndpoint: cfg.OTLPEndpoint,
		now:          now,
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
	runEnv := a.runEnv(secretName, req)
	if err := injectRunEnv(blueprint, runEnv, req.Image); err != nil {
		return sandbox.RunRef{}, fmt.Errorf("prepare pod template: %w", err)
	}

	labels := runLabels(req)
	shutdownTime := a.now().Add(req.Timeout).UTC().Format(time.RFC3339)

	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": a.namespace,
			"labels":    labels,
		},
		"type": "Opaque",
		"stringData": map[string]any{
			secretKeyOpenAI: req.Key,
			secretKeyClaims: req.Claims,
		},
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

// Status reads the Sandbox conditions and maps them to a run state.
func (a *Adapter) Status(ctx context.Context, ref sandbox.RunRef) (sandbox.RunState, error) {
	object, err := a.getSandbox(ctx, ref)
	if err != nil {
		return "", err
	}
	conditions, err := conditionsFromStatus(object.Object)
	if err != nil {
		return "", err
	}
	return StateFromConditions(conditions), nil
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
		"org.workspace_id=" + url.QueryEscape(req.Attributes.WorkspaceID),
		"app.project_id=" + url.QueryEscape(req.Attributes.ProjectID),
		"app.spec_id=" + url.QueryEscape(req.Attributes.SpecID),
		"gen_ai.agent.name=" + url.QueryEscape(req.Attributes.Agent),
		"agento.config.version=" + url.QueryEscape(req.ConfigVersion),
		"user_api_key_alias=" + url.QueryEscape(req.KeyAlias),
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
// spans, and the run id itself.
func otelResourceJSON(req sandbox.RunRequest) string {
	return marshalOTELAttributes([]otelJSONAttribute{
		stringAttribute("service.name", "agento-run"),
		stringAttribute("org.workspace_id", req.Attributes.WorkspaceID),
		stringAttribute("app.project_id", req.Attributes.ProjectID),
		stringAttribute("app.spec_id", req.Attributes.SpecID),
		stringAttribute("gen_ai.agent.name", req.Attributes.Agent),
		stringAttribute("agento.config.version", req.ConfigVersion),
		stringAttribute("user_api_key_alias", req.KeyAlias),
		stringAttribute("agento.run.id", req.RunID),
	})
}

// otelSpanAttrsJSON renders the span attributes the adapter knows before the
// call. The array has no brackets so the runner can append usage values, which
// are the only attributes it builds itself.
func otelSpanAttrsJSON(req sandbox.RunRequest) string {
	rendered := marshalOTELAttributes([]otelJSONAttribute{
		stringAttribute("gen_ai.operation.name", "chat"),
		stringAttribute("gen_ai.request.model", req.Model),
		stringAttribute("agento.run.id", req.RunID),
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
		"agento.run/id":             labelValue(req.RunID),
		"agento.workspace":          labelValue(req.Attributes.WorkspaceID),
		"agento.project":            labelValue(req.Attributes.ProjectID),
		"app.kubernetes.io/part-of": "agento",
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
