package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	yaml "go.yaml.in/yaml/v3"

	"github.com/agentarchdev/agentarch/internal/board"
	boardgithub "github.com/agentarchdev/agentarch/internal/board/github"
	"github.com/agentarchdev/agentarch/internal/factory"
)

func runBoardInit(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("board-init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	owner := flags.String("owner", "", "GitHub user or organization login that owns the project (required)")
	ownerTypeRaw := flags.String("owner-type", "", "owner type: user or org (required)")
	title := flags.String("title", "", "project title to find or create (required unless --project is set)")
	project := flags.Int("project", 0, "existing GitHub project number to ensure (instead of finding or creating by title)")
	source := flags.String("source", ".", "configuration tree root holding catalog.yaml and the workspace folder")
	workspaceName := flags.String("workspace", "", "workspace id whose board mapping and squad stages define the columns (required)")
	viewName := flags.String("view", "Board", "board view name to create or ensure")
	layoutName := flags.String("view-layout", "board", "view layout: board, table, or roadmap")
	tokenEnv := flags.String("token-env", "GITHUB_TOKEN", "environment variable holding a project-scoped token")
	dryRun := flags.Bool("dry-run", false, "print the GraphQL plan without calling GitHub")
	load, err := addLoadFlags(flags)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-init: %v\n", err)
		return 2
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}

	if strings.TrimSpace(*owner) == "" {
		fmt.Fprintln(stderr, "factoryctl board-init: --owner is required")
		return 2
	}
	if strings.TrimSpace(*ownerTypeRaw) == "" {
		fmt.Fprintln(stderr, "factoryctl board-init: --owner-type is required (user or org)")
		return 2
	}
	ownerType, err := boardgithub.ParseOwnerType(*ownerTypeRaw)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-init: %v\n", err)
		return 2
	}
	if *project < 0 {
		fmt.Fprintln(stderr, "factoryctl board-init: --project must be positive")
		return 2
	}
	if *project == 0 && strings.TrimSpace(*title) == "" {
		fmt.Fprintln(stderr, "factoryctl board-init: --title or --project is required")
		return 2
	}
	if strings.TrimSpace(*source) == "" {
		fmt.Fprintln(stderr, "factoryctl board-init: --source is required")
		return 2
	}
	if strings.TrimSpace(*workspaceName) == "" {
		fmt.Fprintln(stderr, "factoryctl board-init: --workspace is required")
		return 2
	}
	layout, err := boardgithub.ParseViewLayout(*layoutName)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-init: %v\n", err)
		return 2
	}
	if *tokenEnv == "" {
		fmt.Fprintln(stderr, "factoryctl board-init: --token-env is required")
		return 2
	}

	options, err := load.options(nil)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-init: %v\n", err)
		return 2
	}
	tree, err := factory.Load(*source, options)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var workspace *factory.Workspace
	for i := range tree.Workspaces {
		if tree.Workspaces[i].Name == *workspaceName {
			workspace = &tree.Workspaces[i]
			break
		}
	}
	if workspace == nil {
		fmt.Fprintf(stderr, "factoryctl board-init: workspace %q was not found under %s\n", *workspaceName, *source)
		return 1
	}
	if workspace.Settings.Board == nil {
		fmt.Fprintf(stderr,
			"factoryctl board-init: workspace %q has no board: block in %s; add provider, project_number, success_column and failure_column first\n",
			*workspaceName, filepath.Join(*source, *workspaceName, "factory.yaml"))
		return 1
	}
	columns, err := statusColumns(*source, *workspace)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-init: %v\n", err)
		return 1
	}

	spec := boardgithub.InitSpec{
		Owner:         *owner,
		OwnerType:     ownerType,
		Title:         *title,
		ProjectNumber: *project,
		Columns:       columns,
		ViewName:      *viewName,
		ViewLayout:    layout,
	}

	if *dryRun {
		plan, err := boardgithub.PlanBoardInit(spec)
		if err != nil {
			fmt.Fprintf(stderr, "factoryctl board-init: %v\n", err)
			return 2
		}
		target := fmt.Sprintf("project title %q", spec.Title)
		if spec.ProjectNumber > 0 {
			target = fmt.Sprintf("project #%d", spec.ProjectNumber)
		}
		fmt.Fprintf(stdout,
			"dry-run: no GitHub request sent; would ensure %s for %s %q\n",
			target, ownerType, spec.Owner)
		fmt.Fprintf(stdout, "dry-run: Status options in order: %s\n", strings.Join(columns, ", "))
		fmt.Fprintf(stdout, "dry-run: view %q layout %s\n", spec.ViewName, spec.ViewLayout)
		fmt.Fprintln(stdout, "dry-run: owner lookup query:")
		fmt.Fprintln(stdout, plan.OwnerLookup)
		fmt.Fprintln(stdout, "dry-run: project lookup query:")
		fmt.Fprintln(stdout, plan.ProjectLookup)
		fmt.Fprintln(stdout, "dry-run: if no project matches, create mutation:")
		fmt.Fprintln(stdout, plan.ProjectCreate)
		fmt.Fprintln(stdout, "dry-run: Status field lookup query:")
		fmt.Fprintln(stdout, plan.StatusLookup)
		fmt.Fprintln(stdout, "dry-run: if no single-select Status field exists, create mutation:")
		fmt.Fprintln(stdout, plan.StatusCreate)
		fmt.Fprintln(stdout, "dry-run: if the field lacks an option, update mutation (existing options preserved, missing appended):")
		fmt.Fprintln(stdout, plan.StatusUpdate)
		fmt.Fprintln(stdout, "dry-run: view lookup query:")
		fmt.Fprintln(stdout, plan.ViewLookup)
		fmt.Fprintln(stdout, "dry-run: if no view has that name, create mutation:")
		fmt.Fprintln(stdout, plan.ViewCreate)
		fmt.Fprintln(stdout, "dry-run: if the view has another layout, update mutation:")
		fmt.Fprintln(stdout, plan.ViewUpdate)
		printBoardInitNextSteps(stdout, *workspaceName, 0)
		return 0
	}

	token := os.Getenv(*tokenEnv)
	if token == "" {
		fmt.Fprintf(stderr, "factoryctl board-init: token environment variable %q is empty\n", *tokenEnv)
		return 1
	}
	// The token is read from the environment and handed to the adapter; it is
	// never printed, including in errors.
	adapter := boardgithub.New(boardgithub.Config{Token: token}, nil)
	result, err := adapter.EnsureBoard(context.Background(), spec)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-init: %v\n", err)
		switch {
		case errors.Is(err, board.ErrAccessDenied):
			fmt.Fprintf(stderr,
				"factoryctl board-init: the token in %s lacks project access or write permission; use a token with the project scope and permission to edit projects owned by %s %q\n",
				*tokenEnv, ownerType, spec.Owner)
		case errors.Is(err, board.ErrUnconfirmed):
			fmt.Fprintln(stderr,
				"factoryctl board-init: the mutation may or may not have applied; rerun the command (it is idempotent) to confirm the board state")
		}
		return 1
	}

	ownerWord := "user"
	if result.OwnerType == boardgithub.OwnerTypeOrg {
		ownerWord = "organization"
	}
	projectAction := "found"
	if result.ProjectCreated {
		projectAction = "created"
	}
	fmt.Fprintf(stdout, "owner: %s %s\n", ownerWord, result.Owner)
	fmt.Fprintf(stdout, "project: #%d %q (%s)\n", result.ProjectNumber, result.ProjectTitle, projectAction)
	switch {
	case result.StatusFieldCreated:
		fmt.Fprintf(stdout, "Status field: %s (created)\n", "Status")
	case len(result.AddedOptions) > 0:
		fmt.Fprintf(stdout, "Status field: Status (updated; added %s)\n", strings.Join(result.AddedOptions, ", "))
	default:
		fmt.Fprintln(stdout, "Status field: Status (unchanged)")
	}
	fmt.Fprintf(stdout, "Status options: %s\n", strings.Join(result.StatusOptions, ", "))
	viewAction := "unchanged"
	switch {
	case result.ViewCreated:
		viewAction = "created"
	case result.ViewUpdated:
		viewAction = "updated"
	}
	fmt.Fprintf(stdout, "view: #%d %q (%s)\n", result.ViewNumber, result.ViewName, viewAction)
	printBoardInitNextSteps(stdout, *workspaceName, result.ProjectNumber)
	return 0
}

// statusColumns derives the deterministic Status option order from the
// workspace configuration: squad.yaml stage columns in the order they are
// declared, then the workspace success column, then the failure column,
// dropping duplicates. The loader has already validated each column.
func statusColumns(source string, workspace factory.Workspace) ([]string, error) {
	boardSettings := workspace.Settings.Board
	var columns []string
	seen := make(map[string]bool)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		columns = append(columns, name)
	}

	squadPath := filepath.Join(source, workspace.Name, "squad.yaml")
	data, err := os.ReadFile(squadPath)
	switch {
	case err == nil:
		var raw struct {
			Stages []struct {
				Column string `yaml:"column"`
			} `yaml:"stages"`
		}
		if err := yaml.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("read %s: %w", squadPath, err)
		}
		for _, stage := range raw.Stages {
			add(stage.Column)
		}
	case os.IsNotExist(err):
		// A workspace without a squad still has a board mapping.
	default:
		return nil, fmt.Errorf("read %s: %w", squadPath, err)
	}
	add(boardSettings.SuccessColumn)
	add(boardSettings.FailureColumn)
	return columns, nil
}

func printBoardInitNextSteps(w io.Writer, workspace string, projectNumber int) {
	number := "<project number>"
	if projectNumber > 0 {
		number = fmt.Sprintf("%d", projectNumber)
	}
	fmt.Fprintln(w, "next steps:")
	fmt.Fprintf(w, "  1. In %s/factory.yaml set board.project_number: \"%s\" (quoted) and align success_column, failure_column and squad.yaml stage columns with the Status options above.\n", workspace, number)
	fmt.Fprintf(w, "  2. Create the platform-owned Secret agentarch-board-%s (App fields app_id, installation_id, private_key, webhook_secret or a static token) using docs/install-checklist.md.\n", workspace)
	fmt.Fprintf(w, "  3. Add %s to the platform's control-plane.factory.workspaces allow-list, point factory sync at this configuration repository, and sync.\n", workspace)
	fmt.Fprintln(w, "  4. Push the configuration repository and run the smoke check from docs/install-checklist.md.")
}
