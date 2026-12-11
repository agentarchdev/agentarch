package k8s

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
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

// injectRunEnv adds the per-run environment to the template's agent container.
// Server-supplied values replace a template entry with the same name, so a
// drifted template cannot shadow the mounted key.
func injectRunEnv(podTemplate map[string]any, runEnv []map[string]any, image string) error {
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
	if image != "" {
		if err := unstructured.SetNestedField(container, image, "image"); err != nil {
			return fmt.Errorf("override template image: %w", err)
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
	containers[index] = container
	if err := unstructured.SetNestedSlice(podTemplate, containers, "spec", "containers"); err != nil {
		return fmt.Errorf("write podTemplate containers: %w", err)
	}
	return nil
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
