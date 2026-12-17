package factory

import (
	"strings"
	"testing"
)

func codingBundle() Bundle {
	return Bundle{
		Kind:                KindCoding,
		Image:               "ghcr.io/agentarchdev/agentarch/coding-harness@sha256:" + strings.Repeat("a", 64),
		DefaultModel:        "deepseek-flash",
		Models:              []string{"deepseek-flash"},
		MaxExecutionSeconds: 2400,
		Resources: &Resources{
			Requests: ResourceList{CPU: "500m", Memory: "1Gi"},
			Limits:   ResourceList{CPU: "2", Memory: "4Gi", EphemeralStorage: "8Gi"},
		},
	}
}

func codingCatalog(bundle Bundle) Catalog {
	return Catalog{
		Bundles: map[string]Bundle{"coding": bundle},
		Models:  map[string]Model{"deepseek-flash": {Provider: "litellm"}},
	}
}

func TestCodingBundleIsValid(t *testing.T) {
	if errs := validateCatalog("catalog.yaml", codingCatalog(codingBundle())); len(errs) != 0 {
		t.Fatalf("validateCatalog() unexpected errors: %v", errs)
	}
}

func TestCodingBundleRequiresItsBounds(t *testing.T) {
	bundle := codingBundle()
	bundle.MaxExecutionSeconds = 0
	bundle.Resources = nil

	errs := validateCatalog("catalog.yaml", codingCatalog(bundle))
	want := []string{"max_execution_seconds", ".resources"}
	for _, fragment := range want {
		if !mentions(errs, fragment) {
			t.Fatalf("validateCatalog() errors = %v, want one mentioning %q", errs, fragment)
		}
	}
}

func TestCodingBundleRequiresEveryResourceQuantity(t *testing.T) {
	bundle := codingBundle()
	bundle.Resources = &Resources{}

	errs := validateCatalog("catalog.yaml", codingCatalog(bundle))
	for _, field := range []string{
		"resources.requests.cpu",
		"resources.requests.memory",
		"resources.limits.cpu",
		"resources.limits.memory",
		"resources.limits.ephemeral-storage",
	} {
		if !mentions(errs, field) {
			t.Fatalf("validateCatalog() errors = %v, want one mentioning %q", errs, field)
		}
	}
}

func TestShellBundleRejectsCodingOnlyFields(t *testing.T) {
	bundle := Bundle{
		Image:               "ghcr.io/agentarchdev/agentarch/stub-shell@sha256:" + strings.Repeat("b", 64),
		DefaultModel:        "deepseek-flash",
		MaxExecutionSeconds: 1800,
		Resources:           &Resources{},
	}
	errs := validateCatalog("catalog.yaml", codingCatalog(bundle))
	if !mentions(errs, "max_execution_seconds") || !mentions(errs, ".resources") {
		t.Fatalf("validateCatalog() errors = %v, want both coding-only fields rejected", errs)
	}
}

func TestUnknownBundleKindIsRejected(t *testing.T) {
	bundle := codingBundle()
	bundle.Kind = "harness"

	errs := validateCatalog("catalog.yaml", codingCatalog(bundle))
	if !mentions(errs, `unknown kind "harness"`) {
		t.Fatalf("validateCatalog() errors = %v, want the kind rejected", errs)
	}
}

func TestResolveAgentCarriesCodingBounds(t *testing.T) {
	catalog := codingCatalog(codingBundle())
	agent, errs := resolveAgent("agents/coder.yaml", agentFile{Agent: "coder", Instructions: "do the card"},
		Settings{Runtime: "coding", Model: "deepseek-flash"}, catalog, RuntimeCatalog{}, "ws-1", nil, nil)
	if len(errs) != 0 {
		t.Fatalf("resolveAgent() unexpected errors: %v", errs)
	}
	if !agent.Coding() {
		t.Fatalf("resolveAgent() kind = %q, want %q", agent.Kind, KindCoding)
	}
	if agent.MaxExecutionSeconds != 2400 {
		t.Fatalf("resolveAgent() max execution = %d, want 2400", agent.MaxExecutionSeconds)
	}
	if agent.Resources == nil || agent.Resources.Limits.Memory != "4Gi" {
		t.Fatalf("resolveAgent() resources = %+v, want the bundle profile", agent.Resources)
	}
}

func TestSnapshotCarriesCodingBounds(t *testing.T) {
	workspace := Workspace{
		Name: "ws-1",
		Agents: []Agent{{
			Name:                "coder",
			Runtime:             "coding",
			Kind:                KindCoding,
			Model:               "deepseek-flash",
			MaxExecutionSeconds: 2400,
			Resources:           &Resources{Limits: ResourceList{Memory: "4Gi"}},
		}},
	}
	snapshot, err := BuildSnapshot(workspace)
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	agent := snapshot.Agents["coder"]
	if !agent.Coding() || agent.MaxExecutionSeconds != 2400 || agent.Resources == nil {
		t.Fatalf("snapshot agent = %+v, want the coding bounds", agent)
	}
}

// A workspace that never adopted a coding bundle must keep the digest it had
// before kinds existed, or every team sees a spurious new version.
func TestShellKindDoesNotChangeTheDigest(t *testing.T) {
	base := Workspace{Name: "ws-1", Agents: []Agent{{Name: "coder", Runtime: "stub-shell", Model: "deepseek-flash"}}}
	withKind := base
	withKind.Agents = []Agent{{Name: "coder", Runtime: "stub-shell", Model: "deepseek-flash", Kind: KindShell}}

	before, err := BuildSnapshot(base)
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	after, err := BuildSnapshot(withKind)
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if before.Version != after.Version {
		t.Fatalf("shell kind changed the digest: %s != %s", before.Version, after.Version)
	}
}

func mentions(errs []error, fragment string) bool {
	for _, err := range errs {
		if strings.Contains(err.Error(), fragment) {
			return true
		}
	}
	return false
}
