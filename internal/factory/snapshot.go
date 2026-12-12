package factory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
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
	Env          []EnvVar `json:"env,omitempty"`
}

// Snapshot is one immutable configuration version of one workspace.
//
// Version is the digest of the resolved tree, so two commits that differ only
// in comments are one version. Name is the ConfigMap that holds it.
//
// Provenance is recorded as ConfigMap annotations and is deliberately not part
// of the digest: the same content from another commit stays the same version.
type Snapshot struct {
	Workspace  string
	Name       string
	Version    string
	Settings   Settings
	Agents     map[string]SnapshotAgent
	Provenance Provenance
}

// Agent returns one resolved agent by name.
func (s Snapshot) Agent(name string) (SnapshotAgent, bool) {
	agent, ok := s.Agents[name]
	return agent, ok
}

// payload is the canonical form the digest covers. Agents are sorted, so file
// order and map iteration cannot change a version.
type snapshotPayload struct {
	Workspace string          `json:"workspace"`
	Settings  Settings        `json:"settings"`
	Agents    []SnapshotAgent `json:"agents"`
}

// BuildSnapshot resolves one workspace into a deterministic, versioned
// snapshot.
func BuildSnapshot(workspace Workspace) (Snapshot, error) {
	agents := make([]SnapshotAgent, 0, len(workspace.Agents))
	for _, agent := range workspace.Agents {
		agents = append(agents, SnapshotAgent{
			Name:         agent.Name,
			Runtime:      agent.Runtime,
			Model:        agent.Model,
			Skills:       agent.Skills,
			Instructions: agent.Instructions,
			Image:        agent.Bundle.Image,
			Env:          agent.Bundle.Env,
		})
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].Name < agents[j].Name })

	encoded, err := json.Marshal(snapshotPayload{
		Workspace: workspace.Name,
		Settings:  workspace.Settings,
		Agents:    agents,
	})
	if err != nil {
		return Snapshot{}, fmt.Errorf("canonicalise workspace %q: %w", workspace.Name, err)
	}
	sum := sha256.Sum256(encoded)
	version := hex.EncodeToString(sum[:])

	snapshot := Snapshot{
		Workspace: workspace.Name,
		Name:      PointerName(workspace.Name) + "-" + version[:12],
		Version:   version,
		Settings:  workspace.Settings,
		Agents:    make(map[string]SnapshotAgent, len(agents)),
	}
	for _, agent := range agents {
		snapshot.Agents[agent.Name] = agent
	}
	return snapshot, nil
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
	return data, nil
}
