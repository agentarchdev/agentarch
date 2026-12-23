package k8s

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/agentarchdev/agentarch/internal/sandbox"
)

// ErrTemplateNotFound reports a missing SandboxTemplate blueprint.
var ErrTemplateNotFound = errors.New("sandbox: SandboxTemplate not found")

// sandboxTemplateAPIVersion is the extensions group that owns SandboxTemplate.
// Sandbox itself lives in agents.x-k8s.io; the two groups are easy to confuse.
const sandboxTemplateAPIVersion = "extensions.agents.x-k8s.io/v1beta1"

// podTemplate reads the blueprint from SandboxTemplate and returns a deep
// copy. A Sandbox has no templateRef, so the blueprint is copied into each
// Sandbox rather than referenced.
func (a *Adapter) podTemplate(ctx context.Context) (map[string]any, error) {
	object, err := a.client.Resource(sandboxTemplateGVR).
		Namespace(a.namespace).
		Get(ctx, a.templateName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf(
			"%w: %s/%s; apply deploy/templates/sandboxtemplate.yaml",
			ErrTemplateNotFound, a.namespace, a.templateName,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("read SandboxTemplate %s/%s: %w", a.namespace, a.templateName, err)
	}

	blueprint, found, err := unstructured.NestedMap(object.Object, "spec", "podTemplate")
	if err != nil {
		return nil, fmt.Errorf("decode SandboxTemplate %s/%s podTemplate: %w", a.namespace, a.templateName, err)
	}
	if !found {
		return nil, fmt.Errorf("SandboxTemplate %s/%s has no spec.podTemplate", a.namespace, a.templateName)
	}
	return runtime.DeepCopyJSON(blueprint), nil
}

// injectRunEnv adds the per-run image, environment, and mounts to the
// template's agent container. Server-supplied values replace a template entry
// with the same name, so a drifted template cannot shadow the mounted key.
//
// A team image runs its own entrypoint: the template's shell command is
// removed. A catalogue image keeps it. Both get writable /tmp and $HOME; the
// root filesystem stays read-only.
func injectRunEnv(podTemplate map[string]any, runEnv []map[string]any, req sandbox.RunRequest, secretName, initImage string) error {
	containers, found, err := unstructured.NestedSlice(podTemplate, "spec", "containers")
	if err != nil {
		return fmt.Errorf("decode podTemplate containers: %w", err)
	}
	if !found || len(containers) == 0 {
		return errors.New("podTemplate has no containers")
	}

	index := 0
	for i, raw := range containers {
		container, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("podTemplate containers[%d]: not an object", i)
		}
		if name, _, _ := unstructured.NestedString(container, "name"); name == agentContainerName {
			index = i
			break
		}
	}

	container, ok := containers[index].(map[string]any)
	if !ok {
		return fmt.Errorf("podTemplate containers[%d]: not an object", index)
	}
	if req.Image != "" {
		if err := unstructured.SetNestedField(container, req.Image, "image"); err != nil {
			return fmt.Errorf("override template image: %w", err)
		}
	}
	if req.TeamImage || req.Kind == "coding" || req.Kind == "verify" {
		// The image is the harness; the template's shell stub would replace
		// it. Coding and verify bundles are platform-owned and always run
		// their ENTRYPOINT, whether or not runtime.yaml pinned the image.
		delete(container, "command")
		delete(container, "args")
	}
	if req.Resources != nil {
		if err := applyResources(container, req.Resources); err != nil {
			return err
		}
	}

	existing, found, err := unstructured.NestedSlice(container, "env")
	if err != nil {
		return fmt.Errorf("decode podTemplate env: %w", err)
	}
	if !found {
		existing = nil
	}
	container["env"] = mergeEnv(existing, runEnv)

	mounts := []volumeMount{
		{name: volumeTmp, path: "/tmp"},
		{name: volumeHome, path: homePath},
	}
	if req.Kind == "coding" || req.Kind == "verify" {
		// The checkout and the harness's build tree live here. A size limit
		// turns a runaway build into pod eviction instead of a full node.
		mounts = append(mounts, volumeMount{name: volumeWorkspace, path: workspacePath})
	}
	if req.SkillsConfigMap != "" {
		mounts = append(mounts, volumeMount{name: volumeSkills, path: skillsPath, readOnly: true})
	}
	if len(req.MCPServers) > 0 {
		mounts = append(mounts, volumeMount{name: volumeMCP, path: mcpPath, readOnly: true})
	}
	if (req.Kind == "coding" || req.Kind == "verify") && req.GitToken != "" {
		mounts = append(mounts, volumeMount{name: volumeGitToken, path: gitTokenPath, readOnly: true})
	}
	if err := ensureMounts(container, mounts); err != nil {
		return err
	}
	containers[index] = container
	if err := unstructured.SetNestedSlice(podTemplate, containers, "spec", "containers"); err != nil {
		return fmt.Errorf("write podTemplate containers: %w", err)
	}

	volumes := []volume{
		{name: volumeTmp, source: map[string]any{"emptyDir": map[string]any{}}},
		{name: volumeHome, source: map[string]any{"emptyDir": map[string]any{}}},
	}
	if req.Kind == "coding" || req.Kind == "verify" {
		volumes = append(volumes, volume{
			name: volumeWorkspace,
			source: map[string]any{"emptyDir": map[string]any{
				"sizeLimit": workspaceSizeLimit,
			}},
		})
	}
	if req.SkillsConfigMap != "" {
		volumes = append(volumes, volume{
			name: volumeSkills,
			source: map[string]any{
				"configMap": map[string]any{"name": req.SkillsConfigMap},
			},
		})
	}
	if len(req.MCPServers) > 0 {
		// Mount only mcp.json. The same Secret holds the virtual key and the
		// claims JWT; a whole-Secret mount would put those on disk too.
		volumes = append(volumes, volume{
			name: volumeMCP,
			source: map[string]any{
				"secret": map[string]any{
					"secretName": secretName,
					"items": []any{
						map[string]any{"key": mcpFile, "path": mcpFile},
					},
				},
			},
		})
	}
	if (req.Kind == "coding" || req.Kind == "verify") && req.GitToken != "" {
		// Mount only the repository token so a long run can pick up a rotated
		// token from the stable file without exposing the other Secret keys.
		volumes = append(volumes, volume{
			name: volumeGitToken,
			source: map[string]any{
				"secret": map[string]any{
					"secretName":  secretName,
					"defaultMode": int64(0o444),
					"items": []any{
						map[string]any{"key": secretKeyGit, "path": gitTokenFile},
					},
				},
			},
		})
	}
	if err := ensureVolumes(podTemplate, volumes); err != nil {
		return err
	}
	if initImage == "" {
		initImage = DefaultEgressSettleImage
	}
	return ensureEgressSettleInitWithImage(podTemplate, initImage)
}

// ensureEgressSettleInit adds a short init container that keeps the agent from
// racing the CNI. kube-router installs a new pod's egress rules a second or so
// after the pod starts; until then a connection the policy admits is refused.
// The harness's first action is a git clone, so without the gate the run fails
// before it can reach the proxy. The container is idempotent and does not
// replace one a template already declares.
func ensureEgressSettleInit(podTemplate map[string]any) error {
	return ensureEgressSettleInitWithImage(podTemplate, DefaultEgressSettleImage)
}

func ensureEgressSettleInitWithImage(podTemplate map[string]any, image string) error {
	existing, found, err := unstructured.NestedSlice(podTemplate, "spec", "initContainers")
	if err != nil {
		return fmt.Errorf("decode podTemplate initContainers: %w", err)
	}
	if !found {
		existing = nil
	}
	for _, raw := range existing {
		container, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(container, "name"); name == egressSettleInitName {
			return nil
		}
	}
	settle := map[string]any{
		"name":            egressSettleInitName,
		"image":           image,
		"imagePullPolicy": "IfNotPresent",
		"command":         []any{"sleep", egressSettleSeconds},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"readOnlyRootFilesystem":   true,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
		},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "10m", "memory": "8Mi"},
			"limits":   map[string]any{"cpu": "100m", "memory": "32Mi"},
		},
	}
	existing = append(existing, settle)
	if err := unstructured.SetNestedSlice(podTemplate, existing, "spec", "initContainers"); err != nil {
		return fmt.Errorf("write podTemplate initContainers: %w", err)
	}
	return nil
}

type volumeMount struct {
	name     string
	path     string
	readOnly bool
}

type volume struct {
	name   string
	source map[string]any
}

// ensureMounts adds each mount, replacing an existing entry with the same
// name or path so a drifted template cannot produce two mounts on one path.
func ensureMounts(container map[string]any, wanted []volumeMount) error {
	existing, _, err := unstructured.NestedSlice(container, "volumeMounts")
	if err != nil {
		return fmt.Errorf("decode podTemplate volumeMounts: %w", err)
	}
	for _, want := range wanted {
		entry := map[string]any{"name": want.name, "mountPath": want.path}
		if want.readOnly {
			entry["readOnly"] = true
		}
		replaced := false
		for i, raw := range existing {
			mount, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := mount["name"].(string)
			path, _ := mount["mountPath"].(string)
			if name != want.name && path != want.path {
				continue
			}
			existing[i] = entry
			replaced = true
		}
		if !replaced {
			existing = append(existing, entry)
		}
	}
	container["volumeMounts"] = existing
	return nil
}

// ensureVolumes adds each volume, replacing an entry with the same name. The
// per-run volumes must win: a template that declared them cannot keep an older
// image or ConfigMap in place.
func ensureVolumes(podTemplate map[string]any, wanted []volume) error {
	spec, found, err := unstructured.NestedMap(podTemplate, "spec")
	if err != nil {
		return fmt.Errorf("decode podTemplate spec: %w", err)
	}
	if !found {
		return errors.New("podTemplate has no spec")
	}
	existing, _, err := unstructured.NestedSlice(spec, "volumes")
	if err != nil {
		return fmt.Errorf("decode podTemplate volumes: %w", err)
	}
	for _, want := range wanted {
		entry := map[string]any{"name": want.name}
		for key, value := range want.source {
			entry[key] = value
		}
		replaced := false
		for i, raw := range existing {
			current, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if name, _ := current["name"].(string); name == want.name {
				existing[i] = entry
				replaced = true
			}
		}
		if !replaced {
			existing = append(existing, entry)
		}
	}
	if err := unstructured.SetNestedSlice(podTemplate, existing, "spec", "volumes"); err != nil {
		return fmt.Errorf("write podTemplate volumes: %w", err)
	}
	return nil
}

// applyResources replaces the template's 100m/64Mi profile for a bundle that
// declares its own. A coding harness runs builds and a test suite, which the
// shell stub's limits cannot hold.
func applyResources(container map[string]any, wanted *sandbox.Resources) error {
	resources := map[string]any{}
	requests := resourceQuantities(wanted.Requests)
	if len(requests) > 0 {
		resources["requests"] = requests
	}
	limits := resourceQuantities(wanted.Limits)
	if len(limits) > 0 {
		resources["limits"] = limits
	}
	container["resources"] = resources
	return nil
}

func resourceQuantities(list sandbox.ResourceList) map[string]any {
	quantities := map[string]any{}
	if list.CPU != "" {
		quantities["cpu"] = list.CPU
	}
	if list.Memory != "" {
		quantities["memory"] = list.Memory
	}
	if list.EphemeralStorage != "" {
		quantities["ephemeral-storage"] = list.EphemeralStorage
	}
	return quantities
}

// mergeEnv appends runEnv after the template's env, replacing entries the
// template already declares under the same name.
func mergeEnv(existing []any, runEnv []map[string]any) []any {
	overrides := make(map[string]bool, len(runEnv))
	for _, entry := range runEnv {
		name, _ := entry["name"].(string)
		overrides[name] = true
	}
	merged := make([]any, 0, len(existing)+len(runEnv))
	for _, raw := range existing {
		entry, ok := raw.(map[string]any)
		if !ok {
			merged = append(merged, raw)
			continue
		}
		if name, _ := entry["name"].(string); overrides[name] {
			continue
		}
		merged = append(merged, entry)
	}
	for _, entry := range runEnv {
		merged = append(merged, entry)
	}
	return merged
}
