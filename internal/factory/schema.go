// Package factory loads, validates, versions, and stores team-owned agent
// definitions.
//
// A factory source tree is a platform-owned catalogue plus one folder per
// workspace:
//
//	factory/catalog.yaml
//	factory/<workspace>/factory.yaml
//	factory/<workspace>/agents/<agent>.yaml
//
// The loader is the single validator CI and the platform both run. It rejects
// unknown keys, missing fields, unresolved references, and oversized
// instructions with the file and field named, and returns every finding at
// once. A valid tree assembles into a deterministic snapshot whose digest is
// the configuration version a run records.
package factory

// MaxInstructionsBytes bounds one agent's instructions. The snapshot carries
// them to the pod as an environment variable, and an environment entry shares
// the ConfigMap's 1 MiB limit; 64 KiB leaves room for the rest of the pod and
// for Kubernetes' own encoding overhead.
const MaxInstructionsBytes = 64 * 1024

// MaxNameLength keeps workspace and agent names inside Kubernetes object and
// label limits.
const MaxNameLength = 63

// Catalog is the platform-owned half of the source tree: the runtime bundles
// and the model catalogue a team's files may reference.
type Catalog struct {
	Bundles map[string]Bundle `yaml:"bundles"`
	Models  map[string]Model  `yaml:"models"`
}

// Bundle is one pinned runtime a team may select. The platform owns its image,
// tools, environment, and the model allowance; a team only names it.
type Bundle struct {
	// Image is the agent container image, pinned by tag or digest.
	Image string `yaml:"image"`
	// DefaultModel is used when neither the agent nor the workspace settings
	// name a model.
	DefaultModel string `yaml:"default_model"`
	// Models is the subset of the catalogue this bundle is allowed to use.
	Models []string `yaml:"models"`
	// Skills are the skill names an agent using this bundle may select.
	Skills []string `yaml:"skills"`
	// Env entries are injected into the agent container. They are
	// platform-owned: a team never writes one.
	Env []EnvVar `yaml:"env"`
}

// Model is one model the platform allows. The credential and the LiteLLM
// allowance behind it are platform-owned and never named in a team file.
type Model struct {
	Provider string `yaml:"provider"`
}

// EnvVar is one environment entry a bundle contributes. Exactly one of Value
// and SecretKeyRef is set.
type EnvVar struct {
	Name         string        `yaml:"name" json:"name"`
	Value        string        `yaml:"value" json:"value,omitempty"`
	SecretKeyRef *SecretKeyRef `yaml:"secret_key_ref" json:"secret_key_ref,omitempty"`
}

// SecretKeyRef names a Secret key the platform mounts. The value never appears
// in the source tree or in the snapshot.
type SecretKeyRef struct {
	Name string `yaml:"name" json:"name"`
	Key  string `yaml:"key" json:"key"`
}

// Settings is one workspace's factory.yaml: the defaults an agent inherits.
type Settings struct {
	// Runtime is the bundle an agent uses when it names none.
	Runtime string `yaml:"runtime" json:"runtime,omitempty"`
	// Model is the model an agent uses when it names none.
	Model string `yaml:"model" json:"model,omitempty"`
}

// agentFile is the strict on-disk shape of one agent definition. It is
// unexported so callers cannot construct one that skipped validation.
type agentFile struct {
	Agent        string   `yaml:"agent"`
	Runtime      string   `yaml:"runtime"`
	Model        string   `yaml:"model"`
	Skills       []string `yaml:"skills"`
	Instructions string   `yaml:"instructions"`
}

// Agent is a validated, resolved agent. Defaults are already applied and the
// bundle is already looked up, so readers do not re-resolve anything.
type Agent struct {
	Name         string
	Runtime      string
	Model        string
	Skills       []string
	Instructions string
	// Bundle is the runtime bundle the agent references.
	Bundle Bundle
}

// Workspace is one validated workspace folder.
type Workspace struct {
	Name     string
	Settings Settings
	Agents   []Agent
}

// Tree is a fully validated source tree.
type Tree struct {
	Catalog    Catalog
	Workspaces []Workspace
	// Provenance is the checkout the tree was loaded from, when the source is
	// a git checkout. It is empty for a mounted or copied tree, which is
	// valid configuration without history.
	Provenance Provenance
}

// AgentCount returns the number of agents in the tree, for the CLI summary.
func (t Tree) AgentCount() int {
	total := 0
	for _, workspace := range t.Workspaces {
		total += len(workspace.Agents)
	}
	return total
}
