package runtimebuild

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v3"
)

// TestRuntimeBuildWorkflowContract keeps the dispatched eight inputs, the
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
			TimeoutMinutes int               `yaml:"timeout-minutes"`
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

	wantInputs := DispatchInputs(testBuildForClient())
	if len(workflow.On.WorkflowDispatch.Inputs) != len(wantInputs) || len(wantInputs) != 8 {
		t.Fatalf("workflow inputs = %d, DispatchInputs = %d, want exactly 8",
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
	if job.RunsOn != "ubuntu-latest" || job.TimeoutMinutes != 45 {
		t.Fatalf("job runs-on/timeout = %q/%d, want ubuntu-latest/45", job.RunsOn, job.TimeoutMinutes)
	}
	for key, value := range map[string]string{
		"BUILD_CPUS": "2", "BUILD_MEMORY": "4g", "BUILD_DISK_GB": "10", "STAGE_TIMEOUT": "1800",
	} {
		if job.Env[key] != value {
			t.Fatalf("job env %s = %q, want %q", key, job.Env[key], value)
		}
	}

	pinned := regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
	sawCheckout, sawBuild, sawUpload := false, false, false
	for _, step := range job.Steps {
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
}
