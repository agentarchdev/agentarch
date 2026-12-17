package main

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/scaffold"
)

func runInit(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", "", "target directory for the new configuration repository tree (required)")
	workspace := flags.String("workspace", scaffold.DefaultWorkspace,
		"workspace id and folder name (lowercase letters, digits, dot, underscore or dash)")
	validatorRef := flags.String("validator-ref", scaffold.DefaultValidatorRef,
		"reusable workflow ref for .github/workflows/factory.yml (pin a release commit before merging)")
	validatorImage := flags.String("validator-image", "",
		"validator image reference written to .github/workflows/factory.yml (default: the published v0.4.0 digest, or \"source\" for a runtime recipe until a release supports runtime validation)")
	runtime := flags.String("runtime", scaffold.RuntimeCatalog,
		"runtime to scaffold: \"catalog\" keeps the shipped bundles, any other name creates runtimes/<name>.yaml (requires --harness-base or RUNTIME_HARNESS_BASE)")
	runtimeImage := flags.String("runtime-image", "",
		"digest-pinned image for the runtime recipe; when set, a matching pin and workspace binding are generated (requires --allowed-registries or ALLOWED_IMAGE_REGISTRIES)")
	force := flags.Bool("force", false, "overwrite existing generated files and write into a non-empty directory")
	dryRun := flags.Bool("dry-run", false, "list the files that would be written without writing them")
	load, err := addLoadFlags(flags)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl init: %v\n", err)
		return 2
	}
	if catalog := flags.Lookup("catalog"); catalog != nil {
		catalog.Usage = "platform catalogue to copy into the generated tree (default: embedded shipped catalogue)"
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" {
		fmt.Fprintln(stderr, "factoryctl init: --dir is required")
		return 2
	}
	options, err := load.options(nil)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl init: %v\n", err)
		return 2
	}

	plan, err := scaffold.Render(scaffold.Options{
		Dir:               *dir,
		Workspace:         *workspace,
		CatalogPath:       *load.catalog,
		ValidatorRef:      *validatorRef,
		ValidatorImage:    *validatorImage,
		Runtime:           *runtime,
		RuntimeImage:      *runtimeImage,
		HarnessBase:       options.HarnessBase,
		AllowedRegistries: options.AllowedRegistries,
	})
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl init: %v\n", err)
		return 2
	}

	// Validate the rendered tree with the same loader and limits the platform
	// applies before anything is written or reported as success.
	if err := scaffold.Validate(plan.Files, options); err != nil {
		fmt.Fprintf(stderr, "factoryctl init: generated tree is invalid: %v\n", err)
		return 1
	}

	if *dryRun {
		fmt.Fprintf(stdout, "dry-run: no files written to %s; would write %s:\n",
			plan.Dir, count(len(plan.Files), "file"))
		for _, file := range plan.Files {
			fmt.Fprintf(stdout, "would write %s\n", file.Path)
		}
		printInitReplacements(stdout, plan)
		printInitNextSteps(stdout, plan)
		return 0
	}

	written, err := scaffold.Write(plan.Dir, plan.Files, *force)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl init: %v\n", err)
		return 1
	}

	// Load the tree from disk once more so the success message describes the
	// files that are actually on disk.
	tree, err := factory.Load(plan.Dir, factory.LoadOptions{
		CatalogPath:             filepath.Join(plan.Dir, "catalog.yaml"),
		AllowedRegistries:       options.AllowedRegistries,
		MCPHosts:                options.MCPHosts,
		HarnessBase:             options.HarnessBase,
		PolicyMaxTimeoutSeconds: options.PolicyMaxTimeoutSeconds,
		PolicyMaxBudgetUSD:      options.PolicyMaxBudgetUSD,
	})
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl init: written tree failed validation: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s to %s\n", count(len(written), "file"), plan.Dir)
	fmt.Fprintf(stdout, "factory: %s and %s valid\n",
		count(len(tree.Workspaces), "workspace"), count(tree.AgentCount(), "agent"))
	printInitReplacements(stdout, plan)
	printInitNextSteps(stdout, plan)
	return 0
}

func printInitReplacements(w io.Writer, plan scaffold.Plan) {
	fmt.Fprintln(w, "replacements:")
	for i, item := range plan.Replacements {
		fmt.Fprintf(w, "  %d. %s\n", i+1, item)
	}
}

func printInitNextSteps(w io.Writer, plan scaffold.Plan) {
	fmt.Fprintln(w, "next steps:")
	for i, item := range plan.NextSteps {
		fmt.Fprintf(w, "  %d. %s\n", i+1, item)
	}
}
