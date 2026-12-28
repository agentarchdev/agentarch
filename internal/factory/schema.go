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

import (
	"strings"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// MaxInstructionsBytes bounds one agent's instructions. The snapshot carries
// them to the pod as an environment variable, and an environment entry shares
// the ConfigMap's 1 MiB limit; 64 KiB leaves room for the rest of the pod and
// for Kubernetes' own encoding overhead.
const MaxInstructionsBytes = 64 * 1024

// Command lists (coding gate, verify checks, and workspace overrides) are
// trusted team or platform configuration. The bounds keep a published list
// small enough to carry in snapshot state and a pod environment entry.
const (
	MaxVerifyChecks      = 32
	MaxVerifyCheckLength = 4096
	// MaxChecks and MaxCheckLength are the general names for the same bounds.
	MaxChecks      = MaxVerifyChecks
	MaxCheckLength = MaxVerifyCheckLength
	// MaxRequiredChecks bounds the workspace's declared GitHub check names.
	// A name is one completed check_run name from the repository's CI.
	MaxRequiredChecks          = 32
	MaxRequiredCheckNameLength = 200
	// MaxGateFixAttempts bounds the coding wrapper's in-pod gate-fix retries.
	MaxGateFixAttempts = 5
)

// MaxNameLength keeps workspace and agent names inside Kubernetes object and
// label limits.
const MaxNameLength = 63

// Defaults for a config-repository runtime bundle. A recipe declares tools and
// commands but not pod resources, so the platform supplies the same profile
// and execution caps the shipped coding and verify bundles use.
const (
	DefaultRuntimeCodingMaxExecutionSeconds = 2400
	DefaultRuntimeVerifyMaxExecutionSeconds = 1200
)

// Catalog is the platform-owned half of the source tree: the runtime bundles
// and the model catalogue a team's files may reference.
type Catalog struct {
	Bundles map[string]Bundle `yaml:"bundles"`
	Models  map[string]Model  `yaml:"models"`
}

// Bundle kinds. A shell bundle runs the pod template's command; a coding
// bundle runs the image's ENTRYPOINT and carries the extra bounds a harness
// that edits a checkout needs.
const (
	KindShell  = "shell"
	KindCoding = "coding"
	KindVerify = "verify"
)

// Compute modes. Only ephemeral compute exists in this slice: a run pod is a
// Kubernetes Sandbox, never a persistent worker.
const (
	ComputeModeEphemeral  = "ephemeral"
	ComputeModePersistent = "persistent"
)

// Compute is one workspace's runtime.yaml compute block.
type Compute struct {
	Mode string `yaml:"mode" json:"mode"`
}

// Bundle is one pinned runtime a team may select. The platform owns its image,
// tools, environment, and the model allowance; a team only names it.
type Bundle struct {
	// Kind selects the run shape. An empty kind is KindShell, so every
	// catalogue written before kinds existed keeps its behaviour.
	Kind string `yaml:"kind" json:"kind,omitempty"`
	// Image is the agent container image, pinned by digest. The catalogue is
	// platform-owned, so it is not checked against the team registry
	// allow-list, but a moving tag would make the snapshot's digest lie about
	// what runs.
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
	// MaxExecutionSeconds caps a coding run's execution window below the
	// workspace policy's own maximum. It is platform-owned: a team can lower
	// its timeout but not raise it past this.
	MaxExecutionSeconds int `yaml:"max_execution_seconds" json:"max_execution_seconds,omitempty"`
	// Resources is the container profile a coding bundle needs. The shell
	// template's 100m/64Mi cannot run a build or a harness.
	Resources *Resources `yaml:"resources" json:"resources,omitempty"`
	// Checks are the default commands a verify bundle runs in the read-only
	// checkout. They are platform-owned and required for kind verify; other
	// bundle kinds must not carry them.
	Checks []string `yaml:"checks" json:"checks,omitempty"`
	// GateCommands are a coding bundle's default gate commands. A workspace
	// may override them with checks.coding.gate; a coding agent must resolve
	// to a non-empty list. No other bundle kind may carry them.
	GateCommands []string `yaml:"gate_commands" json:"gate_commands,omitempty"`
}

// Resources is one bundle's container resource profile. Every field is a
// Kubernetes quantity string, validated by the API server rather than here.
type Resources struct {
	Requests ResourceList `yaml:"requests" json:"requests"`
	Limits   ResourceList `yaml:"limits" json:"limits"`
}

// ResourceList is one half of a resource profile.
type ResourceList struct {
	CPU              string `yaml:"cpu" json:"cpu"`
	Memory           string `yaml:"memory" json:"memory"`
	EphemeralStorage string `yaml:"ephemeral-storage" json:"ephemeral_storage,omitempty"`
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

// Settings is one workspace's factory.yaml: the defaults an agent inherits,
// plus the workspace's board mapping and run policy when it declares them.
type Settings struct {
	// Runtime is the bundle an agent uses when it names none.
	Runtime string `yaml:"runtime" json:"runtime,omitempty"`
	// Model is the model an agent uses when it names none.
	Model string `yaml:"model" json:"model,omitempty"`
	// VerifierModel is the separate verifier model default. When set, verify
	// agents use it instead of their agent model; omit to fall back to the
	// agent's own model and the normal workspace/bundle default chain.
	VerifierModel string `yaml:"verifier_model" json:"verifier_model,omitempty"`
	// Board is the workspace's project mapping. The credential stays in the
	// platform-owned Secret agentarch-board-<workspace>; the tree never names a
	// Secret. Nil keeps today's behaviour: a run with an external reference is
	// refused at create.
	Board *BoardSettings `yaml:"board" json:"board,omitempty"`
	// Policy bounds and gates the workspace's runs. Nil keeps today's
	// behaviour; the platform's ceilings still apply.
	Policy *Policy `yaml:"policy" json:"policy,omitempty"`
	// Checks are the workspace's explicit coding gate and verify command
	// overrides. Omitted lists inherit the runtime bundle's catalogue defaults.
	// Nil keeps legacy snapshots and their digests unchanged.
	Checks *WorkspaceChecks `yaml:"checks" json:"checks,omitempty"`
	// Lessons configures optional learning behavior for this workspace.
	Lessons *LessonSettings `yaml:"lessons" json:"lessons,omitempty"`
	// Intake configures optional card creation from issues, signed external
	// signals, and merged reverts.
	Intake *IntakeSettings `yaml:"intake" json:"intake,omitempty"`
}

// IntakeSettings opts a workspace into bounded card intake paths.
type IntakeSettings struct {
	Issues *IssueIntakeSettings  `yaml:"issues" json:"issues,omitempty"`
	Signal *SignalIntakeSettings `yaml:"signal" json:"signal,omitempty"`
	Revert *RevertIntakeSettings `yaml:"revert" json:"revert,omitempty"`
}

// IssueIntakeSettings creates cards from opened/labeled GitHub issues that
// carry one of Labels. Stage is the non-human squad column the new card lands
// in.
type IssueIntakeSettings struct {
	Labels []string `yaml:"labels" json:"labels,omitempty"`
	Stage  string   `yaml:"stage" json:"stage,omitempty"`
}

// SignalIntakeSettings creates cards from the signed generic signal endpoint.
type SignalIntakeSettings struct {
	Stage string `yaml:"stage" json:"stage,omitempty"`
}

// RevertIntakeSettings optionally creates a fix card when a merged revert
// pull request reverts a linked run pull request.
type RevertIntakeSettings struct {
	Stage string `yaml:"stage" json:"stage,omitempty"`
}

// LessonSettings toggles optional lesson sources. OnMerge is off by default so
// a merged pull request does not spend a lesson turn unless the team opts in.
type LessonSettings struct {
	OnMerge bool `yaml:"on_merge" json:"on_merge,omitempty"`
}

// LessonsOnMerge reports whether successful merged PRs may propose a lesson.
func (s Settings) LessonsOnMerge() bool {
	return s.Lessons != nil && s.Lessons.OnMerge
}

// WorkspaceChecks is the workspace-level completion contract declared in
// factory.yaml. Coding gate commands and verify acceptance commands are
// separate lists: the implementing agent runs the gate and sees the verify
// commands as acceptance criteria, while the verifier runs the verify list in
// a read-only checkout. RequiredChecks names the GitHub check_runs a linked
// pull request head must complete before the card report calls it ready.
type WorkspaceChecks struct {
	// Coding overrides the coding gate commands.
	Coding *CodingChecks `yaml:"coding" json:"coding,omitempty"`
	// Verify overrides the verify bundle's check commands.
	Verify []string `yaml:"verify" json:"verify,omitempty"`
	// RequiredChecks are GitHub check_run names required on a linked pull
	// request head. Empty keeps the legacy behavior: no readiness line.
	RequiredChecks []string `yaml:"required_checks" json:"required_checks,omitempty"`
}

// Settings.RequiredChecks returns the workspace's declared check names, or nil
// when it declares none.
func (s Settings) RequiredChecks() []string {
	if s.Checks == nil || len(s.Checks.RequiredChecks) == 0 {
		return nil
	}
	names := make([]string, 0, len(s.Checks.RequiredChecks))
	for _, raw := range s.Checks.RequiredChecks {
		if name := strings.TrimSpace(raw); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// CodingChecks holds the coding run's gate command override.
type CodingChecks struct {
	// Gate is the ordered command list run with sh -c in the checkout after
	// the harness exits. Explicitly present lists must be non-empty.
	Gate []string `yaml:"gate" json:"gate,omitempty"`
	// GateFixAttempts is how many bounded in-pod fix attempts the coding
	// wrapper may run after a failing gate. Zero (default) runs the gate once.
	GateFixAttempts int `yaml:"gate_fix_attempts" json:"gate_fix_attempts,omitempty"`
}

// BoardSettings is the project and column mapping a workspace declares. It is
// one shape: an unknown key is rejected at decode.
type BoardSettings struct {
	Provider      string             `json:"provider"`
	ProjectNumber string             `json:"project_number"`
	SuccessColumn string             `json:"success_column"`
	FailureColumn string             `json:"failure_column"`
	Pull          *BoardPullSettings `yaml:"pull" json:"pull,omitempty"`
}

// BoardPullSettings opts a workspace into the optional backlog puller. Columns
// must name non-human squad stages; the puller never synthesizes approvals.
type BoardPullSettings struct {
	Columns []string `yaml:"columns" json:"columns,omitempty"`
}

// agentFile is the strict on-disk shape of one agent definition. It is
// unexported so callers cannot construct one that skipped validation.
type agentFile struct {
	Agent   string `yaml:"agent"`
	Runtime string `yaml:"runtime"`
	// Kind selects the runner role for a config-repository runtime bundle,
	// whose single pinned image serves both coding and verification. It must
	// be "coding" or "verify" for such a bundle and is rejected on a catalogue
	// bundle whose kind is already fixed.
	Kind         string   `yaml:"kind"`
	Model        string   `yaml:"model"`
	Skills       []string `yaml:"skills"`
	Instructions string   `yaml:"instructions"`
}

// Agent is a validated, resolved agent. Defaults are already applied and the
// bundle is already looked up, so readers do not re-resolve anything.
type Agent struct {
	Name    string
	Runtime string
	Image   string
	// TeamImage is true when runtime.yaml pinned Image for the bundle. The run
	// then uses the image's own entrypoint instead of the catalogue runner.
	TeamImage bool
	Model     string
	Skills    []string
	// Instructions is the trusted workspace prompt.
	Instructions string
	// Kind is the bundle's kind, resolved to KindShell when it declared none.
	Kind string
	// MaxExecutionSeconds is the coding bundle's platform-owned execution cap.
	MaxExecutionSeconds int
	// Resources is the coding bundle's container profile.
	Resources *Resources
	// GateCommands is the effective coding gate list (workspace override or
	// bundle default). Empty for non-coding agents.
	GateCommands []string
	// GateFixAttempts is the bounded in-pod gate-fix retry count for a coding
	// agent. Zero runs the gate once.
	GateFixAttempts int
	// Checks is the effective verify command list: the verify agent's checks,
	// or for a coding agent the acceptance (verify) commands rendered into its
	// prompt. Empty for shell agents and a coding workspace without verify
	// commands.
	Checks []string
	// Bundle is the runtime bundle the agent references.
	Bundle Bundle
}

// Coding reports whether the resolved agent runs a coding harness.
func (a Agent) Coding() bool { return a.Kind == KindCoding }

// Verify reports whether the resolved agent runs the read-only verifier.
func (a Agent) Verify() bool { return a.Kind == KindVerify }

// Workspace is one validated workspace folder.
type Workspace struct {
	Name     string
	Settings Settings
	Agents   []Agent
	// RuntimeImages maps a bundle to the image the team pinned for it in
	// runtime.yaml. A bundle without an entry uses the catalogue's image.
	RuntimeImages map[string]string
	// RuntimeBundles are the config-repository runtime bundles this workspace
	// references (by settings or an agent), resolved from valid recipes and
	// matching pins. They are recorded in the snapshot.
	RuntimeBundles map[string]RuntimeBundle
	// MCPServers are the workspace's declared MCP endpoints from mcp.yaml.
	MCPServers map[string]MCPServer
	// Skills are the workspace's skill directories, keyed by skill name.
	Skills map[string]Skill
	// Squad is the workspace's stage and roster policy from squad.yaml. Nil
	// keeps today's behavior: no column action, so no card starts work.
	Squad *Squad
	// Lessons are the workspace's validated lessons from lessons/<id>.yaml,
	// sorted by id. Nil keeps today's behavior and the snapshot digest.
	Lessons []lesson.Lesson
	// Members is the workspace's optional people directory from members.yaml.
	// Nil keeps today's behavior and the snapshot digest.
	Members *MemberDirectory
	// Compute is the workspace's optional runtime.yaml compute block. Nil
	// means the effective mode is ephemeral and keeps the old digest.
	Compute *Compute
	// Workflows are the workspace's validated specialist workflow definitions
	// from workflows/<name>.yaml. Nil keeps the old digest.
	Workflows map[string]Workflow
}

// Tree is a fully validated source tree.
type Tree struct {
	Catalog Catalog
	// Runtimes are the config-repository runtime bundles and recipe states.
	Runtimes   RuntimeCatalog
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
