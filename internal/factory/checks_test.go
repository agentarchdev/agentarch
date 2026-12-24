package factory

import (
	"strings"
	"testing"
)

const checksCatalogYAML = `bundles:
  coding:
    kind: coding
    image: ghcr.io/agentarchdev/agentarch/coding-harness@sha256:` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `
    default_model: deepseek-flash
    models:
      - deepseek-flash
    gate_commands:
      - go build ./...
      - make verify
    max_execution_seconds: 2400
    resources:
      requests:
        cpu: 500m
        memory: 1Gi
      limits:
        cpu: "2"
        memory: 4Gi
        ephemeral-storage: 8Gi
  verify:
    kind: verify
    image: ghcr.io/agentarchdev/agentarch/verify-runner@sha256:` + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" + `
    default_model: deepseek-flash
    models:
      - deepseek-flash
    checks:
      - go test ./...
    max_execution_seconds: 1200
    resources:
      requests:
        cpu: 500m
        memory: 1Gi
      limits:
        cpu: "2"
        memory: 4Gi
        ephemeral-storage: 8Gi
models:
  deepseek-flash:
    provider: deepseek
`

func checksFiles(factoryYAML string) map[string]string {
	return map[string]string{
		"catalog.yaml":            checksCatalogYAML,
		"ws/factory.yaml":         "runtime: coding\nmodel: deepseek-flash\n" + factoryYAML,
		"ws/agents/coder.yaml":    "agent: coder\nruntime: coding\ninstructions: code\n",
		"ws/agents/verifier.yaml": "agent: verifier\nruntime: verify\ninstructions: verify\n",
	}
}

func TestWorkspaceChecksInheritCatalogueDefaultsAndPinInSnapshot(t *testing.T) {
	root := writeTree(t, checksFiles(""))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	workspace := tree.Workspaces[0]
	var coder, verifier Agent
	for _, agent := range workspace.Agents {
		switch agent.Name {
		case "coder":
			coder = agent
		case "verifier":
			verifier = agent
		}
	}
	if len(coder.GateCommands) != 2 || coder.GateCommands[0] != "go build ./..." || coder.GateCommands[1] != "make verify" {
		t.Fatalf("coder gate commands = %v, want catalogue default gate_commands", coder.GateCommands)
	}
	if len(coder.Checks) != 1 || coder.Checks[0] != "go test ./..." {
		t.Fatalf("coder acceptance checks = %v, want verify bundle default checks", coder.Checks)
	}
	if len(verifier.Checks) != 1 || verifier.Checks[0] != "go test ./..." {
		t.Fatalf("verifier checks = %v, want verify bundle default checks", verifier.Checks)
	}
	first, err := BuildSnapshot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	pinned := first.Agents["coder"]
	if len(pinned.GateCommands) != 2 || pinned.GateCommands[0] != "go build ./..." {
		t.Fatalf("snapshot gate commands = %v, want pinned default", pinned.GateCommands)
	}
	if len(pinned.Checks) != 1 || pinned.Checks[0] != "go test ./..." {
		t.Fatalf("snapshot coding checks = %v, want pinned acceptance commands", pinned.Checks)
	}
	data, err := first.data()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data[AgentKeyPrefix+"coder"], `"gate_commands":["go build ./...","make verify"]`) {
		t.Fatalf("snapshot data missing gate commands: %s", data[AgentKeyPrefix+"coder"])
	}

	overrideRoot := writeTree(t, checksFiles(`checks:
  coding:
    gate:
      - npm ci
      - npm test
  verify:
    - npm test
`))
	overrideTree, err := Load(overrideRoot, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() with overrides error: %v", err)
	}
	overridden := overrideTree.Workspaces[0]
	for _, agent := range overridden.Agents {
		switch agent.Name {
		case "coder":
			if strings.Join(agent.GateCommands, ",") != "npm ci,npm test" {
				t.Fatalf("coder gate commands = %v, want workspace override", agent.GateCommands)
			}
			if strings.Join(agent.Checks, ",") != "npm test" {
				t.Fatalf("coder acceptance checks = %v, want workspace verify override", agent.Checks)
			}
		case "verifier":
			if strings.Join(agent.Checks, ",") != "npm test" {
				t.Fatalf("verifier checks = %v, want workspace verify override", agent.Checks)
			}
		}
	}
	second, err := BuildSnapshot(overridden)
	if err != nil {
		t.Fatal(err)
	}
	if first.Version == second.Version {
		t.Fatal("workspace checks override did not change the snapshot digest")
	}
	if got := second.Agents["coder"].GateCommands; strings.Join(got, ",") != "npm ci,npm test" {
		t.Fatalf("snapshot gate commands = %v, want workspace override", got)
	}
	if got := second.Agents["verifier"].Checks; strings.Join(got, ",") != "npm test" {
		t.Fatalf("snapshot verifier checks = %v, want workspace override", got)
	}
}

func TestCodingAgentRequiresAGateDefaultOrWorkspaceOverride(t *testing.T) {
	files := checksFiles("")
	files["catalog.yaml"] = strings.Replace(checksCatalogYAML,
		"    gate_commands:\n      - go build ./...\n      - make verify\n", "", 1)
	root := writeTree(t, files)
	_, err := Load(root, LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "checks.coding.gate") {
		t.Fatalf("Load() error = %v, want missing gate default named", err)
	}

	// A workspace override supplies the missing catalogue default.
	files["ws/factory.yaml"] = "runtime: coding\nmodel: deepseek-flash\nchecks:\n  coding:\n    gate:\n      - make test\n"
	root = writeTree(t, files)
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() with workspace gate error: %v", err)
	}
	for _, agent := range tree.Workspaces[0].Agents {
		if agent.Name == "coder" && (len(agent.GateCommands) != 1 || agent.GateCommands[0] != "make test") {
			t.Fatalf("coder gate commands = %v, want workspace override", agent.GateCommands)
		}
	}
}

func TestWorkspaceChecksRejectInvalidListsAndUnknownKeys(t *testing.T) {
	tooMany := strings.Repeat("      - true\n", MaxChecks+1)
	cases := []struct {
		name  string
		extra string
		field string
	}{
		{
			name:  "empty coding gate",
			extra: "checks:\n  coding:\n    gate: []\n",
			field: "checks.coding.gate",
		},
		{
			name:  "blank coding gate command",
			extra: "checks:\n  coding:\n    gate:\n      - \"   \"\n",
			field: "checks.coding.gate[0]",
		},
		{
			name:  "oversized coding gate command",
			extra: "checks:\n  coding:\n    gate:\n      - " + strings.Repeat("x", MaxCheckLength+1) + "\n",
			field: "checks.coding.gate[0]",
		},
		{
			name:  "too many coding gate commands",
			extra: "checks:\n  coding:\n    gate:\n" + tooMany,
			field: "checks.coding.gate",
		},
		{
			name:  "empty verify override",
			extra: "checks:\n  verify: []\n",
			field: "checks.verify",
		},
		{
			name:  "blank verify command",
			extra: "checks:\n  verify:\n    - \"  \"\n",
			field: "checks.verify[0]",
		},
		{
			name:  "coding block without gate",
			extra: "checks:\n  coding: {}\n",
			field: "checks.coding.gate",
		},
		{
			name:  "unknown checks key",
			extra: "checks:\n  gates:\n    - true\n",
			field: "checks.gates",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := writeTree(t, checksFiles(tc.extra))
			_, err := Load(root, LoadOptions{})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("Load() error = %v, want field %q", err, tc.field)
			}
		})
	}
}

func TestWorkspaceRequiredChecksPinInSnapshot(t *testing.T) {
	baseRoot := writeTree(t, checksFiles(""))
	baseTree, err := Load(baseRoot, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() base error: %v", err)
	}
	baseSnapshot, err := BuildSnapshot(baseTree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := baseSnapshot.Settings.RequiredChecks(); len(got) != 0 {
		t.Fatalf("base required checks = %v, want none", got)
	}

	root := writeTree(t, checksFiles(`checks:
  required_checks:
    - unit
    - "Go / test"
`))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Settings.RequiredChecks(); strings.Join(got, ",") != "unit,Go / test" {
		t.Fatalf("snapshot required checks = %v, want unit and Go / test", got)
	}
	if snapshot.Version == baseSnapshot.Version {
		t.Fatal("required_checks did not change the snapshot digest")
	}
	data, err := snapshot.data()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data[DataFactory], `"required_checks":["unit","Go / test"]`) {
		t.Fatalf("snapshot data missing required_checks: %s", data[DataFactory])
	}
}

func TestWorkspaceRequiredChecksRejectInvalidNames(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		field string
	}{
		{name: "blank", extra: "checks:\n  required_checks:\n    - \"   \"\n", field: "checks.required_checks[0]"},
		{name: "leading whitespace", extra: "checks:\n  required_checks:\n    - \" unit\"\n", field: "checks.required_checks[0]"},
		{name: "duplicate case-insensitive", extra: "checks:\n  required_checks:\n    - unit\n    - Unit\n", field: "checks.required_checks[1]"},
		{name: "oversized", extra: "checks:\n  required_checks:\n    - " + strings.Repeat("x", MaxRequiredCheckNameLength+1) + "\n", field: "checks.required_checks[0]"},
		{name: "control character", extra: "checks:\n  required_checks:\n    - \"unit\\tcheck\"\n", field: "checks.required_checks[0]"},
		{name: "too many", field: "checks.required_checks"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "too many" {
				var lines strings.Builder
				lines.WriteString("checks:\n  required_checks:\n")
				for i := 0; i <= MaxRequiredChecks; i++ {
					lines.WriteString("    - check-" + strings.Repeat("x", i+1) + "\n")
				}
				tc.extra = lines.String()
			}
			root := writeTree(t, checksFiles(tc.extra))
			_, err := Load(root, LoadOptions{})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("Load() error = %v, want field %q", err, tc.field)
			}
		})
	}
}

func TestCatalogueGateCommandsAreValidatedAndCodingOnly(t *testing.T) {
	bundle := codingBundle()
	bundle.GateCommands = []string{"go build ./...", "make verify"}
	if errs := validateCatalog("catalog.yaml", codingCatalog(bundle)); len(errs) != 0 {
		t.Fatalf("valid coding gate_commands rejected: %v", errs)
	}
	blank := bundle
	blank.GateCommands = []string{"   "}
	if errs := validateCatalog("catalog.yaml", codingCatalog(blank)); !mentions(errs, "bundles.coding.gate_commands[0]") {
		t.Fatalf("blank gate command errors = %v, want field named", errs)
	}
	tooLong := bundle
	tooLong.GateCommands = []string{strings.Repeat("x", MaxCheckLength+1)}
	if errs := validateCatalog("catalog.yaml", codingCatalog(tooLong)); !mentions(errs, "bundles.coding.gate_commands[0]") {
		t.Fatalf("oversized gate command errors = %v, want field named", errs)
	}
	shell := Bundle{
		Image:        "busybox@sha256:" + strings.Repeat("b", 64),
		DefaultModel: "deepseek-flash",
		Models:       []string{"deepseek-flash"},
		GateCommands: []string{"make verify"},
	}
	if errs := validateCatalog("catalog.yaml", codingCatalog(shell)); !mentions(errs, "bundles.coding.gate_commands") {
		t.Fatalf("shell gate_commands errors = %v, want rejection", errs)
	}
	verify := verifyBundle()
	verify.GateCommands = []string{"make verify"}
	if errs := validateCatalog("catalog.yaml", verifyCatalog(verify)); !mentions(errs, "bundles.verify.gate_commands") {
		t.Fatalf("verify gate_commands errors = %v, want rejection", errs)
	}
}

func TestGateFixAttemptsDefaultBoundsAndSnapshot(t *testing.T) {
	root := writeTree(t, checksFiles(""))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	var coder Agent
	for _, agent := range tree.Workspaces[0].Agents {
		if agent.Name == "coder" {
			coder = agent
		}
	}
	if coder.GateFixAttempts != 0 {
		t.Fatalf("default GateFixAttempts = %d, want 0", coder.GateFixAttempts)
	}
	baseSnap, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if baseSnap.Agents["coder"].GateFixAttempts != 0 {
		t.Fatalf("default snapshot GateFixAttempts = %d, want 0", baseSnap.Agents["coder"].GateFixAttempts)
	}

	overrideRoot := writeTree(t, checksFiles(`checks:
  coding:
    gate:
      - make verify
    gate_fix_attempts: 3
`))
	overrideTree, err := Load(overrideRoot, LoadOptions{})
	if err != nil {
		t.Fatalf("Load override: %v", err)
	}
	snap, err := BuildSnapshot(overrideTree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if snap.Agents["coder"].GateFixAttempts != 3 {
		t.Fatalf("snapshot GateFixAttempts = %d, want 3", snap.Agents["coder"].GateFixAttempts)
	}
	if snap.Version == baseSnap.Version {
		t.Fatal("gate_fix_attempts override did not change the snapshot digest")
	}

	for _, tc := range []struct {
		value string
		field string
	}{
		{"-1", "checks.coding.gate_fix_attempts"},
		{"6", "checks.coding.gate_fix_attempts"},
	} {
		root := writeTree(t, checksFiles("checks:\n  coding:\n    gate:\n      - make verify\n    gate_fix_attempts: "+tc.value+"\n"))
		_, err := Load(root, LoadOptions{})
		if err == nil || !strings.Contains(err.Error(), tc.field) {
			t.Fatalf("Load gate_fix_attempts=%s error = %v, want %s finding", tc.value, err, tc.field)
		}
	}
}
