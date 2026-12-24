package factory

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func verifyBundle() Bundle {
	bundle := codingBundle()
	bundle.Kind = KindVerify
	bundle.Image = "ghcr.io/agentarchdev/agentarch/verify-runner@sha256:" + strings.Repeat("c", 64)
	bundle.Checks = []string{"make verify", "go test ./..."}
	return bundle
}

func verifyCatalog(bundle Bundle) Catalog {
	return Catalog{
		Bundles: map[string]Bundle{"verify": bundle},
		Models:  map[string]Model{"deepseek-flash": {Provider: "litellm"}},
	}
}

func TestVerifyBundleValidatesLikeHarness(t *testing.T) {
	if errs := validateCatalog("catalog.yaml", verifyCatalog(verifyBundle())); len(errs) != 0 {
		t.Fatalf("validateCatalog() unexpected errors: %v", errs)
	}
	bundle := verifyBundle()
	bundle.MaxExecutionSeconds = 0
	bundle.Resources = nil
	errs := validateCatalog("catalog.yaml", verifyCatalog(bundle))
	for _, want := range []string{"max_execution_seconds", ".resources"} {
		if !mentions(errs, want) {
			t.Fatalf("errors = %v, want %q", errs, want)
		}
	}
}

// Verify checks are a validated, required bundle field: missing, blank or
// oversized commands are refused, and other bundle kinds cannot smuggle them.
func TestVerifyBundleRequiresValidChecks(t *testing.T) {
	missing := verifyBundle()
	missing.Checks = nil
	if errs := validateCatalog("catalog.yaml", verifyCatalog(missing)); !mentions(errs, "bundles.verify.checks") {
		t.Fatalf("missing checks errors = %v, want checks required", errs)
	}
	blank := verifyBundle()
	blank.Checks = []string{"go test ./...", "   "}
	if errs := validateCatalog("catalog.yaml", verifyCatalog(blank)); !mentions(errs, "bundles.verify.checks[1]") {
		t.Fatalf("blank check errors = %v, want the empty entry named", errs)
	}
	tooLong := verifyBundle()
	tooLong.Checks = []string{strings.Repeat("x", MaxVerifyCheckLength+1)}
	if errs := validateCatalog("catalog.yaml", verifyCatalog(tooLong)); !mentions(errs, "bundles.verify.checks[0]") {
		t.Fatalf("oversized check errors = %v, want the length bound named", errs)
	}
	tooMany := verifyBundle()
	tooMany.Checks = make([]string, MaxVerifyChecks+1)
	for i := range tooMany.Checks {
		tooMany.Checks[i] = "true"
	}
	if errs := validateCatalog("catalog.yaml", verifyCatalog(tooMany)); !mentions(errs, "bundles.verify.checks") {
		t.Fatalf("too many checks errors = %v, want the count bound named", errs)
	}
	coding := codingBundle()
	coding.Checks = []string{"go test ./..."}
	if errs := validateCatalog("catalog.yaml", codingCatalog(coding)); !mentions(errs, "bundles.coding.checks") {
		t.Fatalf("coding bundle checks errors = %v, want rejection", errs)
	}
}

// The check list travels through a snapshot and changes its digest when it
// changes, because it is platform configuration a verify run executes.
func TestVerifyChecksTravelAndMoveSnapshotDigest(t *testing.T) {
	workspace := Workspace{Name: "ws", Agents: []Agent{{
		Name: "verifier", Runtime: "verify", Kind: KindVerify, Model: "m",
		Bundle: Bundle{Checks: []string{"make verify"}},
	}}}
	first, err := BuildSnapshot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if got := first.Agents["verifier"].Checks; len(got) != 1 || got[0] != "make verify" {
		t.Fatalf("snapshot checks = %v, want the bundle checks", got)
	}
	changed := workspace
	changed.Agents = []Agent{{
		Name: "verifier", Runtime: "verify", Kind: KindVerify, Model: "m",
		Bundle: Bundle{Checks: []string{"make test"}},
	}}
	second, _ := BuildSnapshot(changed)
	if first.Version == second.Version {
		t.Fatal("changing verify checks did not change the snapshot digest")
	}
}

func TestVerifyTeamImageMayRepeatButNotDivergeFromCatalogueDigest(t *testing.T) {
	bundle := verifyBundle()
	equal := Bundle{Kind: KindVerify, Image: "ghcr.io/agentarchdev/agentarch/verify-runner@sha256:" + strings.Repeat("c", 64), DefaultModel: "deepseek-flash", Models: []string{"deepseek-flash"}}
	catalog := verifyCatalog(bundle)
	allowed := []string{"ghcr.io"}
	if errs := validateRuntimeImages("runtime.yaml", map[string]string{"verify": equal.Image}, catalog, RuntimeCatalog{}, allowed); len(errs) != 0 {
		t.Fatalf("equal team digest rejected: %v", errs)
	}
	other := "ghcr.io/agentarchdev/agentarch/verify-runner@sha256:" + strings.Repeat("d", 64)
	errs := validateRuntimeImages("runtime.yaml", map[string]string{"verify": other}, catalog, RuntimeCatalog{}, allowed)
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "does not match the catalogue") {
		t.Fatalf("diverging verify digest errors = %v, want rejection", errs)
	}
}

func TestResolveVerifyAgent(t *testing.T) {
	catalog := verifyCatalog(verifyBundle())
	agent, errs := resolveAgent("agents/verifier.yaml", agentFile{Agent: "verifier", Instructions: "verify"},
		Settings{Runtime: "verify", Model: "deepseek-flash"}, catalog, RuntimeCatalog{}, "ws", nil, nil)
	if len(errs) != 0 {
		t.Fatalf("resolveAgent() errors = %v", errs)
	}
	if !agent.Verify() || agent.Coding() {
		t.Fatalf("agent kind = %q, want verify", agent.Kind)
	}
}

const verifyCatalogYAML = `bundles:
  verify:
    kind: verify
    image: ghcr.io/agentarchdev/agentarch/verify-runner@sha256:` + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" + `
    default_model: deepseek-chat
    models:
      - deepseek-chat
    checks:
      - make verify
      - go test ./...
    max_execution_seconds: 2400
    resources:
      requests:
        cpu: 500m
        memory: 1Gi
      limits:
        cpu: "2"
        memory: 4Gi
        ephemeral-storage: 8Gi
  stub-shell:
    image: ` + catalogImage + `
    default_model: deepseek-chat
    models:
      - deepseek-chat
models:
  deepseek-chat:
    provider: deepseek
`

func verifySquadFiles(squad string) map[string]string {
	return map[string]string{
		"catalog.yaml":            verifyCatalogYAML,
		"ws/factory.yaml":         "runtime: stub-shell\nmodel: deepseek-chat\n",
		"ws/agents/coder.yaml":    "agent: coder\nruntime: stub-shell\ninstructions: code\n",
		"ws/agents/verifier.yaml": "agent: verifier\nruntime: verify\nmodel: deepseek-chat\ninstructions: verify\n",
		"ws/squad.yaml":           squad,
	}
}

const validVerifySquad = `leader: coder
members:
  - role: writer
    agent: coder
  - role: verifier
    agent: verifier
stages:
  - column: development
    action: agent
    role: writer
    on_success: verify
    on_failure: blocked
  - column: verify
    action: verify
    role: verifier
    on_success: review
    on_failure: blocked
  - column: blocked
    action: agent
    role: writer
  - column: review
    action: human
    approvers: [alice]
  - column: done
    action: none
`

func TestVerifySquadAndDestinationsValidate(t *testing.T) {
	root := writeTree(t, verifySquadFiles(validVerifySquad))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	squad := tree.Workspaces[0].Squad
	if squad == nil {
		t.Fatal("squad is nil")
	}
	var verifyStage SquadStage
	for _, stage := range squad.Stages {
		if stage.Column == "verify" {
			verifyStage = stage
		}
	}
	if verifyStage.Action != SquadActionVerify || verifyStage.OnSuccess != "review" || verifyStage.OnFailure != "blocked" {
		t.Fatalf("verify stage = %+v", verifyStage)
	}
}

func TestSquadRejectsWrongVerifyAgentBindingAndDestinations(t *testing.T) {
	cases := []struct {
		name  string
		squad string
		field string
		text  string
	}{
		{
			name: "agent stage binds verify agent",
			squad: strings.Replace(validVerifySquad, "column: development\n    action: agent\n    role: writer",
				"column: development\n    action: agent\n    role: verifier", 1),
			field: "stages[0].role", text: "only a verify stage",
		},
		{
			name: "verify stage binds non-verify agent",
			squad: strings.Replace(validVerifySquad, "column: verify\n    action: verify\n    role: verifier",
				"column: verify\n    action: verify\n    role: writer", 1),
			field: "stages[1].role", text: "not a verify bundle",
		},
		{
			name:  "on_success names missing column",
			squad: strings.Replace(validVerifySquad, "on_success: review", "on_success: missing", 1),
			field: "stages[1].on_success", text: "not a configured stage",
		},
		{
			name:  "on_success names self",
			squad: strings.Replace(validVerifySquad, "on_success: review", "on_success: verify", 1),
			field: "stages[1].on_success", text: "own column",
		},
		{
			name:  "on_success into none",
			squad: strings.Replace(validVerifySquad, "on_success: verify", "on_success: done", 1),
			field: "stages[0].on_success", text: "neither starts work nor waits for a person",
		},
		{
			name:  "combined success/failure cycle",
			squad: strings.Replace(validVerifySquad, "on_success: review\n    on_failure: blocked", "on_success: review\n    on_failure: development", 1),
			field: "stages.on_failure", text: "cycle",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := writeTree(t, verifySquadFiles(tc.squad))
			_, err := Load(root, LoadOptions{})
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			var matched *FieldError
			for _, candidate := range flattenErrors(t, err) {
				var fieldErr *FieldError
				if errors.As(candidate, &fieldErr) && fieldErr.Field == tc.field {
					matched = fieldErr
					break
				}
			}
			if matched == nil {
				t.Fatalf("no finding for %q in %v", tc.field, err)
			}
			if !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("error %v does not mention %q", err, tc.text)
			}
		})
	}
}

func TestStageDestinationsAndVerifyIdentityMoveSnapshotDigest(t *testing.T) {
	base := Workspace{Name: "ws", Agents: []Agent{{Name: "verifier", Runtime: "verify", Kind: KindVerify, Model: "m"}}}
	first, err := BuildSnapshot(base)
	if err != nil {
		t.Fatal(err)
	}
	withSuccess := base
	withSuccess.Squad = &Squad{Leader: "verifier", Stages: []SquadStage{{Column: "dev", Action: SquadActionAgent, OnSuccess: "verify"}}}
	second, _ := BuildSnapshot(withSuccess)
	if first.Version == second.Version {
		t.Fatal("on_success did not change the digest")
	}
	snapshot, err := BuildSnapshot(withSuccess)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Agents["verifier"].Verify() {
		t.Fatal("snapshot agent is not marked verify")
	}
}

func TestComputeConfigValidationAndDigest(t *testing.T) {
	load := func(runtime string) (Workspace, error) {
		files := baseFiles()
		if runtime != "" {
			files["ws/runtime.yaml"] = runtime
		}
		root := writeTree(t, files)
		tree, err := Load(root, LoadOptions{})
		if err != nil {
			return Workspace{}, err
		}
		return tree.Workspaces[0], nil
	}
	absent, err := load("")
	if err != nil {
		t.Fatalf("absent compute: %v", err)
	}
	if absent.Compute != nil {
		t.Fatalf("absent compute = %+v, want nil", absent.Compute)
	}
	absentSnapshot, _ := BuildSnapshot(absent)
	if absentSnapshot.ComputeMode() != ComputeModeEphemeral || absentSnapshot.Compute != nil {
		t.Fatalf("absent snapshot compute = %+v mode = %q", absentSnapshot.Compute, absentSnapshot.ComputeMode())
	}
	explicit, err := load("compute:\n  mode: ephemeral\n")
	if err != nil {
		t.Fatalf("valid compute: %v", err)
	}
	if explicit.Compute == nil || explicit.Compute.Mode != ComputeModeEphemeral {
		t.Fatalf("compute = %+v", explicit.Compute)
	}
	explicitSnapshot, _ := BuildSnapshot(explicit)
	if explicitSnapshot.ComputeMode() != ComputeModeEphemeral || explicitSnapshot.Compute == nil {
		t.Fatalf("explicit snapshot compute = %+v", explicitSnapshot.Compute)
	}
	if explicitSnapshot.Version == absentSnapshot.Version {
		t.Fatal("declared compute did not change the digest")
	}
	data, err := explicitSnapshot.data()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data[DataCompute], `"ephemeral"`) {
		t.Fatalf("compute data key = %q", data[DataCompute])
	}

	for _, tc := range []struct {
		name, runtime, field, text string
	}{
		{"persistent", "compute:\n  mode: persistent\n", "compute.mode", "persistent compute is not supported in this slice"},
		{"unknown mode", "compute:\n  mode: local\n", "compute.mode", "only supported mode is \"ephemeral\""},
		{"missing mode", "compute: {}\n", "compute.mode", "is required"},
		{"unknown field", "compute:\n  mode: ephemeral\n  backend: local\n", "compute.backend", "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(tc.runtime)
			if err == nil {
				t.Fatal("Load() succeeded, want error")
			}
			var matched *FieldError
			for _, candidate := range flattenErrors(t, err) {
				var fieldErr *FieldError
				if errors.As(candidate, &fieldErr) && fieldErr.Field == tc.field {
					matched = fieldErr
				}
			}
			if matched == nil {
				t.Fatalf("no field %q in %v", tc.field, err)
			}
			if !strings.HasSuffix(matched.File, "runtime.yaml") {
				t.Fatalf("file = %q, want runtime.yaml", matched.File)
			}
			if !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("error = %v, want %q", err, tc.text)
			}
		})
	}
}

func TestComputeSnapshotRoundTripAndOldSnapshotReadsEphemeral(t *testing.T) {
	files := baseFiles()
	files["ws/runtime.yaml"] = "compute:\n  mode: ephemeral\n"
	root := writeTree(t, files)
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatal(err)
	}
	reader := Reader{Client: client, Namespace: testNamespace}
	current, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatal(err)
	}
	if current.Compute == nil || current.Compute.Mode != ComputeModeEphemeral {
		t.Fatalf("read compute = %+v, want ephemeral", current.Compute)
	}
	// Simulate a snapshot written before compute existed by removing the key.
	object, err := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), current.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(object.Data, DataCompute)
	if _, err := client.CoreV1().ConfigMaps(testNamespace).Update(context.Background(), object, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	old, err := reader.ByVersion(context.Background(), "ws", current.Version)
	if err != nil {
		t.Fatal(err)
	}
	if old.Compute != nil || old.ComputeMode() != ComputeModeEphemeral {
		t.Fatalf("old snapshot compute = %+v mode = %q, want nil/ephemeral", old.Compute, old.ComputeMode())
	}
}

func TestVerifierModelDefaultIsSeparateFromCoderModel(t *testing.T) {
	catalog := `bundles:
  coding:
    kind: coding
    image: ghcr.io/agentarchdev/agentarch/coding-harness@sha256:` + strings.Repeat("c", 64) + `
    default_model: deepseek-chat
    models: [deepseek-chat, deepseek-flash]
    gate_commands: [true]
    max_execution_seconds: 2400
    resources:
      requests: {cpu: 500m, memory: 1Gi}
      limits: {cpu: "2", memory: 4Gi, ephemeral-storage: 8Gi}
  verify:
    kind: verify
    image: ghcr.io/agentarchdev/agentarch/verify-runner@sha256:` + strings.Repeat("d", 64) + `
    default_model: deepseek-chat
    models: [deepseek-chat, deepseek-flash]
    checks: [true]
    max_execution_seconds: 1200
    resources:
      requests: {cpu: 500m, memory: 1Gi}
      limits: {cpu: "2", memory: 4Gi, ephemeral-storage: 8Gi}
models:
  deepseek-chat: {provider: deepseek}
  deepseek-flash: {provider: deepseek}
`
	files := map[string]string{
		"catalog.yaml": catalog,
		"ws/factory.yaml": `runtime: coding
model: deepseek-flash
verifier_model: deepseek-chat
`,
		"ws/agents/coder.yaml":    "agent: coder\nruntime: coding\nmodel: deepseek-flash\ninstructions: code\n",
		"ws/agents/verifier.yaml": "agent: verifier\nruntime: verify\nmodel: deepseek-flash\ninstructions: verify\n",
	}
	root := writeTree(t, files)
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load verifier_model: %v", err)
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if snapshot.Agents["coder"].Model != "deepseek-flash" {
		t.Fatalf("coder model = %q, want deepseek-flash", snapshot.Agents["coder"].Model)
	}
	if snapshot.Agents["verifier"].Model != "deepseek-chat" {
		t.Fatalf("verifier model = %q, want verifier_model deepseek-chat", snapshot.Agents["verifier"].Model)
	}
	// Fallback: removing verifier_model restores the verifier agent's model.
	files["ws/factory.yaml"] = "runtime: coding\nmodel: deepseek-flash\n"
	root = writeTree(t, files)
	tree, err = Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load fallback: %v", err)
	}
	for _, agent := range tree.Workspaces[0].Agents {
		if agent.Name == "verifier" && agent.Model != "deepseek-flash" {
			t.Fatalf("fallback verifier model = %q, want deepseek-flash", agent.Model)
		}
	}
	// Unknown verifier_model is rejected at load naming the field.
	files["ws/factory.yaml"] = "runtime: coding\nverifier_model: nope\n"
	root = writeTree(t, files)
	if _, err := Load(root, LoadOptions{}); err == nil || !strings.Contains(err.Error(), "verifier_model") {
		t.Fatalf("unknown verifier_model error = %v, want field finding", err)
	}
}
