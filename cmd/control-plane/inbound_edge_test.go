package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type fakeWorkspacePointer struct {
	Workspace string
	Current   string
	Provider  string
	Project   string
	HasSquad  bool
}

func inboundEdgeHelperPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "scripts", "dev", "inbound-edge.sh"))
	if err != nil {
		t.Fatalf("resolve helper path: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("helper path %s: %v", path, err)
	}
	return path
}

// writeInboundEdgeFixtures builds the minimum cluster objects the helper reads:
// pointer ConfigMaps, their current snapshot ConfigMaps, and optional
// control-plane ConfigMap data. A fake kubectl serves them from disk.
func writeInboundEdgeFixtures(
	t *testing.T,
	pointers []fakeWorkspacePointer,
	controlPlaneData map[string]string,
) (fixturesDir, binDir string) {
	t.Helper()
	fixturesDir = t.TempDir()
	binDir = t.TempDir()

	items := make([]map[string]any, 0, len(pointers))
	for _, pointer := range pointers {
		current := pointer.Current
		if current == "" {
			current = "snapshot-" + pointer.Workspace
		}
		board := map[string]any{}
		if pointer.Provider != "" || pointer.Project != "" {
			board["provider"] = pointer.Provider
			board["project_number"] = pointer.Project
		}
		factoryBody, err := json.Marshal(map[string]any{
			"model":  "test-model",
			"board":  board,
			"policy": map[string]any{},
		})
		if err != nil {
			t.Fatalf("marshal factory data: %v", err)
		}
		snapshotData := map[string]string{
			"factory": string(factoryBody),
			"version": "test-version",
		}
		if pointer.HasSquad {
			snapshotData["squad"] = `{"leader":"writer","members":[],"stages":[]}`
		}
		snapshot := map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      current,
				"namespace": "control-plane",
			},
			"data": snapshotData,
		}
		writeJSONFixture(t, filepath.Join(fixturesDir, "snapshot-"+current+".json"), snapshot)

		items = append(items, map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "pointer-" + pointer.Workspace,
				"namespace": "control-plane",
				"labels": map[string]string{
					"agentarch/factory":           "pointer",
					"agentarch/factory.workspace": pointer.Workspace,
				},
			},
			"data": map[string]string{"current": current},
		})
	}
	writeJSONFixture(t, filepath.Join(fixturesDir, "pointers.json"), map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMapList",
		"items":      items,
	})
	if controlPlaneData != nil {
		writeJSONFixture(t, filepath.Join(fixturesDir, "control-plane-configmap.json"), map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "agentarch-control-plane",
				"namespace": "control-plane",
			},
			"data": controlPlaneData,
		})
	}

	kubectl := filepath.Join(binDir, "kubectl")
	script := `#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" != "-n" ] || [ "${2:-}" != "control-plane" ] || [ "${3:-}" != "get" ]; then
  printf 'unexpected kubectl invocation: %s\n' "$*" >&2
  exit 1
fi
shift 3
if [ "${1:-}" = "configmap" ] && [ "${2:-}" = "agentarch-control-plane" ]; then
  if [ "${FAKE_CONTROL_PLANE_CONFIGMAP:-0}" = "1" ]; then
    cat "$FAKE_KUBE_FIXTURES/control-plane-configmap.json"
  fi
  exit 0
fi
if [ "${1:-}" = "configmaps" ] && [ "${2:-}" = "-l" ] && [ "${3:-}" = "agentarch/factory=pointer" ]; then
  cat "$FAKE_KUBE_FIXTURES/pointers.json"
  exit 0
fi
if [ "${1:-}" = "configmap" ] && [ -n "${2:-}" ]; then
  if [ -f "$FAKE_KUBE_FIXTURES/snapshot-$2.json" ]; then
    cat "$FAKE_KUBE_FIXTURES/snapshot-$2.json"
    exit 0
  fi
  printf 'configmap %s not found\n' "$2" >&2
  exit 1
fi
printf 'unexpected kubectl invocation: %s\n' "$*" >&2
exit 1
`
	if err := os.WriteFile(kubectl, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake kubectl: %v", err)
	}
	return fixturesDir, binDir
}

func writeJSONFixture(t *testing.T, path string, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func runInboundEdgeHelper(
	t *testing.T,
	binDir, fixturesDir string,
	env []string,
	body string,
) (string, error) {
	t.Helper()
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	helper := inboundEdgeHelperPath(t)
	command := `set -Eeuo pipefail
source "$1"
` + body
	cmd := exec.Command("bash", "-c", command, "inbound-edge-test", helper)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_KUBE_FIXTURES="+fixturesDir,
	)
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestInboundEdgeWorkspaceResolution(t *testing.T) {
	pointers := []fakeWorkspacePointer{
		{Workspace: "agentarch-live", Provider: "github", Project: "1", HasSquad: true},
		{Workspace: "ws-acceptance", Provider: "github", Project: "7", HasSquad: true},
		{Workspace: "ws-leader", Provider: "github", Project: "7", HasSquad: true},
		{Workspace: "ws-blip"},
	}
	fixturesDir, binDir := writeInboundEdgeFixtures(t, pointers, nil)
	resolve := `load_control_plane_configmap
resolve_workspaces
printf '%s|%s|%s|%s\n' "$WORKSPACES_CSV" "$WORKSPACE_COUNT" "$WORKSPACE_SOURCE" "$ROUTE_SUMMARY"`

	t.Run("explicit override skips conflicting pointers", func(t *testing.T) {
		output, err := runInboundEdgeHelper(t, binDir, fixturesDir,
			[]string{"FAKE_CONTROL_PLANE_CONFIGMAP=0", "FACTORY_WORKSPACES=agentarch-live"}, resolve)
		if err != nil {
			t.Fatalf("resolve_workspaces failed: %v\n%s", err, output)
		}
		want := "agentarch-live|1|environment override|agentarch-live -> github project 1"
		if strings.TrimSpace(output) != want {
			t.Fatalf("resolution = %q, want %q", strings.TrimSpace(output), want)
		}
	})

	t.Run("derived pointers fail on duplicate board claim", func(t *testing.T) {
		output, err := runInboundEdgeHelper(t, binDir, fixturesDir,
			[]string{"FAKE_CONTROL_PLANE_CONFIGMAP=0"}, resolve)
		if err == nil {
			t.Fatalf("resolve_workspaces succeeded despite duplicate project 7:\n%s", output)
		}
		for _, fragment := range []string{
			"ws-acceptance and ws-leader both claim github project 7",
			"FACTORY_WORKSPACES=<workspace>",
		} {
			if !strings.Contains(output, fragment) {
				t.Fatalf("error output missing %q:\n%s", fragment, output)
			}
		}
	})

	t.Run("unpublished workspace names available pointers", func(t *testing.T) {
		output, err := runInboundEdgeHelper(t, binDir, fixturesDir,
			[]string{"FAKE_CONTROL_PLANE_CONFIGMAP=0", "FACTORY_WORKSPACES=agentarch-live,ws-missing"}, resolve)
		if err == nil {
			t.Fatalf("resolve_workspaces succeeded for missing workspace:\n%s", output)
		}
		for _, fragment := range []string{
			"ws-missing",
			"available pointer workspaces: agentarch-live, ws-acceptance, ws-blip, ws-leader",
		} {
			if !strings.Contains(output, fragment) {
				t.Fatalf("error output missing %q:\n%s", fragment, output)
			}
		}
	})

	t.Run("unrouted workspace fails instead of starting silently", func(t *testing.T) {
		output, err := runInboundEdgeHelper(t, binDir, fixturesDir,
			[]string{"FAKE_CONTROL_PLANE_CONFIGMAP=0", "FACTORY_WORKSPACES=ws-blip"}, resolve)
		if err == nil {
			t.Fatalf("resolve_workspaces succeeded with no board route:\n%s", output)
		}
		for _, fragment := range []string{
			"selected workspaces ws-blip have no board route",
			"would be silently unrouted",
		} {
			if !strings.Contains(output, fragment) {
				t.Fatalf("error output missing %q:\n%s", fragment, output)
			}
		}
	})

	t.Run("empty explicit override fails", func(t *testing.T) {
		output, err := runInboundEdgeHelper(t, binDir, fixturesDir,
			[]string{"FAKE_CONTROL_PLANE_CONFIGMAP=0", "FACTORY_WORKSPACES="}, resolve)
		if err == nil {
			t.Fatalf("resolve_workspaces succeeded for empty override:\n%s", output)
		}
		if !strings.Contains(output, "FACTORY_WORKSPACES is empty") {
			t.Fatalf("error output missing empty-list explanation:\n%s", output)
		}
	})

	t.Run("ConfigMap selection is used when env is unset", func(t *testing.T) {
		cmFixtures, cmBin := writeInboundEdgeFixtures(t, pointers, map[string]string{
			"FACTORY_WORKSPACES": "agentarch-live",
		})
		output, err := runInboundEdgeHelper(t, cmBin, cmFixtures,
			[]string{"FAKE_CONTROL_PLANE_CONFIGMAP=1"}, resolve)
		if err != nil {
			t.Fatalf("resolve_workspaces failed: %v\n%s", err, output)
		}
		want := "agentarch-live|1|ConfigMap control-plane/agentarch-control-plane|agentarch-live -> github project 1"
		if strings.TrimSpace(output) != want {
			t.Fatalf("resolution = %q, want %q", strings.TrimSpace(output), want)
		}
	})
}

func TestInboundEdgePlatformSettingPrecedence(t *testing.T) {
	pointers := []fakeWorkspacePointer{
		{Workspace: "agentarch-live", Provider: "github", Project: "1", HasSquad: true},
	}
	controlPlaneData := map[string]string{
		"GIT_REPOSITORIES":           "agentarch-live=agentarchdev/from-configmap",
		"LESSON_MODEL":               "configmap-model",
		"LESSON_GATEWAY_URL":         "http://configmap-gateway/v1",
		"ALLOWED_IMAGE_REGISTRIES":   "configmap.registry",
		"MCP_ALLOWED_HOSTS":          "configmap.host",
		"POLICY_MAX_TIMEOUT_SECONDS": "7200",
		"POLICY_MAX_BUDGET_USD":      "25",
	}
	fixturesDir, binDir := writeInboundEdgeFixtures(t, pointers, controlPlaneData)
	printSettings := `load_control_plane_configmap
printf '%s|%s|%s|%s|%s|%s|%s\n' \
  "$(resolve_platform_setting "$GIT_REPOSITORIES_FROM_ENV" "$GIT_REPOSITORIES_ENV_VALUE" GIT_REPOSITORIES "")" \
  "$(resolve_platform_setting "$LESSON_MODEL_FROM_ENV" "$LESSON_MODEL_ENV_VALUE" LESSON_MODEL deepseek-flash)" \
  "$(resolve_platform_setting "$LESSON_GATEWAY_URL_FROM_ENV" "$LESSON_GATEWAY_URL_ENV_VALUE" LESSON_GATEWAY_URL "")" \
  "$(resolve_platform_setting "$ALLOWED_IMAGE_REGISTRIES_FROM_ENV" "$ALLOWED_IMAGE_REGISTRIES_ENV_VALUE" ALLOWED_IMAGE_REGISTRIES "")" \
  "$(resolve_platform_setting "$MCP_ALLOWED_HOSTS_FROM_ENV" "$MCP_ALLOWED_HOSTS_ENV_VALUE" MCP_ALLOWED_HOSTS "")" \
  "$(resolve_platform_setting "$POLICY_MAX_TIMEOUT_SECONDS_FROM_ENV" "$POLICY_MAX_TIMEOUT_SECONDS_ENV_VALUE" POLICY_MAX_TIMEOUT_SECONDS 86400)" \
  "$(resolve_platform_setting "$POLICY_MAX_BUDGET_USD_FROM_ENV" "$POLICY_MAX_BUDGET_USD_ENV_VALUE" POLICY_MAX_BUDGET_USD 50)"`

	t.Run("ConfigMap values with environment overrides", func(t *testing.T) {
		output, err := runInboundEdgeHelper(t, binDir, fixturesDir,
			[]string{
				"FAKE_CONTROL_PLANE_CONFIGMAP=1",
				"LESSON_MODEL=env-model",
				"MCP_ALLOWED_HOSTS=",
				"POLICY_MAX_BUDGET_USD=12.5",
			}, printSettings)
		if err != nil {
			t.Fatalf("resolve platform settings failed: %v\n%s", err, output)
		}
		want := "agentarch-live=agentarchdev/from-configmap|env-model|http://configmap-gateway/v1|configmap.registry||7200|12.5"
		if strings.TrimSpace(output) != want {
			t.Fatalf("settings = %q, want %q", strings.TrimSpace(output), want)
		}
	})

	t.Run("chart defaults when ConfigMap is absent", func(t *testing.T) {
		output, err := runInboundEdgeHelper(t, binDir, fixturesDir,
			[]string{
				"FAKE_CONTROL_PLANE_CONFIGMAP=0",
				"GIT_REPOSITORIES=agentarch-live=agentarchdev/agentarch",
			}, printSettings)
		if err != nil {
			t.Fatalf("resolve platform settings failed: %v\n%s", err, output)
		}
		want := fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s",
			"agentarch-live=agentarchdev/agentarch", "deepseek-flash", "", "", "", "86400", "50")
		if strings.TrimSpace(output) != want {
			t.Fatalf("settings = %q, want %q", strings.TrimSpace(output), want)
		}
	})
}
