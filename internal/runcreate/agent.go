package runcreate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/mcpconfig"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// resolvedAgent is what a create pinned: the agent definition, the model the
// run will ask for, the workspace policy, the board mapping, the provenance,
// and the version that produced it.
type resolvedAgent struct {
	definition  runs.AgentConfig
	model       string
	modelSource string
	version     string
	board       *factory.BoardSettings
	policy      *factory.Policy
	provenance  factory.Provenance
	// skillsConfigMap is the immutable ConfigMap this run mounts. A later
	// publish writes a different name, so the run keeps what it started with.
	skillsConfigMap string
	// mcpServers are the workspace's declared endpoints. Only the slot names
	// travel; the adapter resolves them to Secrets and renders mcp.json.
	mcpServers map[string]mcpconfig.Server
	// kind, maxExecutionSeconds and resources are the resolved bundle's
	// platform-owned run shape.
	kind                string
	maxExecutionSeconds int
	resources           *runs.Resources
	// compute is the resolved runtime.yaml compute mode, ephemeral when the
	// workspace declares no block.
	compute string
	// verify marks a read-only verification run.
	verify bool
	// repository is the platform-owned clone target for a coding run.
	repository string
	// squad is the same snapshot's stage policy. A stage's on_failure is read
	// from it at create, so the failure target is pinned with everything else.
	squad *factory.Squad
	// requiredChecks are the workspace's declared GitHub check names from the
	// pinned snapshot; the handoff evaluates them against the PR head.
	requiredChecks []string
	// lessons and lessonRefs are the selected lessons from the pinned snapshot.
	// The full selections travel to the wrapper; only the refs are public.
	lessons    []lesson.Selected
	lessonRefs []lesson.LessonRef
}

// boardConfig copies the workspace's board mapping into the run's start
// request. Nil when the workspace declares no board.
//
// The failure column is the one the caller pinned when it has one, and the
// stage's own on_failure or the workspace's failure column otherwise. A card
// pins the value it will classify the run's failure against, so a squad
// published between the card's first delivery and this create cannot make the
// run land where the card does not read a failure. A public create pins nothing
// and resolves the stage here, from the snapshot it is being created with.
func (r resolvedAgent) boardConfig(stage, pinned string) *runs.BoardConfig {
	return r.boardConfigPinned(stage, pinned, "")
}

// boardConfigPinned resolves both stage destinations, preferring the values
// the card pinned so card classification and run handoff cannot disagree.
func (r resolvedAgent) boardConfigPinned(stage, pinnedFailure, pinnedSuccess string) *runs.BoardConfig {
	if r.board == nil {
		return nil
	}
	failure := strings.TrimSpace(pinnedFailure)
	if failure == "" {
		failure = r.board.FailureColumn
		if target := r.failureColumn(stage); target != "" {
			failure = target
		}
	}
	success := strings.TrimSpace(pinnedSuccess)
	if success == "" {
		success = r.board.SuccessColumn
		if target := r.successColumn(stage); target != "" {
			success = target
		}
	}
	return &runs.BoardConfig{
		Provider:      r.board.Provider,
		ProjectNumber: r.board.ProjectNumber,
		SuccessColumn: success,
		FailureColumn: failure,
	}
}

// humanColumns lists the squad's human stage columns from the snapshot pinned
// at create. The handoff is given them so that no run, including a public
// create or a child run with no started column, moves a card out of a human
// stage. The list does not depend on approvers: a gate with an empty list
// still waits for a person.
func (r resolvedAgent) humanColumns() []string {
	if r.squad == nil {
		return nil
	}
	var columns []string
	for _, stage := range r.squad.Stages {
		if stage.Action == factory.SquadActionHuman && strings.TrimSpace(stage.Column) != "" {
			columns = append(columns, stage.Column)
		}
	}
	return columns
}

// failureColumn is the stage's own failure column, or empty when the stage is
// unknown or names none.
func (r resolvedAgent) failureColumn(stage string) string {
	if r.squad == nil || strings.TrimSpace(stage) == "" {
		return ""
	}
	for _, spec := range r.squad.Stages {
		if spec.Column == stage {
			return strings.TrimSpace(spec.OnFailure)
		}
	}
	return ""
}

// successColumn is the stage's own success column, or empty when the stage is
// unknown or names none.
func (r resolvedAgent) successColumn(stage string) string {
	if r.squad == nil || strings.TrimSpace(stage) == "" {
		return ""
	}
	for _, spec := range r.squad.Stages {
		if spec.Column == stage {
			return strings.TrimSpace(spec.OnSuccess)
		}
	}
	return ""
}

// rejection marks a create the platform refuses before any work, with a
// message that names what is wrong.
type rejection struct{ problem string }

func (r *rejection) Error() string { return r.problem }

// resolveAgent reads the workspace's current snapshot and copies one agent out
// of it. The read happens once, here: the workflow never consults the snapshot,
// so a later change cannot alter an in-flight run.
func (s *Service) resolveAgent(ctx context.Context, req Request) (resolvedAgent, error) {
	if s.deps.Factory == nil {
		return resolvedAgent{}, errors.New("agent definitions are not configured")
	}
	snapshot, err := s.deps.Factory.Current(ctx, req.WorkspaceID)
	if err != nil {
		return resolvedAgent{}, err
	}
	agent, ok := snapshot.Agent(req.Agent)
	if !ok {
		return resolvedAgent{}, &rejection{problem: fmt.Sprintf(
			"agent %q is not defined in factory snapshot %s (version %s)",
			req.Agent, snapshot.Name, snapshot.Version,
		)}
	}

	resolved := resolvedAgent{
		definition: runs.AgentConfig{
			Name:                agent.Name,
			Runtime:             agent.Runtime,
			Image:               agent.Image,
			Model:               agent.Model,
			Compute:             snapshot.ComputeMode(),
			Skills:              agent.Skills,
			Instructions:        agent.Instructions,
			TeamImage:           agent.TeamImage,
			Env:                 envFromFactory(agent.Env),
			Kind:                agent.Kind,
			MaxExecutionSeconds: agent.MaxExecutionSeconds,
			Resources:           resourcesFromFactory(agent.Resources),
			Checks:              append([]string(nil), agent.Checks...),
			GateCommands:        append([]string(nil), agent.GateCommands...),
			GateFixAttempts:     agent.GateFixAttempts,
		},
		model:               agent.Model,
		modelSource:         "agent",
		version:             snapshot.Version,
		board:               snapshot.Settings.Board,
		squad:               snapshot.Squad,
		policy:              snapshot.Settings.Policy,
		requiredChecks:      snapshot.Settings.RequiredChecks(),
		provenance:          snapshot.Provenance,
		skillsConfigMap:     snapshot.SkillsConfigMap,
		mcpServers:          snapshot.MCPServers,
		kind:                agent.Kind,
		maxExecutionSeconds: agent.MaxExecutionSeconds,
		resources:           resourcesFromFactory(agent.Resources),
		compute:             snapshot.ComputeMode(),
		verify:              agent.Verify(),
	}
	if agent.Coding() || agent.Verify() {
		// The repository allowlist is platform configuration. A repository
		// workspace with no entry is refused before a key is minted: a run
		// that cannot clone has nothing to do.
		repository, err := s.resolveRepository(req, agent.Kind)
		if err != nil {
			return resolvedAgent{}, err
		}
		resolved.repository = repository
		if agent.Coding() {
			resolved.lessons, resolved.lessonRefs = s.selectLessons(snapshot, req)
			resolved.definition.Lessons = append([]lesson.Selected(nil), resolved.lessons...)
		}
	}
	if agent.Verify() {
		advisorySpecialist := strings.HasPrefix(strings.TrimSpace(req.Stage), "specialist/")
		switch {
		case strings.TrimSpace(req.TargetRunID) == "" && !advisorySpecialist:
			return resolvedAgent{}, &rejection{problem: "a verify run requires a target run id"}
		case strings.TrimSpace(req.TargetCommit) == "":
			return resolvedAgent{}, &rejection{problem: "a verify run requires a non-empty target commit"}
		case (req.TargetPullRequest == nil || strings.TrimSpace(req.TargetPullRequest.URL) == "") && !advisorySpecialist:
			return resolvedAgent{}, &rejection{problem: "a verify run requires a target pull request reference"}
		}
	}
	if req.Model != nil {
		resolved.model = *req.Model
		resolved.modelSource = "request"
	}
	return resolved, nil
}

// selectLessons chooses the coding run's lessons from the pinned snapshot.
// The role comes from the request when the card supplied one, otherwise from
// the unique squad member for the agent. A missing or ambiguous role selects
// nothing: an empty squad must not fail a public create.
func (s *Service) selectLessons(snapshot factory.Snapshot, req Request) ([]lesson.Selected, []lesson.LessonRef) {
	if len(snapshot.Lessons) == 0 {
		return nil, nil
	}
	role := strings.TrimSpace(req.Role)
	if role == "" && snapshot.Squad != nil {
		roles := make(map[string]bool)
		for _, member := range snapshot.Squad.Members {
			if member.Agent == req.Agent && strings.TrimSpace(member.Role) != "" {
				roles[member.Role] = true
			}
		}
		if len(roles) == 1 {
			for only := range roles {
				role = only
			}
		}
	}
	if role == "" {
		return nil, nil
	}
	selection := lesson.Select(lesson.Input{
		Lessons: snapshot.Lessons,
		Role:    role,
		Stage:   req.Stage,
		Now:     time.Now().UTC(),
		Policy:  snapshot.Settings.Policy.LessonPolicy(),
	})
	if s.deps.Logger != nil {
		for _, dropped := range selection.Dropped {
			s.deps.Logger.Info("lesson selection dropped a lesson",
				"workspace_id", req.WorkspaceID,
				"lesson_id", dropped.ID, "rule", dropped.Rule, "detail", dropped.Detail)
		}
	}
	refs := make([]lesson.LessonRef, 0, len(selection.Lessons))
	for _, selected := range selection.Lessons {
		refs = append(refs, selected.Ref)
	}
	return selection.Lessons, refs
}

// resolveRepository picks the workspace's clone target. An explicit request
// repository must be in the workspace allowlist; an omitted one uses the only
// entry, and a workspace with several repositories requires the request to
// name one.
func (s *Service) resolveRepository(req Request, kind string) (string, error) {
	allowed := s.deps.Repositories[req.WorkspaceID]
	if len(allowed) == 0 {
		return "", &rejection{problem: fmt.Sprintf(
			"workspace %q runs a %s bundle but has no repository configured; add it to the control plane's repository map",
			req.WorkspaceID, kind,
		)}
	}
	requested := strings.TrimSpace(req.Repository)
	if requested != "" {
		for _, candidate := range allowed {
			if strings.EqualFold(strings.TrimSpace(candidate), requested) {
				return strings.TrimSpace(candidate), nil
			}
		}
		return "", &rejection{problem: fmt.Sprintf(
			"workspace %q is not configured for repository %q; allowed repositories: %s",
			req.WorkspaceID, requested, strings.Join(allowed, ", "),
		)}
	}
	if len(allowed) == 1 {
		return strings.TrimSpace(allowed[0]), nil
	}
	return "", &rejection{problem: fmt.Sprintf(
		"workspace %q allows multiple repositories; set repository to one of: %s",
		req.WorkspaceID, strings.Join(allowed, ", "),
	)}
}

// resourcesFromFactory copies a bundle's resource profile into the run's
// shape. Nil stays nil so the template's profile applies.
func resourcesFromFactory(resources *factory.Resources) *runs.Resources {
	if resources == nil {
		return nil
	}
	return &runs.Resources{
		Requests: runs.ResourceList{
			CPU:              resources.Requests.CPU,
			Memory:           resources.Requests.Memory,
			EphemeralStorage: resources.Requests.EphemeralStorage,
		},
		Limits: runs.ResourceList{
			CPU:              resources.Limits.CPU,
			Memory:           resources.Limits.Memory,
			EphemeralStorage: resources.Limits.EphemeralStorage,
		},
	}
}

func envFromFactory(entries []factory.EnvVar) []runs.EnvVar {
	if len(entries) == 0 {
		return nil
	}
	converted := make([]runs.EnvVar, 0, len(entries))
	for _, entry := range entries {
		converted = append(converted, runs.EnvVar{Name: entry.Name, Value: entry.Value})
		if entry.SecretKeyRef != nil {
			converted[len(converted)-1].SecretName = entry.SecretKeyRef.Name
			converted[len(converted)-1].SecretKey = entry.SecretKeyRef.Key
		}
	}
	return converted
}
