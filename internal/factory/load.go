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
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// LoadOptions narrows and redirects a load. Zero values mean "all workspaces"
// and "<source>/catalog.yaml".
type LoadOptions struct {
	// CatalogPath overrides the catalogue location.
	CatalogPath string
	// Workspaces is an allow-list of workspace folder names. Empty means every
	// folder in the source tree. A folder outside the list is skipped, which is
	// what lets a workspace's definitions land before the platform switches
	// runs to them.
	Workspaces []string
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

	entries, err := os.ReadDir(source)
	if err != nil {
		return Tree{}, fmt.Errorf("read factory source %q: %w", source, err)
	}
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
		if len(allowed) > 0 && !allowed[entry.Name()] {
			continue
		}
		workspace, workspaceErrs := loadWorkspace(filepath.Join(source, entry.Name()), entry.Name(), catalog)
		errs = append(errs, workspaceErrs...)
		if len(workspaceErrs) == 0 {
			workspaces = append(workspaces, workspace)
		}
	}
	if len(workspaces) == 0 && len(errs) == 0 {
		errs = append(errs, fieldError(source, "",
			"contains no workspace folders; a workspace folder holds factory.yaml and agents/"))
	}
	if err := joinErrors(errs); err != nil {
		return Tree{}, err
	}
	sort.Slice(workspaces, func(i, j int) bool { return workspaces[i].Name < workspaces[j].Name })
	return Tree{Catalog: catalog, Workspaces: workspaces}, nil
}

func loadWorkspace(dir, name string, catalog Catalog) (Workspace, []error) {
	workspace := Workspace{Name: name}
	var errs []error
	if err := validateName(filepath.Join(dir, "factory.yaml"), "workspace", name); err != nil {
		errs = append(errs, err)
	}

	settingsPath := filepath.Join(dir, "factory.yaml")
	var settings Settings
	if err := decodeYAML(settingsPath, &settings); err != nil {
		errs = append(errs, err)
	} else {
		workspace.Settings = settings
		errs = append(errs, validateSettings(settingsPath, settings, catalog)...)
	}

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
			continue
		}
		extension := strings.ToLower(filepath.Ext(entry.Name()))
		if extension != ".yaml" && extension != ".yml" {
			continue
		}
		files++
		path := filepath.Join(agentsDir, entry.Name())
		var raw agentFile
		if err := decodeYAML(path, &raw); err != nil {
			errs = append(errs, err)
			continue
		}
		agent, agentErrs := resolveAgent(path, raw, settings, catalog)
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
	return workspace, errs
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
		return decodeError(path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return fieldError(path, "", "must contain exactly one YAML document")
	} else if !errors.Is(err, io.EOF) {
		return decodeError(path, err)
	}
	return nil
}

var unknownFieldPattern = regexp.MustCompile(`field ([^ ]+) not found`)

// decodeError turns yaml's per-line errors into one FieldError per finding, so
// the unknown key a team typed is named without the Go type name around it.
func decodeError(path string, err error) error {
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) && len(typeErr.Errors) > 0 {
		var errs []error
		for _, line := range typeErr.Errors {
			field := ""
			if match := unknownFieldPattern.FindStringSubmatch(line); match != nil {
				field = match[1]
			}
			errs = append(errs, fieldError(path, field, "%s", line))
		}
		return joinErrors(errs)
	}
	return fieldError(path, "", "%v", err)
}
