package k8s

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/agentarchdev/agentarch/internal/sandbox"
)

func codingRequest() sandbox.RunRequest {
	req := testRequest()
	req.Kind = "coding"
	req.GitToken = "ghs_theinstallationtoken"
	req.Task = "Fix the failing test"
	req.CardTitle = "Card title"
	req.CardURL = "https://github.com/orgs/agentarchdev/projects/1"
	req.Repository = "agentarchdev/agentarch"
	req.Resources = &sandbox.Resources{
		Requests: sandbox.ResourceList{CPU: "500m", Memory: "1Gi"},
		Limits:   sandbox.ResourceList{CPU: "2", Memory: "4Gi", EphemeralStorage: "8Gi"},
	}
	return req
}

func TestCreateRunsTheCodingHarness(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()

	if _, err := adapter.Create(ctx, codingRequest()); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	object := mustGetSandbox(t, client)
	container := agentContainer(t, object)

	if _, found, _ := unstructured.NestedFieldNoCopy(container, "command"); found {
		t.Fatalf("container command = %v, want it removed so the image ENTRYPOINT runs", container["command"])
	}
	if image, _, _ := unstructured.NestedString(container, "image"); image != "busybox:1.36" {
		t.Fatalf("container image = %q, want the template image", image)
	}

	env := envByName(t, container)
	if got := env[envTask]["value"]; got != "Fix the failing test" {
		t.Fatalf("%s = %v, want the card body", envTask, got)
	}
	if got := env[envCardTitle]["value"]; got != "Card title" {
		t.Fatalf("%s = %v, want the card title", envCardTitle, got)
	}
	if got := env[envCardURL]["value"]; got != "https://github.com/orgs/agentarchdev/projects/1" {
		t.Fatalf("%s = %v, want the card URL", envCardURL, got)
	}
	if got := env[envRepository]["value"]; got != "agentarchdev/agentarch" {
		t.Fatalf("%s = %v, want the repository", envRepository, got)
	}
	if got := env[envRunID]["value"]; got != testRunID {
		t.Fatalf("%s = %v, want the run id", envRunID, got)
	}
	assertSecretRef(t, env, envGitToken, "run-"+testRunID, secretKeyGit)

	resources, found, _ := unstructured.NestedMap(container, "resources")
	if !found {
		t.Fatalf("container resources missing")
	}
	if got, _, _ := unstructured.NestedString(resources, "limits", "memory"); got != "4Gi" {
		t.Fatalf("resources.limits.memory = %q, want 4Gi", got)
	}
	if got, _, _ := unstructured.NestedString(resources, "requests", "cpu"); got != "500m" {
		t.Fatalf("resources.requests.cpu = %q, want 500m", got)
	}

	mounts := mountsByPath(t, container)
	if _, ok := mounts[workspacePath]; !ok {
		t.Fatalf("mounts = %v, want %s", mounts, workspacePath)
	}
	volumes := volumesByName(t, object)
	workspace, ok := volumes[volumeWorkspace]
	if !ok {
		t.Fatalf("volumes = %v, want %s", volumes, volumeWorkspace)
	}
	limit, _, _ := unstructured.NestedString(workspace, "emptyDir", "sizeLimit")
	if limit != workspaceSizeLimit {
		t.Fatalf("workspace sizeLimit = %q, want %q", limit, workspaceSizeLimit)
	}
}

func TestCreateWritesTheGitTokenOnlyToTheRunSecret(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()

	if _, err := adapter.Create(ctx, codingRequest()); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	secret, err := client.Resource(secretGVR).Namespace(testNamespace).
		Get(ctx, "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Secret unexpected error: %v", err)
	}
	stringData, _, _ := unstructured.NestedStringMap(secret.Object, "stringData")
	if stringData[secretKeyGit] != "ghs_theinstallationtoken" {
		t.Fatalf("Secret %s = %q, want the run token", secretKeyGit, stringData[secretKeyGit])
	}
}

// A shell run never receives a repository credential, even if one is supplied
// by mistake: the harness contract belongs to the coding kind alone.
func TestCreateOmitsCodingInputForAShellRun(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()

	req := codingRequest()
	req.Kind = ""
	if _, err := adapter.Create(ctx, req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	object := mustGetSandbox(t, client)
	container := agentContainer(t, object)
	if _, found, _ := unstructured.NestedFieldNoCopy(container, "command"); !found {
		t.Fatalf("container command missing, want the template command kept")
	}
	env := envByName(t, container)
	for _, name := range []string{envTask, envCardTitle, envCardURL, envRepository, envGitToken} {
		if _, ok := env[name]; ok {
			t.Fatalf("shell run env has %s, want it coding-only", name)
		}
	}
	if _, ok := mountsByPath(t, container)[workspacePath]; ok {
		t.Fatalf("shell run mounts %s, want it coding-only", workspacePath)
	}

	secret, err := client.Resource(secretGVR).Namespace(testNamespace).
		Get(ctx, "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Secret unexpected error: %v", err)
	}
	stringData, _, _ := unstructured.NestedStringMap(secret.Object, "stringData")
	if _, ok := stringData[secretKeyGit]; ok {
		t.Fatalf("shell run Secret has %s, want it coding-only", secretKeyGit)
	}
}
