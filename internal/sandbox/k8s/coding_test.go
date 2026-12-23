package k8s

import (
	"context"
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/agentarchdev/agentarch/internal/lesson"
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
	if got := env[envGitTokenFile]["value"]; got != gitTokenPath+"/"+gitTokenFile {
		t.Fatalf("%s = %v, want the mounted token file path", envGitTokenFile, got)
	}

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
	if _, found := env[envLessons]; found {
		t.Fatal("coding run without lessons carried AGENTARCH_LESSONS")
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

func TestRefreshGitTokenUpdatesTheRunSecretInPlace(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()
	ref, err := adapter.Create(ctx, codingRequest())
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if err := adapter.RefreshGitToken(ctx, ref, "ghs_rotated"); err != nil {
		t.Fatalf("RefreshGitToken() unexpected error: %v", err)
	}
	secret, err := client.Resource(secretGVR).Namespace(testNamespace).
		Get(ctx, "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Secret unexpected error: %v", err)
	}
	data, _, _ := unstructured.NestedStringMap(secret.Object, "data")
	if got := data[secretKeyGit]; got != "Z2hzX3JvdGF0ZWQ=" {
		t.Fatalf("Secret %s = %q, want the base64 rotated token", secretKeyGit, got)
	}
	if err := adapter.RefreshGitToken(ctx, ref, ""); err == nil {
		t.Fatal("RefreshGitToken(empty) succeeded, want refusal")
	}
}

func testSelectedLesson() lesson.Selected {
	return lesson.Selected{
		Lesson: lesson.Lesson{
			ID: "L-01J9Z6K3Q8", Workspace: "ws", Role: "writer",
			Text: "Add the unknown-key test beside the loader change.",
		},
		Ref: lesson.LessonRef{
			ID: "L-01J9Z6K3Q8", Digest: "digest-1",
			SourceURL: "https://github.com/agentarchdev/agentarch/pull/1", ReviewedBy: "alice",
		},
		Text: "Add the unknown-key test beside the loader change.",
	}
}

func TestCreateInjectsLessonsIntoACodingRun(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()
	req := codingRequest()
	req.Lessons = []lesson.Selected{testSelectedLesson()}
	// A bundle environment entry with the reserved name must not shadow the
	// adapter's injected value.
	req.Env = append(req.Env, sandbox.EnvVar{Name: envLessons, Value: "bundle-value"})

	if _, err := adapter.Create(ctx, req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	object := mustGetSandbox(t, client)
	env := envByName(t, agentContainer(t, object))
	entry, ok := env[envLessons]
	if !ok {
		t.Fatal("coding run env has no AGENTARCH_LESSONS")
	}
	value, _ := entry["value"].(string)
	if value == "" || value == "bundle-value" {
		t.Fatalf("AGENTARCH_LESSONS = %q, want the adapter's JSON injection", value)
	}
	var decoded []lesson.Selected
	if err := json.Unmarshal([]byte(value), &decoded); err != nil {
		t.Fatalf("AGENTARCH_LESSONS is not valid JSON: %v (%q)", err, value)
	}
	if len(decoded) != 1 || decoded[0].Ref.ID != "L-01J9Z6K3Q8" ||
		decoded[0].Text != testSelectedLesson().Text {
		t.Fatalf("AGENTARCH_LESSONS = %+v, want the selected lesson", decoded)
	}
}

func TestCreateOmitsLessonsForAShellRun(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()
	req := codingRequest()
	req.Kind = ""
	req.Lessons = []lesson.Selected{testSelectedLesson()}

	if _, err := adapter.Create(ctx, req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	object := mustGetSandbox(t, client)
	env := envByName(t, agentContainer(t, object))
	if _, found := env[envLessons]; found {
		t.Fatal("shell run carried AGENTARCH_LESSONS")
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

func TestCreateInjectsFollowUpBranchAndFeedbackOnlyForCoding(t *testing.T) {
	client := newFakeClient(t, templateObject())
	adapter := newTestAdapter(t, client)
	ctx := context.Background()
	req := codingRequest()
	req.Branch = "agentarch/run-original-1"
	req.Feedback = "Source: check_run\nDetails:\nmake verify failed"
	// Bundle entries cannot shadow the platform's follow-up inputs.
	req.Env = append(req.Env,
		sandbox.EnvVar{Name: envBranch, Value: "main"},
		sandbox.EnvVar{Name: envFeedback, Value: "poisoned"},
	)
	if _, err := adapter.Create(ctx, req); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	object := mustGetSandbox(t, client)
	env := envByName(t, agentContainer(t, object))
	if got := env[envBranch]["value"]; got != "agentarch/run-original-1" {
		t.Fatalf("AGENTARCH_BRANCH = %v, want the linked branch", got)
	}
	if got := env[envFeedback]["value"]; got != req.Feedback {
		t.Fatalf("AGENTARCH_FEEDBACK = %v, want the bounded feedback", got)
	}

	client2 := newFakeClient(t, templateObject())
	adapter2 := newTestAdapter(t, client2)
	req.Kind = ""
	if _, err := adapter2.Create(ctx, req); err != nil {
		t.Fatalf("Create shell unexpected error: %v", err)
	}
	shellEnv := envByName(t, agentContainer(t, mustGetSandbox(t, client2)))
	if _, ok := shellEnv[envBranch]; ok {
		t.Fatal("shell run received AGENTARCH_BRANCH")
	}
	if _, ok := shellEnv[envFeedback]; ok {
		t.Fatal("shell run received AGENTARCH_FEEDBACK")
	}
}
