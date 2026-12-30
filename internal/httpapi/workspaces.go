package httpapi

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/lesson"
)

type workspaceAgentView struct {
	Name                string   `json:"name"`
	Runtime             string   `json:"runtime"`
	Model               string   `json:"model"`
	Kind                string   `json:"kind,omitempty"`
	Image               string   `json:"image,omitempty"`
	TeamImage           bool     `json:"team_image,omitempty"`
	Skills              []string `json:"skills,omitempty"`
	MaxExecutionSeconds int      `json:"max_execution_seconds,omitempty"`
	Checks              []string `json:"checks,omitempty"`
	GateCommands        []string `json:"gate_commands,omitempty"`
	GateFixAttempts     int      `json:"gate_fix_attempts,omitempty"`
}

type workspaceView struct {
	Workspace      string                             `json:"workspace"`
	Version        string                             `json:"version"`
	Provenance     factory.Provenance                 `json:"provenance,omitzero"`
	Settings       factory.Settings                   `json:"settings"`
	RequiredChecks []string                           `json:"required_checks,omitempty"`
	Agents         map[string]workspaceAgentView      `json:"agents,omitempty"`
	Workflows      map[string]factory.Workflow        `json:"workflows,omitempty"`
	Squad          *factory.Squad                     `json:"squad,omitempty"`
	Runtimes       map[string]factory.SnapshotRuntime `json:"runtimes,omitempty"`
	MCPServers     map[string]factory.MCPServer       `json:"mcp_servers,omitempty"`
	Compute        *factory.Compute                   `json:"compute,omitempty"`
	LessonCount    int                                `json:"lesson_count"`
	SkillCount     int                                `json:"skill_count"`
	Repositories   []string                           `json:"repositories,omitempty"`
}

type workspaceListError struct {
	Workspace string `json:"workspace"`
	Error     string `json:"error"`
}

type workspaceListResponse struct {
	Workspaces []workspaceView      `json:"workspaces"`
	Errors     []workspaceListError `json:"errors,omitempty"`
}

func workspaceViewOf(snapshot factory.Snapshot, repositories []string) workspaceView {
	view := workspaceView{
		Workspace:      snapshot.Workspace,
		Version:        snapshot.Version,
		Provenance:     snapshot.Provenance,
		Settings:       snapshot.Settings,
		RequiredChecks: snapshot.Settings.RequiredChecks(),
		Workflows:      snapshot.Workflows,
		Squad:          snapshot.Squad,
		Runtimes:       snapshot.Runtimes,
		MCPServers:     snapshot.MCPServers,
		Compute:        snapshot.Compute,
		LessonCount:    len(snapshot.Lessons),
		SkillCount:     len(snapshot.SkillDigests),
		Repositories:   append([]string(nil), repositories...),
	}
	if len(snapshot.Agents) > 0 {
		view.Agents = make(map[string]workspaceAgentView, len(snapshot.Agents))
		for name, agent := range snapshot.Agents {
			view.Agents[name] = workspaceAgentView{
				Name:                agent.Name,
				Runtime:             agent.Runtime,
				Model:               agent.Model,
				Kind:                agent.Kind,
				Image:               agent.Image,
				TeamImage:           agent.TeamImage,
				Skills:              append([]string(nil), agent.Skills...),
				MaxExecutionSeconds: agent.MaxExecutionSeconds,
				Checks:              append([]string(nil), agent.Checks...),
				GateCommands:        append([]string(nil), agent.GateCommands...),
				GateFixAttempts:     agent.GateFixAttempts,
			}
		}
	}
	return view
}

func (h *handlers) currentSnapshot(ctx context.Context, workspace string) (factory.Snapshot, error) {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return factory.Snapshot{}, errors.New("workspace is required")
	}
	if len(workspace) > 128 {
		return factory.Snapshot{}, errors.New("workspace must be at most 128 characters")
	}
	if h.deps.Factory == nil {
		return factory.Snapshot{}, errors.New("the factory snapshot provider is not configured")
	}
	return h.deps.Factory.Current(ctx, workspace)
}

func (h *handlers) getWorkspaceFor(ctx context.Context, workspace string) (workspaceView, error) {
	snapshot, err := h.currentSnapshot(ctx, workspace)
	if err != nil {
		return workspaceView{}, err
	}
	return workspaceViewOf(snapshot, h.deps.Repositories[snapshot.Workspace]), nil
}

func (h *handlers) listWorkspacesFor(ctx context.Context) (workspaceListResponse, error) {
	if h.deps.Factory == nil {
		return workspaceListResponse{}, errors.New("the factory snapshot provider is not configured")
	}
	seen := make(map[string]bool)
	var ids []string
	for _, workspace := range h.deps.Workspaces {
		name := strings.TrimSpace(workspace)
		if name != "" && !seen[name] {
			seen[name] = true
			ids = append(ids, name)
		}
	}
	if len(ids) == 0 {
		for name := range h.deps.Repositories {
			if workspace := strings.TrimSpace(name); workspace != "" && !seen[workspace] {
				seen[workspace] = true
				ids = append(ids, workspace)
			}
		}
	}
	sort.Strings(ids)
	var response workspaceListResponse
	for _, workspace := range ids {
		snapshot, err := h.deps.Factory.Current(ctx, workspace)
		if err != nil {
			response.Errors = append(response.Errors, workspaceListError{Workspace: workspace, Error: err.Error()})
			continue
		}
		response.Workspaces = append(response.Workspaces, workspaceViewOf(snapshot, h.deps.Repositories[workspace]))
	}
	if response.Workspaces == nil {
		response.Workspaces = []workspaceView{}
	}
	return response, nil
}

type workspaceVersionListResponse struct {
	Workspace string                    `json:"workspace"`
	Versions  []factory.SnapshotVersion `json:"versions"`
}

func (h *handlers) getWorkspaceVersionFor(ctx context.Context, workspace, version string) (workspaceView, error) {
	workspace = strings.TrimSpace(workspace)
	version = strings.TrimSpace(version)
	if workspace == "" || len(workspace) > 128 {
		return workspaceView{}, errors.New("workspace is required and must be at most 128 characters")
	}
	if version == "" || len(version) > 128 {
		return workspaceView{}, errors.New("version is required and must be at most 128 characters")
	}
	reader, ok := h.deps.Factory.(factory.VersionReader)
	if !ok || h.deps.Factory == nil {
		return workspaceView{}, errors.New("workspace version reads are not configured")
	}
	snapshot, err := reader.ByVersion(ctx, workspace, version)
	if err != nil {
		return workspaceView{}, err
	}
	return workspaceViewOf(snapshot, h.deps.Repositories[workspace]), nil
}

func (h *handlers) listWorkspaceVersionsFor(ctx context.Context, workspace string) (workspaceVersionListResponse, error) {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return workspaceVersionListResponse{}, errors.New("workspace is required")
	}
	if len(workspace) > 128 {
		return workspaceVersionListResponse{}, errors.New("workspace must be at most 128 characters")
	}
	lister, ok := h.deps.Factory.(factory.VersionLister)
	if !ok || h.deps.Factory == nil {
		return workspaceVersionListResponse{}, errors.New("workspace version listing is not configured")
	}
	versions, err := lister.ListVersions(ctx, workspace)
	if err != nil {
		return workspaceVersionListResponse{}, err
	}
	if versions == nil {
		versions = []factory.SnapshotVersion{}
	}
	return workspaceVersionListResponse{Workspace: workspace, Versions: versions}, nil
}

type lessonListResponse struct {
	Workspace string          `json:"workspace"`
	Version   string          `json:"version"`
	Lessons   []lesson.Lesson `json:"lessons"`
}

func lessonExpired(l lesson.Lesson, now time.Time) bool {
	return !l.ExpiresAt.IsZero() && !now.Before(l.ExpiresAt)
}

func (h *handlers) listLessonsFor(ctx context.Context, workspace string, includeExpired bool, now time.Time) (lessonListResponse, error) {
	snapshot, err := h.currentSnapshot(ctx, workspace)
	if err != nil {
		return lessonListResponse{}, err
	}
	lessons := make([]lesson.Lesson, 0, len(snapshot.Lessons))
	for _, item := range snapshot.Lessons {
		if !includeExpired && lessonExpired(item, now) {
			continue
		}
		lessons = append(lessons, item)
	}
	sort.SliceStable(lessons, func(i, j int) bool { return lessons[i].ID < lessons[j].ID })
	return lessonListResponse{Workspace: snapshot.Workspace, Version: snapshot.Version, Lessons: lessons}, nil
}

func (h *handlers) getLessonFor(ctx context.Context, workspace, lessonID string) (lesson.Lesson, error) {
	lessonID = strings.TrimSpace(lessonID)
	if lessonID == "" {
		return lesson.Lesson{}, errors.New("lesson_id is required")
	}
	snapshot, err := h.currentSnapshot(ctx, workspace)
	if err != nil {
		return lesson.Lesson{}, err
	}
	for _, item := range snapshot.Lessons {
		if item.ID == lessonID {
			return item, nil
		}
	}
	return lesson.Lesson{}, errors.New("lesson " + lessonID + " not found in workspace " + snapshot.Workspace)
}
