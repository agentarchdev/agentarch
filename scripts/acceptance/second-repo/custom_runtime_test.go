package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

func customFixtureRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	return filepath.Join(root, customRuntimeDir)
}

func customFixtureRecipe(t *testing.T) (factory.HarnessBaseManifest, []byte, factory.Recipe) {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	manifest, err := factory.LoadHarnessBaseManifest(filepath.Join(root, "runtimes", "harness-base.yaml"))
	if err != nil {
		t.Fatalf("LoadHarnessBaseManifest: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, customFixtureRecipePath))
	if err != nil {
		t.Fatalf("read fixture recipe: %v", err)
	}
	recipe, failure := runtimebuild.ValidateRecipeBytes(customRecipePath, customRuntimeName, raw, manifest.Reference())
	if failure != nil {
		t.Fatalf("ValidateRecipeBytes: %s/%s: %s", failure.Stage, failure.Reason, failure.Message)
	}
	return manifest, raw, recipe
}

func customTestImageRef() string {
	return "127.0.0.1:5000/agentarch/" + customRuntimeName + "@sha256:" + strings.Repeat("ab", 32)
}

func TestCustomRuntimeRecipeFixtureValidatesAgainstPublishedBase(t *testing.T) {
	manifest, _, recipe := customFixtureRecipe(t)
	if recipe.Name != customRuntimeName {
		t.Fatalf("recipe name = %q, want %q", recipe.Name, customRuntimeName)
	}
	if recipe.Base != manifest.Reference() {
		t.Fatalf("recipe base = %q, want published %q", recipe.Base, manifest.Reference())
	}
	if recipe.Env["ACCEPTANCE_RUNTIME"] != customRuntimeName {
		t.Fatalf("recipe env = %v, want ACCEPTANCE_RUNTIME=%s", recipe.Env, customRuntimeName)
	}
	if len(recipe.Setup) != 1 || !strings.Contains(recipe.Setup[0], "nodejs") {
		t.Fatalf("recipe setup = %v, want a Node.js install step", recipe.Setup)
	}
	if recipe.Defaults == nil || len(recipe.Defaults.GateCommands) != 1 || len(recipe.Defaults.VerifyCommands) != 1 ||
		!strings.Contains(recipe.Defaults.GateCommands[0], "recipe-default-gate") ||
		!strings.Contains(recipe.Defaults.VerifyCommands[0], "recipe-default-verify") {
		t.Fatalf("recipe defaults = %+v, want deliberately distinct defaults overridden by workspace checks", recipe.Defaults)
	}
	if got := strings.Join(recipe.RecipePlatforms(), ","); got != "linux/amd64" {
		t.Fatalf("recipe platforms = %q, want linux/amd64", got)
	}
}

func TestCustomRuntimeConfigMaterializesPinAndSnapshots(t *testing.T) {
	manifest, raw, recipe := customFixtureRecipe(t)
	digest := factory.RecipeDigest(raw)
	imageRef := customTestImageRef()
	configDir := t.TempDir()
	if err := materializeCustomRuntimeConfig(configDir, customFixtureRoot(t), raw, recipe, digest, manifest.Reference(), imageRef); err != nil {
		t.Fatalf("materializeCustomRuntimeConfig: %v", err)
	}
	tree, err := factory.Load(configDir, factory.LoadOptions{
		HarnessBase:       manifest.Reference(),
		AllowedRegistries: []string{"127.0.0.1:5000"},
	})
	if err != nil {
		t.Fatalf("factory.Load: %v", err)
	}
	scenario := &customScenario{
		manifest:     manifest,
		recipeRaw:    raw,
		recipe:       recipe,
		recipeDigest: digest,
		imageRef:     imageRef,
		snapshots:    map[string]factory.Snapshot{},
		workspaces:   map[string]factory.Workspace{},
	}
	for _, workspace := range tree.Workspaces {
		scenario.workspaces[workspace.Name] = workspace
		snapshot, err := factory.BuildSnapshot(workspace)
		if err != nil {
			t.Fatalf("BuildSnapshot(%s): %v", workspace.Name, err)
		}
		scenario.snapshots[workspace.Name] = snapshot
	}
	if err := scenario.assertWorkspaceSnapshots(); err != nil {
		t.Fatalf("assertWorkspaceSnapshots: %v", err)
	}
}

func TestCustomRuntimeConfigRejectsMismatchedBaseAndRegistry(t *testing.T) {
	manifest, raw, recipe := customFixtureRecipe(t)
	digest := factory.RecipeDigest(raw)
	imageRef := customTestImageRef()
	configDir := t.TempDir()
	if err := materializeCustomRuntimeConfig(configDir, customFixtureRoot(t), raw, recipe, digest, manifest.Reference(), imageRef); err != nil {
		t.Fatalf("materializeCustomRuntimeConfig: %v", err)
	}
	otherBase := "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("cd", 32)
	if _, err := factory.Load(configDir, factory.LoadOptions{
		HarnessBase:       otherBase,
		AllowedRegistries: []string{"127.0.0.1:5000"},
	}); err == nil || !strings.Contains(err.Error(), "harness base") {
		t.Fatalf("Load with mismatched base = %v, want a harness base error", err)
	}
	if _, err := factory.Load(configDir, factory.LoadOptions{
		HarnessBase:       manifest.Reference(),
		AllowedRegistries: []string{"ghcr.io"},
	}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("Load with disallowed registry = %v, want a registry allow-list error", err)
	}
}

func TestParseMarkersReadsCustomRuntimeOutcomeAndVerification(t *testing.T) {
	failureOutput := `noise
agentarch-run: markers-begin fff
agentarch-run: outcome failed stage gate reason gate failed: workspace-gate-failed
agentarch-run: head-commit abc123
agentarch-run: markers-end fff
`
	failed, err := parseMarkers([]byte(failureOutput))
	if err != nil {
		t.Fatalf("parseMarkers(failure): %v", err)
	}
	if failed.Outcome != "failed stage gate reason gate failed: workspace-gate-failed" || failed.HeadCommit != "abc123" {
		t.Fatalf("failure markers = %+v", failed)
	}

	verifyOutput := `noise
agentarch-run: markers-begin aaa
agentarch-run: outcome succeeded
agentarch-run: verification-pass
agentarch-run: head-commit 0123456789abcdef
agentarch-run: verification-findings {"checks":[{"command":"node --test","passed":true}],"review":"ok","issues":[]}
agentarch-run: result verification passed at 0123456789abcdef
agentarch-run: markers-end aaa
`
	verified, err := parseMarkers([]byte(verifyOutput))
	if err != nil {
		t.Fatalf("parseMarkers(verify): %v", err)
	}
	if verified.Outcome != "succeeded" || verified.Verification != "pass" ||
		verified.HeadCommit != "0123456789abcdef" ||
		!strings.Contains(verified.Result, "verification passed") {
		t.Fatalf("verify markers = %+v", verified)
	}
	findings, err := parseCustomFindings(verified.VerificationFindings)
	if err != nil {
		t.Fatalf("parseCustomFindings: %v", err)
	}
	if len(findings.Checks) != 1 || findings.Checks[0].Command != "node --test" || !findings.Checks[0].Passed || findings.Review != "ok" {
		t.Fatalf("findings = %+v", findings)
	}
	artifact := handoff.BuildArtifact(verifyOutput, "")
	if artifact.Verification == nil || artifact.Verification.Result != "pass" || artifact.HeadCommit != "0123456789abcdef" {
		t.Fatalf("artifact = %+v, want pass at exact head", artifact)
	}

	failVerifyOutput := `agentarch-run: markers-begin bbb
agentarch-run: outcome failed stage verify reason verification failed: check failed
agentarch-run: verification-fail
agentarch-run: head-commit 0123456789abcdef
agentarch-run: verification-findings {"checks":[{"command":"node -e fail","passed":false,"output":"workspace-verify-failed"}],"issues":["check failed"]}
agentarch-run: result verification failed at 0123456789abcdef
agentarch-run: markers-end bbb
`
	failedVerify, err := parseMarkers([]byte(failVerifyOutput))
	if err != nil {
		t.Fatalf("parseMarkers(verify failure): %v", err)
	}
	if failedVerify.Verification != "fail" || !strings.HasPrefix(failedVerify.Outcome, "failed stage verify reason") {
		t.Fatalf("verify failure markers = %+v", failedVerify)
	}
	failedArtifact := handoff.BuildArtifact(failVerifyOutput, "")
	if failedArtifact.Verification == nil || failedArtifact.Verification.Result != "fail" || failedArtifact.Outcome == nil || failedArtifact.Outcome.Stage != "verify" {
		t.Fatalf("verify failure artifact = %+v", failedArtifact)
	}
}

func TestCheckCustomDiagAcceptsWorkspaceDeclaredCommandsAndRejectsRecipeDefaults(t *testing.T) {
	runID := customInitialRunID
	diag := strings.Join([]string{
		"uid=65534",
		"rootfs=readonly",
		"home_writable=yes",
		"home=/home/agent",
		"node_version=v18.20.4",
		"go_present=no",
		"runner_role=coding",
		"acceptance_runtime=" + customRuntimeName,
		`gate_commands=["node --test","node scripts/gate-check.js"]`,
		`verify_commands=["node --test","node scripts/verify-check.js"]`,
		"git_token_set=no",
	}, "\n")
	scenario := &customScenario{workDir: t.TempDir()}
	expectedDir := scenario.runWorkspace(runID)
	if err := os.MkdirAll(filepath.Join(expectedDir, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := scenario.diagPath(runID)
	if err := os.WriteFile(path, []byte(diag), 0o644); err != nil {
		t.Fatal(err)
	}
	gate := []string{"node --test", "node scripts/gate-check.js"}
	if err := scenario.checkCustomDiag(path, "coding", gate); err != nil {
		t.Fatalf("checkCustomDiag(valid): %v", err)
	}
	bad := strings.Replace(diag, `"node --test","node scripts/gate-check.js"`, `"echo recipe-default-gate-must-not-run"`, 1)
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := scenario.checkCustomDiag(path, "coding", gate); err == nil {
		t.Fatal("checkCustomDiag accepted a recipe-default command")
	}
}

func TestFakeModelGatewayRecordsRequestAndReturnsReview(t *testing.T) {
	gateway := &fakeModelGateway{review: customModelReview}
	body := `{"model":"deepseek-flash","messages":[{"role":"user","content":"review this"}]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer secondrepo-fake-key")
	recorder := httptest.NewRecorder()
	gateway.handle(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Choices) != 1 || response.Choices[0].Message.Content != customModelReview {
		t.Fatalf("response = %+v", response)
	}
	requests := gateway.snapshot()
	if len(requests) != 1 || requests[0].Path != "/v1/chat/completions" ||
		requests[0].Authorization != "Bearer secondrepo-fake-key" || requests[0].Body != body {
		t.Fatalf("recorded requests = %+v", requests)
	}
	missing := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	recorder = httptest.NewRecorder()
	gateway.handle(recorder, missing)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("GET /v1/models status = %d, want 404", recorder.Code)
	}
	if len(gateway.snapshot()) != 2 {
		t.Fatalf("gateway recorded %d requests, want 2", len(gateway.snapshot()))
	}
}

func TestCustomBoardAndHandoffMoveCardToWorkspaceColumns(t *testing.T) {
	fakeBoard := newCustomBoard("Verify")
	moved, err := runCustomHandoff(context.Background(), fakeBoard, handoff.Request{
		WorkspaceID:   "ws",
		Provider:      handoff.ProviderGitHub,
		Ref:           board.ItemRef{Board: "1", Item: "PVTI_node_workbench_test"},
		Status:        "succeeded",
		RunID:         customVerifyRunID,
		Mapping:       &handoff.Mapping{ProjectNumber: "1", SuccessColumn: "Review", FailureColumn: "Blocked"},
		StartedColumn: "Verify",
		HumanColumns:  []string{"Review"},
	})
	if err != nil {
		t.Fatalf("runCustomHandoff: %v", err)
	}
	if moved.Column != "Review" || !moved.Moved || fakeBoard.Column() != "Review" {
		t.Fatalf("handoff outcome = %+v board = %q, want moved to Review", moved, fakeBoard.Column())
	}
	if fakeBoard.LastComment() == "" {
		t.Fatal("handoff left no card comment")
	}
}
