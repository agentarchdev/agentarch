// Package scaffold renders a starter AgentArch configuration repository tree
// and validates it with the same loader the platform publishes with.
//
// The templates are embedded in the binary so the published factoryctl image
// can initialize a repository without a checkout of this repository. Tests pin
// the embedded starter workspace and catalogue to factory/catalog.yaml and
// examples/workspace so the two copies cannot drift.
package scaffold

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Defaults for a freshly scaffolded configuration repository.
const (
	// DefaultWorkspace is the starter folder name when --workspace is omitted.
	DefaultWorkspace = "workspace"
	// DefaultValidatorRef is the reusable workflow ref written to the generated
	// validation workflow. Pin it to a release commit before merging.
	DefaultValidatorRef = "main"
	// DefaultValidatorImage is the published factoryctl image the generated
	// workflow pins by digest.
	DefaultValidatorImage = "ghcr.io/agentarchdev/agentarch/factoryctl@sha256:d8b02585544627ae97da4ecc94de275fce574e1e398b0d00eaf87a31128f4564"
	// DefaultOwnerTeam and DefaultPlatformTeam are CODEOWNERS placeholders.
	DefaultOwnerTeam    = "@replace-with-team"
	DefaultPlatformTeam = "@platform-team"
)

// workspaceNamePattern matches the loader's workspace-name grammar, so an
// invalid id is refused before any file is written.
var workspaceNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`)

//go:embed templates
var templates embed.FS

// Options controls rendering. Zero values take the defaults above.
type Options struct {
	// Dir is the target directory for the generated tree.
	Dir string
	// Workspace is the workspace folder/id. Default DefaultWorkspace.
	Workspace string
	// CatalogPath, when set, is copied verbatim as catalog.yaml instead of the
	// embedded shipped catalogue.
	CatalogPath string
	// ValidatorRef and ValidatorImage configure the generated caller workflow.
	ValidatorRef   string
	ValidatorImage string
	// OwnerTeam and PlatformTeam are the CODEOWNERS handles.
	OwnerTeam    string
	PlatformTeam string
}

// File is one generated file. Path is slash-separated and relative to Dir.
type File struct {
	Path string
	Data []byte
	Mode os.FileMode
}

// Plan is the complete rendered tree plus the manual replacements and next
// steps the command prints.
type Plan struct {
	Dir          string
	Workspace    string
	Files        []File
	Replacements []string
	NextSteps    []string
}

func (o Options) withDefaults() Options {
	if o.Workspace == "" {
		o.Workspace = DefaultWorkspace
	}
	if o.ValidatorRef == "" {
		o.ValidatorRef = DefaultValidatorRef
	}
	if o.ValidatorImage == "" {
		o.ValidatorImage = DefaultValidatorImage
	}
	if o.OwnerTeam == "" {
		o.OwnerTeam = DefaultOwnerTeam
	}
	if o.PlatformTeam == "" {
		o.PlatformTeam = DefaultPlatformTeam
	}
	return o
}

// Render builds the tree in memory. It does not touch the filesystem.
func Render(opts Options) (Plan, error) {
	opts = opts.withDefaults()
	if strings.TrimSpace(opts.Dir) == "" {
		return Plan{}, fmt.Errorf("target directory is required")
	}
	if len(opts.Workspace) > factory.MaxNameLength || !workspaceNamePattern.MatchString(opts.Workspace) {
		return Plan{}, fmt.Errorf("workspace id %q is not valid: %s", opts.Workspace, workspaceNamePattern.String())
	}
	if strings.TrimSpace(opts.ValidatorRef) == "" {
		return Plan{}, fmt.Errorf("validator ref is required")
	}
	if strings.TrimSpace(opts.ValidatorImage) == "" {
		return Plan{}, fmt.Errorf("validator image is required")
	}
	if strings.ContainsAny(opts.ValidatorRef, " \t\r\n") {
		return Plan{}, fmt.Errorf("validator ref %q must not contain whitespace", opts.ValidatorRef)
	}

	files := make(map[string][]byte)

	catalog, err := renderCatalog(opts.CatalogPath)
	if err != nil {
		return Plan{}, err
	}
	files["catalog.yaml"] = catalog

	err = fs.WalkDir(templates, "templates/workspace", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, "templates/workspace/")
		data, err := templates.ReadFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(filepath.Join(opts.Workspace, rel))] = data
		return nil
	})
	if err != nil {
		return Plan{}, fmt.Errorf("read workspace template: %w", err)
	}

	codeowners, err := templates.ReadFile("templates/github/CODEOWNERS")
	if err != nil {
		return Plan{}, fmt.Errorf("read CODEOWNERS template: %w", err)
	}
	codeowners = []byte(strings.NewReplacer(
		"{{WORKSPACE}}", opts.Workspace,
		"{{OWNER_TEAM}}", opts.OwnerTeam,
		"{{PLATFORM_TEAM}}", opts.PlatformTeam,
	).Replace(string(codeowners)))
	files[".github/CODEOWNERS"] = codeowners

	workflow, err := templates.ReadFile("templates/github/workflows/factory.yml")
	if err != nil {
		return Plan{}, fmt.Errorf("read workflow template: %w", err)
	}
	workflow = []byte(strings.NewReplacer(
		"{{VALIDATOR_REF}}", opts.ValidatorRef,
		"{{VALIDATOR_IMAGE}}", opts.ValidatorImage,
	).Replace(string(workflow)))
	files[".github/workflows/factory.yml"] = workflow

	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	rendered := make([]File, 0, len(paths))
	for _, path := range paths {
		rendered = append(rendered, File{Path: path, Data: files[path], Mode: 0o644})
	}

	return Plan{
		Dir:          opts.Dir,
		Workspace:    opts.Workspace,
		Files:        rendered,
		Replacements: replacements(opts),
		NextSteps:    nextSteps(opts),
	}, nil
}

func renderCatalog(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		data, err := templates.ReadFile("templates/catalog.yaml")
		if err != nil {
			return nil, fmt.Errorf("read embedded catalogue: %w", err)
		}
		return data, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read supplied catalogue %q: %w", path, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("supplied catalogue %q is empty", path)
	}
	return data, nil
}

func replacements(opts Options) []string {
	ws := opts.Workspace
	items := make([]string, 0, 8)
	if ws == DefaultWorkspace {
		items = append(items, fmt.Sprintf(
			"workspace id: folder %q is the placeholder; rename it or rerun with --workspace <id>", ws))
	} else {
		items = append(items, fmt.Sprintf("workspace id: %q (folder %s/)", ws, ws))
	}
	items = append(items,
		fmt.Sprintf("board project: in %s/factory.yaml set board.project_number (currently \"1\") to your GitHub project number from factoryctl board-init", ws),
		fmt.Sprintf("board columns: %s/factory.yaml success_column/failure_column and %s/squad.yaml column names must match the project's Status options (Todo, Verify, Blocked, Review by default)", ws, ws),
		fmt.Sprintf("members and approver: replace replace-with-maintainer and replace-with-reviewer in %s/members.yaml and the Review approver in %s/squad.yaml", ws, ws),
		fmt.Sprintf("instructions: replace the placeholder text in %s/agents/implementation.yaml and %s/agents/verifier.yaml", ws, ws),
		"CODEOWNERS: replace @replace-with-team and @platform-team in .github/CODEOWNERS with your real GitHub handles",
		fmt.Sprintf("validation workflow: pin .github/workflows/factory.yml to a platform release commit (%s) and the validator image digest it publishes with (%s)", opts.ValidatorRef, opts.ValidatorImage),
	)
	if opts.OwnerTeam != DefaultOwnerTeam {
		items = append(items, fmt.Sprintf("CODEOWNERS: workspace owner is %s (confirm it exists)", opts.OwnerTeam))
	}
	if opts.PlatformTeam != DefaultPlatformTeam {
		items = append(items, fmt.Sprintf("CODEOWNERS: platform owner is %s (confirm it exists)", opts.PlatformTeam))
	}
	return items
}

func nextSteps(opts Options) []string {
	ws := opts.Workspace
	dir := opts.Dir
	return []string{
		"Review the generated files and apply the replacements above.",
		fmt.Sprintf("Create the GitHub repository, commit %s, and push it; protect the default branch.", dir),
		fmt.Sprintf("Provision the board: factoryctl board-init --owner <login> --owner-type user|org --title \"<project title>\" --source %s --workspace %s", dir, ws),
		fmt.Sprintf("Copy the reported project number into %s/factory.yaml board.project_number (quoted string).", ws),
		fmt.Sprintf("Create the platform-owned Secrets agentarch-board-%s and agentarch-git-%s using the install checklist helper (never put credentials in this repository).", ws, ws),
		fmt.Sprintf("Add %s to the platform's control-plane.factory.workspaces allow-list, point factory sync at this repository, sync, and run the smoke check.", ws),
		fmt.Sprintf("Validate locally at any time: factoryctl validate --source %s", dir),
	}
}

// Validate loads the rendered files with the platform loader in a temporary
// directory, so an invalid scaffold is reported before anything is written.
func Validate(files []File, opts factory.LoadOptions) error {
	root, err := os.MkdirTemp("", "factoryctl-init-*")
	if err != nil {
		return fmt.Errorf("create validation directory: %w", err)
	}
	defer os.RemoveAll(root)
	for _, file := range files {
		target := filepath.Join(root, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare validation tree: %w", err)
		}
		if err := os.WriteFile(target, file.Data, 0o644); err != nil {
			return fmt.Errorf("write validation tree: %w", err)
		}
	}
	opts.CatalogPath = filepath.Join(root, "catalog.yaml")
	if _, err := factory.Load(root, opts); err != nil {
		return err
	}
	return nil
}

// Write writes the files under dir. It refuses an existing non-empty directory
// or any existing target file unless force is true; unrelated files are never
// removed. It returns the paths written, relative to dir.
func Write(dir string, files []File, force bool) ([]string, error) {
	info, err := os.Stat(dir)
	switch {
	case err == nil:
		if !info.IsDir() {
			return nil, fmt.Errorf("target %q exists and is not a directory", dir)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read target directory %q: %w", dir, err)
		}
		if !force && len(nonGitEntries(entries)) > 0 {
			conflicts := existingTargets(dir, files)
			if len(conflicts) > 0 {
				return nil, fmt.Errorf("refusing to overwrite existing files: %s (use --force)", strings.Join(conflicts, ", "))
			}
			return nil, fmt.Errorf("target directory %q is not empty (use --force to write into it)", dir)
		}
	case os.IsNotExist(err):
		// A new directory is always allowed.
	default:
		return nil, fmt.Errorf("stat target %q: %w", dir, err)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create target directory %q: %w", dir, err)
	}
	written := make([]string, 0, len(files))
	for _, file := range files {
		target := filepath.Join(dir, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return written, fmt.Errorf("create directory for %s: %w", file.Path, err)
		}
		mode := file.Mode
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(target, file.Data, mode); err != nil {
			return written, fmt.Errorf("write %s: %w", file.Path, err)
		}
		written = append(written, file.Path)
	}
	return written, nil
}

func nonGitEntries(entries []os.DirEntry) []os.DirEntry {
	kept := make([]os.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

func existingTargets(dir string, files []File) []string {
	var conflicts []string
	for _, file := range files {
		target := filepath.Join(dir, filepath.FromSlash(file.Path))
		if _, err := os.Stat(target); err == nil {
			conflicts = append(conflicts, file.Path)
		}
	}
	sort.Strings(conflicts)
	return conflicts
}
