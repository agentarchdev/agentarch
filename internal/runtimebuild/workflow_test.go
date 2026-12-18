package runtimebuild

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v3"
)

// TestRuntimeBuildWorkflowContract keeps the dispatched nine inputs, the
// least-privilege permissions and the pinned actions in lockstep with the
// ActionsClient.
func TestRuntimeBuildWorkflowContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "runtime-build.yml"))
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}
	var workflow struct {
		Name    string `yaml:"name"`
		RunName string `yaml:"run-name"`
		On      struct {
			WorkflowDispatch struct {
				Inputs map[string]map[string]any `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress bool   `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Jobs map[string]struct {
			RunsOn         string            `yaml:"runs-on"`
			TimeoutMinutes string            `yaml:"timeout-minutes"`
			Env            map[string]string `yaml:"env"`
			Steps          []struct {
				Name string            `yaml:"name"`
				Uses string            `yaml:"uses"`
				If   string            `yaml:"if"`
				With map[string]any    `yaml:"with"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	if workflow.Name != "runtime-build" {
		t.Fatalf("workflow name = %q", workflow.Name)
	}
	if workflow.RunName != "runtime-build-${{ inputs.build_id }}" {
		t.Fatalf("run-name = %q, want runtime-build-<build_id>", workflow.RunName)
	}

	wantInputs := DispatchInputs(testBuildForClient(), TimeoutMinutes(DefaultBuildTimeout))
	if len(workflow.On.WorkflowDispatch.Inputs) != len(wantInputs) || len(wantInputs) != 9 {
		t.Fatalf("workflow inputs = %d, DispatchInputs = %d, want exactly 9",
			len(workflow.On.WorkflowDispatch.Inputs), len(wantInputs))
	}
	for key := range wantInputs {
		input, ok := workflow.On.WorkflowDispatch.Inputs[key]
		if !ok {
			t.Fatalf("workflow missing dispatch input %q", key)
		}
		if input["required"] != true {
			t.Fatalf("workflow input %q is not required", key)
		}
	}

	wantPermissions := map[string]string{"contents": "read", "packages": "write", "id-token": "write"}
	if len(workflow.Permissions) != len(wantPermissions) {
		t.Fatalf("permissions = %v, want %v", workflow.Permissions, wantPermissions)
	}
	for key, want := range wantPermissions {
		if workflow.Permissions[key] != want {
			t.Fatalf("permission %q = %q, want %q", key, workflow.Permissions[key], want)
		}
	}
	if workflow.Concurrency.CancelInProgress {
		t.Fatalf("concurrency must not cancel in-progress builds")
	}
	if !regexp.MustCompile(`inputs\.runtime_name`).MatchString(workflow.Concurrency.Group) {
		t.Fatalf("concurrency group %q is not per runtime", workflow.Concurrency.Group)
	}

	job, ok := workflow.Jobs["build"]
	if !ok {
		t.Fatalf("workflow has no build job")
	}
	wantTimeout := "${{ fromJSON(inputs.timeout_minutes) }}"
	if job.RunsOn != "ubuntu-latest" || job.TimeoutMinutes != wantTimeout {
		t.Fatalf("job runs-on/timeout = %q/%q, want ubuntu-latest/%q", job.RunsOn, job.TimeoutMinutes, wantTimeout)
	}
	for key, value := range map[string]string{
		"BUILD_CPUS": "2", "BUILD_MEMORY": "4g", "BUILD_DISK_GB": "10",
	} {
		if job.Env[key] != value {
			t.Fatalf("job env %s = %q, want %q", key, job.Env[key], value)
		}
	}
	if _, fixed := job.Env["STAGE_TIMEOUT"]; fixed {
		t.Fatalf("job env STAGE_TIMEOUT must be derived from the validated timeout_minutes input")
	}

	pinned := regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
	sawCheckout, sawBuild, sawUpload, sawSummary := false, false, false, false
	for _, step := range job.Steps {
		if step.Run != "" && strings.Contains(step.Run, "${{") {
			t.Fatalf("step %q interpolates a GitHub expression into a shell script", step.Name)
		}
		if step.Name == "Write the job summary" {
			sawSummary = true
			for _, key := range []string{"SUMMARY_BUILD_ID", "SUMMARY_RUNTIME_NAME", "SUMMARY_PLATFORMS", "SUMMARY_IMAGE_REPOSITORY"} {
				if _, ok := step.Env[key]; !ok {
					t.Fatalf("summary step lacks env %s", key)
				}
			}
		}
		if step.Uses != "" {
			if !pinned.MatchString(step.Uses) {
				t.Fatalf("action %q is not pinned to a 40-hex commit", step.Uses)
			}
			if regexp.MustCompile(`^actions/checkout@`).MatchString(step.Uses) {
				sawCheckout = step.With["persist-credentials"] == false
			}
		}
		if step.Run != "" && regexp.MustCompile(`runtimes/builder/build\.sh`).MatchString(step.Run) {
			sawBuild = true
			if step.Env["GITHUB_TOKEN"] != "${{ secrets.GITHUB_TOKEN }}" {
				t.Fatalf("build step lacks the job-scoped GITHUB_TOKEN")
			}
			for key := range wantInputs {
				envKey := strings.ToUpper(key)
				if key == "timeout_minutes" {
					envKey = "TIMEOUT_MINUTES"
				}
				if _, ok := step.Env[envKey]; !ok {
					t.Fatalf("build step lacks input env %s", envKey)
				}
			}
			for _, banned := range []string{"CONFIG_TOKEN", "AGENTARCH_BUILDER", "DATABASE_URL", "LITELLM", "CLAIMS"} {
				for key := range step.Env {
					if regexp.MustCompile(banned).MatchString(key) {
						t.Fatalf("build step carries forbidden env %q", key)
					}
				}
			}
		}
		if step.If == "always()" && step.Uses != "" && regexp.MustCompile(`^actions/upload-artifact@`).MatchString(step.Uses) {
			sawUpload = step.With["name"] == ArtifactName
		}
	}
	if !sawCheckout {
		t.Fatalf("workflow checkout step must disable persisted credentials")
	}
	if !sawBuild {
		t.Fatalf("workflow does not invoke runtimes/builder/build.sh")
	}
	if !sawUpload {
		t.Fatalf("workflow does not always upload the %s artifact", ArtifactName)
	}
	if !sawSummary {
		t.Fatalf("workflow has no job summary step")
	}
}

// TestRuntimeBuilderHookScriptContract keeps the build script's hook
// placement, exit-code mapping and default GHCR-only guard in lockstep with
// the workflow contract.
func TestRuntimeBuilderHookScriptContract(t *testing.T) {
	buildRaw, err := os.ReadFile(filepath.Join("..", "..", "runtimes", "builder", "build.sh"))
	if err != nil {
		t.Fatalf("read build.sh: %v", err)
	}
	build := string(buildRaw)
	mainStart := strings.Index(build, "main() {")
	if mainStart < 0 {
		t.Fatal("build.sh has no main function")
	}
	mainBody := build[mainStart:]
	order := []string{"validate_inputs\n", "generate_context\n", "registry_login\n", "unset GITHUB_TOKEN\n", "start_builder\n", "build_and_push\n"}
	last := -1
	for _, token := range order {
		idx := strings.Index(mainBody, token)
		if idx < 0 {
			t.Fatalf("build.sh main() does not run %q in the expected hook pipeline", strings.TrimSpace(token))
		}
		if idx <= last {
			t.Fatalf("build.sh main() runs %q out of order", strings.TrimSpace(token))
		}
		last = idx
	}
	for _, want := range []string{
		"registry-login.sh",
		`fail "base" "base_pull_failed"`,
		`fail "push" "registry_auth_failed"`,
		"scrub_stream < \"$hook_log\"",
	} {
		if !strings.Contains(build, want) {
			t.Fatalf("build.sh missing hook contract fragment %q", want)
		}
	}

	hookPath := filepath.Join("..", "..", "runtimes", "builder", "registry-login.sh")
	info, err := os.Stat(hookPath)
	if err != nil {
		t.Fatalf("stat registry-login.sh: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatal("registry-login.sh is not executable")
	}
	hookRaw, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("read registry-login.sh: %v", err)
	}
	hook := string(hookRaw)
	for _, want := range []string{
		`if [ "$registry_host" != "ghcr.io" ]; then`,
		"docker login ghcr.io",
		"--password-stdin",
		`GITHUB_TOKEN`,
	} {
		if !strings.Contains(hook, want) {
			t.Fatalf("default registry-login.sh missing %q", want)
		}
	}
}
