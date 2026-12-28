package factory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// SnapshotAgent is a resolved agent as a run reads it. It carries the
// platform-owned bundle values, so the run needs no second lookup.
type SnapshotAgent struct {
	Name         string   `json:"name"`
	Runtime      string   `json:"runtime"`
	Model        string   `json:"model"`
	Skills       []string `json:"skills,omitempty"`
	Instructions string   `json:"instructions"`
	Image        string   `json:"image"`
	// TeamImage marks an image the team pinned in runtime.yaml. The adapter
	// omits the template command for one, so the image's entrypoint runs.
	TeamImage bool `json:"team_image,omitempty"`
	// Kind is the bundle's kind. It is part of the digest: switching a
	// workspace from a shell to a coding bundle is a new configuration
	// version, not the same version with different runtime behavior.
	Kind string `json:"kind,omitempty"`
	// MaxExecutionSeconds and Resources are the coding bundle's platform-owned
	// bounds, copied into the run at create.
	MaxExecutionSeconds int        `json:"max_execution_seconds,omitempty"`
	Resources           *Resources `json:"resources,omitempty"`
	Env                 []EnvVar   `json:"env,omitempty"`
	// Checks are the verify agent's effective check commands, or for a coding
	// agent the acceptance (verify) commands rendered into its prompt. They
	// are part of the digest so changing what a verifier runs, or what an
	// implementer is told is accepted, is a new configuration version.
	Checks []string `json:"checks,omitempty"`
	// GateCommands are a coding agent's effective gate commands (workspace
	// override or catalogue default), injected as AGENTARCH_GATE_COMMANDS.
	// Part of the digest so changing the gate is a new configuration version.
	GateCommands []string `json:"gate_commands,omitempty"`
	// GateFixAttempts is the coding wrapper's bounded gate-fix retry count.
	GateFixAttempts int `json:"gate_fix_attempts,omitempty"`
}

// SnapshotRuntime records one config-repository runtime bundle pinned into a
// snapshot. It carries the activation facts (recipe digest, base digest, image
// digest, platforms) and the operator-facing egress metadata, so a snapshot
// read back says exactly which reviewed recipe and built image it pinned.
type SnapshotRuntime struct {
	Name         string   `json:"name"`
	Image        string   `json:"image"`
	RecipeDigest string   `json:"recipe_digest"`
	Base         string   `json:"base"`
	Platforms    []string `json:"platforms,omitempty"`
	EgressHosts  []string `json:"egress_hosts,omitempty"`
	BuildID      string   `json:"build_id,omitempty"`
}

// Snapshot is one immutable configuration version of one workspace.
//
// Version is the digest of the resolved tree, so two commits that differ only
// in comments are one version. Name is the ConfigMap that holds it.
//
// Provenance is recorded as ConfigMap annotations and is deliberately not part
// of the digest: the same content from another commit stays the same version.
//
// Skill content lives in its own immutable ConfigMap, named by SkillsConfigMap.
// SkillFiles is the content to publish; it is deliberately not part of the
// snapshot ConfigMap, so a reader cannot confuse the metadata with the files.
type Snapshot struct {
	Workspace string
	Name      string
	Version   string
	Settings  Settings
	// Squad is the workspace's stage and roster policy. Nil keeps today's
	// behavior: no column starts work.
	Squad *Squad
	// Lessons are the workspace's lessons, sorted by id, with each file digest.
	// Nil keeps today's behavior and the snapshot digest.
	Lessons []lesson.Lesson
	// Members is the workspace's optional people directory from members.yaml.
	// Nil keeps today's behavior and the snapshot digest.
	Members *MemberDirectory
	// Compute is the workspace's optional runtime.yaml compute block. Nil is
	// an old snapshot and reads as ephemeral.
	Compute *Compute
	// Workflows are the workspace's validated specialist workflow definitions.
	// Nil keeps the digest of a workspace that declares none.
	Workflows map[string]Workflow
	// Runtimes are the config-repository runtime bundles this workspace
	// references, pinned from valid recipes and matching pins. Nil keeps the
	// digest of a workspace that uses only catalogue bundles.
	Runtimes   map[string]SnapshotRuntime
	Agents     map[string]SnapshotAgent
	Provenance Provenance
	// MCPServers are the workspace's declared MCP endpoints, as mcp.yaml
	// declared them. They carry slot names, never Secret names.
	MCPServers map[string]MCPServer
	// SkillDigests maps each workspace skill to its content digest, so an
	// edit is a new version even though the content lives elsewhere.
	SkillDigests map[string]string
	// SkillsConfigMap names the immutable ConfigMap holding skill content. It
	// is empty when the workspace has no skill content.
	SkillsConfigMap string
	// SkillFiles is the skill content the publisher writes. A snapshot read
	// back from the cluster has none.
	SkillFiles map[string]map[string][]byte
}

// Agent returns one resolved agent by name.
func (s Snapshot) Agent(name string) (SnapshotAgent, bool) {
	agent, ok := s.Agents[name]
	return agent, ok
}

// RoleForAgent returns the single role the snapshot's squad binds to agent.
// It returns empty when there is no squad, no matching member, or more than
// one role names the same agent; callers record role_unresolved rather than
// inventing a role.
func (s Snapshot) RoleForAgent(agent string) string {
	agent = strings.TrimSpace(agent)
	if s.Squad == nil || agent == "" {
		return ""
	}
	roles := make(map[string]struct{})
	for _, member := range s.Squad.Members {
		if strings.TrimSpace(member.Agent) == agent {
			if role := strings.TrimSpace(member.Role); role != "" {
				roles[role] = struct{}{}
			}
		}
	}
	if len(roles) != 1 {
		return ""
	}
	for only := range roles {
		return only
	}
	return ""
}

// Coding reports whether the agent runs a coding harness. A snapshot written
// before kinds existed has an empty kind and is a shell run.
func (a SnapshotAgent) Coding() bool { return a.Kind == KindCoding }

// Verify reports whether the agent runs the read-only verification runner.
func (a SnapshotAgent) Verify() bool { return a.Kind == KindVerify }

// ComputeMode is the effective compute mode: a snapshot without a compute
// block is ephemeral, matching the behavior before the block existed.
func (s Snapshot) ComputeMode() string {
	if s.Compute != nil && strings.TrimSpace(s.Compute.Mode) != "" {
		return strings.TrimSpace(s.Compute.Mode)
	}
	return ComputeModeEphemeral
}

// payload is the canonical form the digest covers. Agents are sorted, so file
// order and map iteration cannot change a version.
type snapshotPayload struct {
	Workspace string   `json:"workspace"`
	Settings  Settings `json:"settings"`
	// Squad is nil when the workspace declares none, so an untouched tree
	// keeps the digest it had before squads existed.
	Squad  *Squad          `json:"squad,omitempty"`
	Agents []SnapshotAgent `json:"agents"`
	// Skills is nil when a workspace has no skill content, so an untouched
	// tree keeps the digest it had before skill content existed.
	Skills map[string]string `json:"skills,omitempty"`
	// MCPServers is nil for the same reason.
	MCPServers map[string]MCPServer `json:"mcp_servers,omitempty"`
	// Lessons is nil for the same reason. Each lesson's Digest (sha256 of the
	// raw file bytes) is part of this canonical payload, so any byte change to
	// a lesson file, including a comment-only edit, publishes a new immutable
	// snapshot version and a new read-back digest.
	Lessons []lesson.Lesson `json:"lessons,omitempty"`
	// Members is nil when the workspace declares no members.yaml, so an
	// untouched tree keeps the digest it had before the directory existed.
	Members *MemberDirectory `json:"members,omitempty"`
	// Compute is nil unless runtime.yaml declares it, preserving old digests.
	Compute *Compute `json:"compute,omitempty"`
	// Runtimes is nil unless the workspace references a config-repository
	// runtime bundle, preserving old digests.
	Runtimes map[string]SnapshotRuntime `json:"runtimes,omitempty"`
	// Workflows is nil when the workspace declares none, preserving old
	// digests.
	Workflows map[string]Workflow `json:"workflows,omitempty"`
}

// BuildSnapshot resolves one workspace into a deterministic, versioned
// snapshot.
func BuildSnapshot(workspace Workspace) (Snapshot, error) {
	agents := make([]SnapshotAgent, 0, len(workspace.Agents))
	for _, agent := range workspace.Agents {
		// Loaded workspaces always carry resolved lists. Direct snapshot
		// callers that construct an Agent with only a Bundle keep the
		// bundle's defaults for compatibility with older tests and callers.
		checks := agent.Checks
		if checks == nil {
			checks = agent.Bundle.Checks
		}
		gateCommands := agent.GateCommands
		if gateCommands == nil {
			gateCommands = agent.Bundle.GateCommands
		}
		agents = append(agents, SnapshotAgent{
			Name:                agent.Name,
			Runtime:             agent.Runtime,
			Model:               agent.Model,
			Skills:              agent.Skills,
			Instructions:        agent.Instructions,
			Image:               agent.Image,
			TeamImage:           agent.TeamImage,
			Kind:                snapshotKind(agent.Kind),
			MaxExecutionSeconds: agent.MaxExecutionSeconds,
			Resources:           agent.Resources,
			Env:                 agent.Bundle.Env,
			Checks:              append([]string(nil), checks...),
			GateCommands:        append([]string(nil), gateCommands...),
			GateFixAttempts:     agent.GateFixAttempts,
		})
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].Name < agents[j].Name })

	skillDigests := skillDigests(workspace.Skills)
	lessons := snapshotLessons(workspace.Lessons)
	runtimes := snapshotRuntimes(workspace.RuntimeBundles)
	workflows := snapshotWorkflows(workspace.Workflows)
	encoded, err := json.Marshal(snapshotPayload{
		Workspace:  workspace.Name,
		Settings:   workspace.Settings,
		Squad:      workspace.Squad,
		Agents:     agents,
		Skills:     skillDigests,
		MCPServers: workspace.MCPServers,
		Lessons:    lessons,
		Members:    workspace.Members,
		Compute:    workspace.Compute,
		Runtimes:   runtimes,
		Workflows:  workflows,
	})
	if err != nil {
		return Snapshot{}, fmt.Errorf("canonicalise workspace %q: %w", workspace.Name, err)
	}
	sum := sha256.Sum256(encoded)
	version := hex.EncodeToString(sum[:])

	snapshot := Snapshot{
		Workspace:  workspace.Name,
		Name:       PointerName(workspace.Name) + "-" + version[:12],
		Version:    version,
		Settings:   workspace.Settings,
		Squad:      workspace.Squad,
		Lessons:    lessons,
		Members:    workspace.Members,
		Compute:    workspace.Compute,
		Workflows:  workflows,
		Runtimes:   runtimes,
		Agents:     make(map[string]SnapshotAgent, len(agents)),
		MCPServers: workspace.MCPServers,
	}
	for _, agent := range agents {
		snapshot.Agents[agent.Name] = agent
	}
	if len(skillDigests) > 0 {
		snapshot.SkillDigests = skillDigests
		snapshot.SkillsConfigMap = SkillsConfigMapName(workspace.Name, version)
		snapshot.SkillFiles = make(map[string]map[string][]byte, len(workspace.Skills))
		for name, skill := range workspace.Skills {
			snapshot.SkillFiles[name] = skill.Files
		}
	}
	return snapshot, nil
}

// snapshotRuntimes returns nil when no config-repository runtime bundle is
// referenced, so an untouched tree keeps its digest.
func snapshotRuntimes(bundles map[string]RuntimeBundle) map[string]SnapshotRuntime {
	if len(bundles) == 0 {
		return nil
	}
	result := make(map[string]SnapshotRuntime, len(bundles))
	for name, bundle := range bundles {
		result[name] = SnapshotRuntime{
			Name:         name,
			Image:        bundle.Image,
			RecipeDigest: bundle.RecipeDigest,
			Base:         bundle.Base,
			Platforms:    append([]string(nil), bundle.Platforms...),
			EgressHosts:  append([]string(nil), bundle.EgressHosts...),
			BuildID:      bundle.BuildID,
		}
	}
	return result
}

// snapshotKind omits the shell kind so a workspace that never adopted a
// coding bundle keeps the digest it had before kinds existed.
func snapshotKind(kind string) string {
	if kind == KindShell {
		return ""
	}
	return kind
}

// snapshotLessons returns a sorted copy of the workspace's lessons, or nil
// when there are none so the payload's omitempty keeps the old digest.
func snapshotLessons(lessons []lesson.Lesson) []lesson.Lesson {
	if len(lessons) == 0 {
		return nil
	}
	copied := append([]lesson.Lesson(nil), lessons...)
	sort.Slice(copied, func(i, j int) bool { return copied[i].ID < copied[j].ID })
	return copied
}

// data renders the ConfigMap entries for reading back at create time. Each
// agent is its own key so a reader can resolve one without parsing the rest.
func (s Snapshot) data() (map[string]string, error) {
	settings, err := json.Marshal(s.Settings)
	if err != nil {
		return nil, fmt.Errorf("encode workspace %q settings: %w", s.Workspace, err)
	}
	data := map[string]string{
		DataVersion: s.Version,
		DataFactory: string(settings),
	}
	for name, agent := range s.Agents {
		encoded, err := json.Marshal(agent)
		if err != nil {
			return nil, fmt.Errorf("encode agent %q in workspace %q: %w", name, s.Workspace, err)
		}
		data[AgentKeyPrefix+name] = string(encoded)
	}
	if s.Squad != nil {
		squad, err := json.Marshal(s.Squad)
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q squad: %w", s.Workspace, err)
		}
		data[DataSquad] = string(squad)
	}
	if len(s.SkillDigests) > 0 || s.SkillsConfigMap != "" {
		skills, err := json.Marshal(skillData{
			ConfigMap: s.SkillsConfigMap,
			Digests:   s.SkillDigests,
		})
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q skills: %w", s.Workspace, err)
		}
		data[DataSkills] = string(skills)
	}
	if len(s.MCPServers) > 0 {
		servers, err := json.Marshal(s.MCPServers)
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q MCP servers: %w", s.Workspace, err)
		}
		data[DataMCP] = string(servers)
	}
	if len(s.Lessons) > 0 {
		lessons, err := json.Marshal(s.Lessons)
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q lessons: %w", s.Workspace, err)
		}
		data[DataLessons] = string(lessons)
	}
	if s.Members != nil {
		members, err := json.Marshal(s.Members)
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q members: %w", s.Workspace, err)
		}
		data[DataMembers] = string(members)
	}
	if s.Compute != nil {
		compute, err := json.Marshal(s.Compute)
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q compute: %w", s.Workspace, err)
		}
		data[DataCompute] = string(compute)
	}
	if len(s.Runtimes) > 0 {
		runtimes, err := json.Marshal(s.Runtimes)
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q runtimes: %w", s.Workspace, err)
		}
		data[DataRuntimes] = string(runtimes)
	}
	if len(s.Workflows) > 0 {
		workflows, err := json.Marshal(s.Workflows)
		if err != nil {
			return nil, fmt.Errorf("encode workspace %q workflows: %w", s.Workspace, err)
		}
		data[DataWorkflows] = string(workflows)
	}
	return data, nil
}

// skillData is the snapshot key naming the skills ConfigMap and the content
// digests a reader needs without loading the files.
type skillData struct {
	ConfigMap string            `json:"configmap"`
	Digests   map[string]string `json:"digests,omitempty"`
}
