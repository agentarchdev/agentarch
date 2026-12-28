package factory

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v3"
)

// LoadOptions narrows and redirects a load. A zero value loads every
// workspace folder and uses "<source>/catalog.yaml".
type LoadOptions struct {
	// CatalogPath overrides the catalogue location.
	CatalogPath string
	// Workspaces limits the load to the named folders. A nil slice loads
	// every folder, which is what validation runs. A non-nil slice, including
	// an empty one, loads only the listed folders: publication is
	// deny-by-default until the platform names the workspaces it owns, and an
	// empty list publishes nothing. A folder outside the list is skipped, so a
	// workspace's definitions can land before the platform enables it.
	Workspaces []string
	// AllowedRegistries is the platform's registry allow-list for team images
	// in runtime.yaml and pinned runtime bundle images. It fails closed: empty
	// refuses every team image, so a deployment that has not named its
	// registries cannot publish one. A tree without runtime images loads either
	// way.
	AllowedRegistries []string
	// HarnessBase is the platform's current harness base reference,
	// <repository>@sha256:<64 hex>. Runtime recipes must build from exactly
	// this base; an empty value fails closed when a recipe is present.
	HarnessBase string
	// MCPHosts is the platform's allow-list for mcp.yaml endpoints. Empty
	// approves no host, so a workspace that declares a server must have the
	// platform name its host.
	MCPHosts []string
	// PolicyMaxTimeoutSeconds is the platform ceiling on a workspace's
	// timeout policy. Zero uses DefaultPolicyMaxTimeoutSeconds.
	PolicyMaxTimeoutSeconds int
	// PolicyMaxBudgetUSD is the platform ceiling on a workspace's budget
	// policy. Zero uses DefaultPolicyMaxBudgetUSD.
	PolicyMaxBudgetUSD float64
	// Now supplies the clock lesson timestamps are validated against. Nil
	// uses time.Now, so production checks the real clock while tests inject a
	// fixed time.
	Now func() time.Time
}

// now returns the loader's current time.
func (o LoadOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// maxTimeoutSeconds is the effective platform timeout ceiling.
func (o LoadOptions) maxTimeoutSeconds() int {
	if o.PolicyMaxTimeoutSeconds <= 0 {
		return DefaultPolicyMaxTimeoutSeconds
	}
	return o.PolicyMaxTimeoutSeconds
}

// maxBudgetUSD is the effective platform budget ceiling.
func (o LoadOptions) maxBudgetUSD() float64 {
	if o.PolicyMaxBudgetUSD <= 0 {
		return DefaultPolicyMaxBudgetUSD
	}
	return o.PolicyMaxBudgetUSD
}

// Load validates a source tree and assembles it. It returns every finding it
// can, joined, and no tree when anything is wrong: a partially valid tree is
// never written or served.
func Load(source string, opts LoadOptions) (Tree, error) {
	info, err := os.Stat(source)
	if err != nil {
		return Tree{}, fmt.Errorf("factory source %q: %w", source, err)
	}
	if !info.IsDir() {
		return Tree{}, fmt.Errorf("factory source %q is not a directory", source)
	}

	catalogPath := opts.CatalogPath
	if catalogPath == "" {
		catalogPath = filepath.Join(source, "catalog.yaml")
	}
	var catalog Catalog
	if err := decodeYAML(catalogPath, &catalog); err != nil {
		return Tree{}, err
	}
	if errs := validateCatalog(catalogPath, catalog); len(errs) > 0 {
		return Tree{}, joinErrors(errs)
	}

	runtimes, runtimeErrs := loadRuntimeCatalog(source, catalog, opts)
	if err := joinErrors(runtimeErrs); err != nil {
		return Tree{}, err
	}

	entries, err := os.ReadDir(source)
	if err != nil {
		return Tree{}, fmt.Errorf("read factory source %q: %w", source, err)
	}
	// A nil allow-list loads the whole tree; a non-nil one, even empty, loads
	// only what it names. The platform's publication list is therefore
	// deny-by-default.
	filtered := opts.Workspaces != nil
	allowed := make(map[string]bool, len(opts.Workspaces))
	for _, name := range opts.Workspaces {
		if name = strings.TrimSpace(name); name != "" {
			allowed[name] = true
		}
	}

	var (
		workspaces []Workspace
		errs       []error
	)
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		// runtimes/ holds config-repository runtime recipes and pins, and
		// lessons/ holds company-wide lessons copied into every workspace;
		// neither is a workspace folder.
		if entry.Name() == "runtimes" || entry.Name() == "lessons" {
			continue
		}
		if filtered && !allowed[entry.Name()] {
			continue
		}
		workspace, workspaceErrs := loadWorkspace(filepath.Join(source, entry.Name()), entry.Name(), catalog, runtimes, opts)
		errs = append(errs, workspaceErrs...)
		if len(workspaceErrs) == 0 {
			workspaces = append(workspaces, workspace)
		}
	}
	if !filtered && len(workspaces) == 0 && len(errs) == 0 {
		errs = append(errs, fieldError(source, "",
			"contains no workspace folders; a workspace folder holds factory.yaml and agents/"))
	}
	if len(workspaces) > 0 {
		sharedLessons, sharedErrs := loadSharedLessons(source, workspaces, opts.now())
		errs = append(errs, sharedErrs...)
		if len(sharedLessons) > 0 {
			for i := range workspaces {
				combined, mergeErrs := mergeSharedLessons(workspaces[i].Name, workspaces[i].Lessons, sharedLessons)
				errs = append(errs, mergeErrs...)
				if len(mergeErrs) == 0 {
					workspaces[i].Lessons = combined
				}
			}
		}
	}
	if err := joinErrors(errs); err != nil {
		return Tree{}, err
	}
	sort.Slice(workspaces, func(i, j int) bool { return workspaces[i].Name < workspaces[j].Name })
	return Tree{Catalog: catalog, Runtimes: runtimes, Workspaces: workspaces, Provenance: readProvenance(source)}, nil
}

func loadWorkspace(dir, name string, catalog Catalog, runtimes RuntimeCatalog, opts LoadOptions) (Workspace, []error) {
	workspace := Workspace{Name: name}
	var errs []error
	if err := validateName(filepath.Join(dir, "factory.yaml"), "workspace", name); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, checkWorkspaceEntries(dir)...)

	settingsPath := filepath.Join(dir, "factory.yaml")
	var settings Settings
	if err := decodeYAML(settingsPath, &settings); err != nil {
		errs = append(errs, err)
	} else {
		workspace.Settings = settings
		errs = append(errs, validateSettings(settingsPath, settings, catalog, runtimes, opts)...)
	}

	loadOptionalFile(filepath.Join(dir, "runtime.yaml"), &errs, func(path string) []error {
		var raw runtimeFile
		if err := decodeYAML(path, &raw); err != nil {
			return []error{err}
		}
		workspace.RuntimeImages = raw.Images
		workspace.Compute = raw.Compute
		var runtimeErrs []error
		runtimeErrs = append(runtimeErrs, validateRuntimeImages(path, raw.Images, catalog, runtimes, opts.AllowedRegistries)...)
		runtimeErrs = append(runtimeErrs, validateRuntimeCompute(path, raw.Compute)...)
		return runtimeErrs
	})

	loadOptionalFile(filepath.Join(dir, "mcp.yaml"), &errs, func(path string) []error {
		var raw mcpFile
		if err := decodeYAML(path, &raw); err != nil {
			return []error{err}
		}
		workspace.MCPServers = raw.Servers
		return validateMCPServers(path, raw.Servers, opts.MCPHosts)
	})

	var skillErrs []error
	workspace.Skills, skillErrs = loadSkills(dir, name)
	errs = append(errs, skillErrs...)

	agentsDir := filepath.Join(dir, "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		errs = append(errs, fieldError(agentsDir, "",
			"is required: a workspace holds one YAML file per agent under agents/"))
		return workspace, errs
	}

	seen := make(map[string]string)
	files := 0
	for _, entry := range entries {
		if entry.IsDir() {
			errs = append(errs, fieldError(filepath.Join(agentsDir, entry.Name()), "",
				"must be a YAML file, found a directory"))
			continue
		}
		extension := strings.ToLower(filepath.Ext(entry.Name()))
		if extension != ".yaml" && extension != ".yml" {
			errs = append(errs, fieldError(filepath.Join(agentsDir, entry.Name()), "",
				"must be a YAML file (.yaml or .yml)"))
			continue
		}
		files++
		path := filepath.Join(agentsDir, entry.Name())
		var raw agentFile
		if err := decodeYAML(path, &raw); err != nil {
			errs = append(errs, err)
			continue
		}
		agent, agentErrs := resolveAgent(path, raw, settings, catalog, runtimes, name, workspace.RuntimeImages, workspace.Skills)
		if first, ok := seen[raw.Agent]; ok && raw.Agent != "" {
			errs = append(errs, fieldError(path, "agent",
				"agent %q is also defined in %s", raw.Agent, first))
			continue
		}
		if raw.Agent != "" {
			seen[raw.Agent] = path
		}
		errs = append(errs, agentErrs...)
		if len(agentErrs) == 0 {
			workspace.Agents = append(workspace.Agents, agent)
		}
	}
	if files == 0 {
		errs = append(errs, fieldError(agentsDir, "", "contains no agent files"))
	}
	sort.Slice(workspace.Agents, func(i, j int) bool {
		return workspace.Agents[i].Name < workspace.Agents[j].Name
	})

	// Resolve the workspace's completion command contract. A coding agent
	// needs a non-empty gate list from checks.coding.gate or its bundle
	// default. Its Checks field carries the acceptance (verify) commands
	// rendered into the task file: the workspace verify override if present,
	// otherwise the first verify agent's bundle checks in agent-name order.
	// Verify agents already carry their own effective checks from resolveAgent.
	var verifyCommands []string
	if settings.Checks != nil && settings.Checks.Verify != nil {
		verifyCommands = append([]string(nil), settings.Checks.Verify...)
	} else {
		for _, agent := range workspace.Agents {
			if agent.Verify() && len(agent.Checks) > 0 {
				verifyCommands = append([]string(nil), agent.Checks...)
				break
			}
		}
	}
	for i := range workspace.Agents {
		agent := &workspace.Agents[i]
		if agent.Coding() {
			if len(agent.GateCommands) == 0 {
				errs = append(errs, fieldError(settingsPath, "checks.coding.gate",
					"is required: set it in factory.yaml or give runtime bundle %q a default gate_commands list", agent.Runtime))
			}
		} else if agent.Verify() && len(agent.Checks) == 0 {
			errs = append(errs, fieldError(settingsPath, "checks.verify",
				"is required: set it in factory.yaml or give runtime bundle %q a default verify_commands list", agent.Runtime))
		}
		if agent.Coding() && len(verifyCommands) > 0 {
			agent.Checks = append([]string(nil), verifyCommands...)
		}
	}

	// Record only the config-repository runtime bundles this workspace actually
	// references, so adding an unrelated recipe does not change its digest.
	for _, agent := range workspace.Agents {
		if bundle, ok, _ := runtimes.lookup(agent.Runtime); ok {
			if workspace.RuntimeBundles == nil {
				workspace.RuntimeBundles = make(map[string]RuntimeBundle)
			}
			workspace.RuntimeBundles[agent.Runtime] = bundle
		}
	}
	if bundle, ok, _ := runtimes.lookup(settings.Runtime); ok {
		if workspace.RuntimeBundles == nil {
			workspace.RuntimeBundles = make(map[string]RuntimeBundle)
		}
		workspace.RuntimeBundles[settings.Runtime] = bundle
	}

	// The squad references agents, so it resolves after them. A workspace
	// without squad.yaml keeps today's behavior: no column starts work.
	agentNames := make(map[string]string, len(workspace.Agents))
	for _, agent := range workspace.Agents {
		kind := agent.Kind
		if kind == "" {
			kind = KindShell
		}
		agentNames[agent.Name] = kind
	}
	workflowNames := workflowNamesIn(dir)
	loadOptionalFile(filepath.Join(dir, "squad.yaml"), &errs, func(path string) []error {
		var raw squadFile
		if err := decodeYAML(path, &raw); err != nil {
			return []error{err}
		}
		squad, squadErrs := validateSquad(path, raw, agentNames, workflowNames)
		if len(squadErrs) > 0 {
			return squadErrs
		}
		workspace.Squad = squad
		return nil
	})
	// Workflow triggers name squad columns, so workflows load after the squad.
	workflows, workflowErrs := loadWorkflows(dir, workspace.Agents, workspace.Squad, opts)
	workspace.Workflows = workflows
	errs = append(errs, workflowErrs...)
	errs = append(errs, validateBoardPullAgainstSquad(settingsPath, workspace.Settings.Board, workspace.Squad)...)
	errs = append(errs, validateIntakeAgainstSquad(settingsPath, workspace.Settings.Intake, workspace.Squad)...)

	loadOptionalFile(filepath.Join(dir, "members.yaml"), &errs, func(path string) []error {
		var raw membersFile
		if err := decodeYAML(path, &raw); err != nil {
			return []error{err}
		}
		directory, memberErrs := validateMembers(path, raw)
		if len(memberErrs) > 0 {
			return memberErrs
		}
		workspace.Members = &directory
		return nil
	})

	// Lessons reference the squad's roles and columns, so they load after it.
	lessons, lessonErrs := loadLessons(dir, name, workspace.Squad, opts.now())
	workspace.Lessons = lessons
	errs = append(errs, lessonErrs...)
	return workspace, errs
}

// checkWorkspaceEntries enforces the workspace shape: factory.yaml,
// runtime.yaml, mcp.yaml, squad.yaml, members.yaml, agents/<agent>.yaml,
// skills/** and lessons/<id>.yaml are the only files a workspace may hold. A
// typo'd file name used to be ignored silently; now it fails review.
func checkWorkspaceEntries(dir string) []error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []error{fieldError(dir, "", "%v", err)}
	}
	var errs []error
	for _, entry := range entries {
		allowed := false
		switch entry.Name() {
		case "factory.yaml", "runtime.yaml", "mcp.yaml", "squad.yaml", "members.yaml":
			allowed = !entry.IsDir()
		case "agents", "skills", "lessons", "workflows":
			allowed = entry.IsDir()
		}
		if allowed {
			continue
		}
		errs = append(errs, fieldError(filepath.Join(dir, entry.Name()), "",
			"is not a workspace file; a workspace holds factory.yaml, runtime.yaml, mcp.yaml, squad.yaml, members.yaml, agents/, skills/, lessons/ and workflows/"))
	}
	return errs
}

// loadOptionalFile decodes a file when it exists. Its decode and validation
// findings go through the same collector as the required files.
func loadOptionalFile(path string, errs *[]error, load func(string) []error) {
	if _, err := os.Stat(path); err != nil {
		if !os.IsNotExist(err) {
			*errs = append(*errs, fieldError(path, "", "%v", err))
		}
		return
	}
	*errs = append(*errs, load(path)...)
}

// decodeYAML decodes exactly one YAML document and rejects keys the struct does
// not declare. Unknown keys are errors, never ignored, because a typo in a
// team's file must not silently do nothing.
func decodeYAML(path string, into any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fieldError(path, "", "%v", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(into); err != nil {
		if errors.Is(err, io.EOF) {
			return fieldError(path, "", "is empty")
		}
		return decodeError(path, raw, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return fieldError(path, "", "must contain exactly one YAML document")
	} else if !errors.Is(err, io.EOF) {
		return decodeError(path, raw, err)
	}
	return nil
}

var (
	unknownFieldPattern  = regexp.MustCompile(`field ([^ ]+) not found`)
	typeErrorLinePattern = regexp.MustCompile(`^line (\d+):`)
)

// nodeProblem is a decode finding raised while inspecting a YAML node. The
// board block uses it so an unknown key can say "field sucess_column not found
// in type factory.boardSettings" exactly, while the loader adds the file and
// the nested path around it.
type nodeProblem struct {
	line    int
	problem string
}

func (e *nodeProblem) Error() string { return e.problem }

// decodeError turns yaml's per-line errors into one FieldError per finding, so
// the unknown key a team typed is named without the Go type name around it.
// The YAML tree supplies the full path (board.failure_column rather than
// failure_column), which yaml's type name alone does not.
func decodeError(path string, raw []byte, err error) error {
	var problem *nodeProblem
	if errors.As(err, &problem) {
		return fieldError(path, yamlPathAtLine(raw, problem.line), "%s", problem.problem)
	}
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) && len(typeErr.Errors) > 0 {
		paths := yamlPaths(raw)
		var errs []error
		for _, line := range typeErr.Errors {
			field := ""
			if match := typeErrorLinePattern.FindStringSubmatch(line); match != nil {
				lineNumber, convErr := strconv.Atoi(match[1])
				if convErr == nil {
					field = paths[lineNumber]
				}
			}
			if field == "" {
				if match := unknownFieldPattern.FindStringSubmatch(line); match != nil {
					field = match[1]
				}
			}
			errs = append(errs, fieldError(path, field, "%s", line))
		}
		return joinErrors(errs)
	}
	return fieldError(path, "", "%v", err)
}

// yamlPaths maps each mapping key's line to its dotted path. A flow mapping on
// one line keeps the first path, which is enough for the unknown-key finding.
func yamlPaths(raw []byte) map[int]string {
	var document yaml.Node
	if err := yaml.Unmarshal(raw, &document); err != nil {
		return nil
	}
	paths := make(map[int]string)
	collectYAMLPaths(&document, "", paths)
	return paths
}

func yamlPathAtLine(raw []byte, line int) string {
	return yamlPaths(raw)[line]
}

func collectYAMLPaths(node *yaml.Node, parent string, paths map[int]string) {
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			collectYAMLPaths(child, parent, paths)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			path := key.Value
			if parent != "" {
				path = parent + "." + key.Value
			}
			if _, exists := paths[key.Line]; !exists {
				paths[key.Line] = path
			}
			collectYAMLPaths(value, path, paths)
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			collectYAMLPaths(child, fmt.Sprintf("%s[%d]", parent, i), paths)
		}
	}
}
