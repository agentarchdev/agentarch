// Command factoryctl validates and publishes a team-owned factory source tree.
//
// `validate` is the same loader CI and the platform run; it names the file and
// the field of every finding. `sync` writes one immutable, digest-versioned
// snapshot per workspace plus a pointer, which is what a run reads at create.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	boardgithub "github.com/agentarchdev/agentarch/internal/board/github"
	"github.com/agentarchdev/agentarch/internal/config"
	"github.com/agentarchdev/agentarch/internal/factory"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "validate-recipe":
		return runValidateRecipe(args[1:], stdout, stderr)
	case "runtime-pin":
		return runRuntimePin(args[1:], stdout, stderr)
	case "runtime-context":
		return runRuntimeContext(args[1:], stdout, stderr)
	case "sync":
		return runSync(args[1:], stdout, stderr)
	case "board-view":
		return runBoardView(args[1:], stdout, stderr)
	case "board-init":
		return runBoardInit(args[1:], stdout, stderr)
	case "ledger":
		return runLedger(args[1:], stdout, stderr)
	case "stats":
		return runStats(args[1:], stdout, stderr)
	case "specialist-results":
		return runSpecialistResults(args[1:], stdout, stderr)
	case "runs":
		return runRuns(args[1:], stdout, stderr)
	case "token":
		return runToken(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "factoryctl: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("source", "factory", "factory source tree to validate")
	load, err := addLoadFlags(flags)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl validate: %v\n", err)
		return 2
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}

	options, err := load.options(nil)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl validate: %v\n", err)
		return 2
	}
	tree, err := factory.Load(*source, options)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "factory: %s and %s valid\n",
		count(len(tree.Workspaces), "workspace"), count(tree.AgentCount(), "agent"))
	return 0
}

// runValidateRecipe validates one config-repository runtime recipe against the
// platform's configured harness base. The same validator the snapshot loader
// and the future builder run, exposed so a recipe author can check a single
// file before opening a pull request.
func runValidateRecipe(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("validate-recipe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("file", "", "runtime recipe file to validate (for example runtimes/workbench.yaml)")
	name := flags.String("name", "", "expected recipe name (default: the file stem)")
	load, err := addLoadFlags(flags)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl validate-recipe: %v\n", err)
		return 2
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *file == "" {
		fmt.Fprintln(stderr, "factoryctl validate-recipe: --file is required")
		return 2
	}
	options, err := load.optionsWith(factory.HarnessBaseManifestOptions{
		AllowPlaceholderHarnessBase: strings.TrimSpace(*load.harnessBase) == "" &&
			strings.TrimSpace(*load.harnessBasePin) != "",
	}, nil)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl validate-recipe: %v\n", err)
		return 2
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl validate-recipe: %v\n", err)
		return 1
	}
	expected := *name
	if expected == "" {
		expected = strings.TrimSuffix(filepath.Base(*file), filepath.Ext(*file))
	}
	recipe, errs := factory.ValidateRecipe(*file, raw, factory.RecipeValidationOptions{
		HarnessBase:                 options.HarnessBase,
		ExpectedName:                expected,
		AllowPlaceholderHarnessBase: strings.TrimSpace(*load.harnessBase) == "" && strings.TrimSpace(*load.harnessBasePin) != "",
	})
	if len(errs) > 0 {
		for _, item := range errs {
			fmt.Fprintln(stderr, item)
		}
		return 1
	}
	fmt.Fprintf(stdout, "recipe %s valid: base %s, digest %s\n",
		recipe.Name, recipe.Base, factory.RecipeDigest(raw))
	return 0
}

func runSync(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("sync", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("source", "factory", "factory source tree to publish")
	load, err := addLoadFlags(flags)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl sync: %v\n", err)
		return 2
	}
	namespace := flags.String("namespace", "control-plane", "namespace holding the snapshot ConfigMaps")
	workspaces := flags.String("workspaces", "", "comma-separated workspace allow-list (default: all)")
	keep := flags.Int("keep", factory.DefaultKeep, "snapshot versions to retain per workspace")
	dryRun := flags.Bool("dry-run", false, "print the objects that would be written")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	workspaceList := splitList(*workspaces)
	if len(workspaceList) == 0 {
		fmt.Fprintln(stdout, "no workspaces listed; nothing to publish (pass --workspaces)")
		return 0
	}

	options, err := load.options(workspaceList)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl sync: %v\n", err)
		return 2
	}
	tree, err := factory.Load(*source, options)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	// An allow-listed name with no folder publishes nothing, which is the
	// intended deny-by-default. Say so instead of passing silently: a typo in
	// the platform's list otherwise looks like a healthy no-op.
	present := make(map[string]bool, len(tree.Workspaces))
	for _, workspace := range tree.Workspaces {
		present[workspace.Name] = true
	}
	for _, name := range workspaceList {
		if !present[name] {
			fmt.Fprintf(stderr,
				"factoryctl: allow-listed workspace %q has no folder under %s; nothing will be published for it\n",
				name, *source)
		}
	}

	syncer := factory.Syncer{Namespace: *namespace, Keep: *keep}
	if !*dryRun {
		client, err := kubeClient()
		if err != nil {
			fmt.Fprintf(stderr, "factoryctl sync: %v\n", err)
			return 1
		}
		syncer.Client = client
	}

	result, err := syncer.Sync(context.Background(), tree, *dryRun)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	// The provenance printed is the one written to the snapshot and pointer:
	// the checkout the tree was read from, never a hand-set value.
	if result.Provenance.Known() {
		fmt.Fprintf(stdout, "source %s\n", result.Provenance)
	} else {
		fmt.Fprintf(stdout, "source %s (no git checkout at %s; snapshots record no commit)\n",
			result.Provenance, *source)
	}
	prefix := "wrote"
	if *dryRun {
		prefix = "would write"
	}
	for _, object := range result.Written {
		fmt.Fprintf(stdout, "%s configmap/%s (version %s)\n", prefix, object.Name, object.Version)
	}
	for _, name := range result.Unchanged {
		fmt.Fprintf(stdout, "unchanged configmap/%s\n", name)
	}
	return 0
}

func runBoardView(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("board-view", flag.ContinueOnError)
	flags.SetOutput(stderr)
	project := flags.Int("project", 0, "GitHub project number")
	name := flags.String("name", "", "view name to create or update")
	layoutName := flags.String("layout", "board", "view layout: board, table, or roadmap")
	filter := flags.String("filter", "", "GitHub project filter for the view")
	tokenEnv := flags.String("token-env", "GITHUB_TOKEN", "environment variable holding a project-scoped token")
	dryRun := flags.Bool("dry-run", false, "print the GraphQL operations without calling GitHub")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	if *project <= 0 {
		fmt.Fprintln(stderr, "factoryctl board-view: --project is required")
		return 2
	}
	if strings.TrimSpace(*name) == "" {
		fmt.Fprintln(stderr, "factoryctl board-view: --name is required")
		return 2
	}
	layout, err := boardgithub.ParseViewLayout(*layoutName)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-view: %v\n", err)
		return 2
	}
	if *tokenEnv == "" {
		fmt.Fprintln(stderr, "factoryctl board-view: --token-env is required")
		return 2
	}

	spec := boardgithub.ViewSpec{
		ProjectNumber: *project,
		Name:          *name,
		Layout:        layout,
		Filter:        *filter,
	}
	if *dryRun {
		plan, err := boardgithub.PlanView(spec)
		if err != nil {
			fmt.Fprintf(stderr, "factoryctl board-view: %v\n", err)
			return 2
		}
		fmt.Fprintf(stdout,
			"dry-run: no GitHub request sent; would look up project #%d and a view named %q\n",
			spec.ProjectNumber, spec.Name)
		fmt.Fprintf(stdout, "dry-run: layout %s, filter %q\n", spec.Layout, spec.Filter)
		fmt.Fprintln(stdout, "dry-run: lookup query:")
		fmt.Fprintln(stdout, plan.Lookup)
		fmt.Fprintln(stdout, "dry-run: if no view has that name, create mutation:")
		fmt.Fprintln(stdout, plan.Create)
		if spec.Filter != "" {
			fmt.Fprintln(stdout, "dry-run: then set the filter with this mutation:")
			fmt.Fprintln(stdout, plan.Update)
		}
		fmt.Fprintln(stdout, "dry-run: if a view has that name, update mutation:")
		fmt.Fprintln(stdout, plan.Update)
		return 0
	}

	token := os.Getenv(*tokenEnv)
	if token == "" {
		fmt.Fprintf(stderr, "factoryctl board-view: token environment variable %q is empty\n", *tokenEnv)
		return 1
	}
	// The token is read from the environment and handed to the adapter; it is
	// never printed, including in errors.
	adapter := boardgithub.New(boardgithub.Config{Token: token}, nil)
	view, err := adapter.UpsertView(context.Background(), spec)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl board-view: %v\n", err)
		return 1
	}
	action := "updated"
	if view.Created {
		action = "created"
	}
	fmt.Fprintf(stdout, "view %s (#%d) %s\n", view.ID, view.Number, action)
	return 0
}

func splitList(raw string) []string {
	parts := strings.Split(raw, ",")
	names := make([]string, 0, len(parts))
	for _, part := range parts {
		if name := strings.TrimSpace(part); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// loadFlags holds the platform limits a load applies. They are flags so the
// same findings fail CI and publish; the environment supplies the defaults the
// control plane reads.
type loadFlags struct {
	catalog        *string
	registries     *string
	mcpHosts       *string
	harnessBase    *string
	harnessBasePin *string
	policyTimeout  *int
	policyBudget   *float64
}

// addLoadFlags parses the platform limits the loader applies. The environment
// defaults come from the same config functions the control plane reads, so an
// invalid value fails the command instead of silently using a different limit
// than the platform. A flag still overrides the default.
func addLoadFlags(flags *flag.FlagSet) (*loadFlags, error) {
	// Validate the environment even though the flags carry its raw string:
	// the control plane refuses a malformed value at startup, and CI must not
	// pass with a limit the platform would reject.
	if _, err := config.AllowedImageRegistries(); err != nil {
		return nil, err
	}
	if _, err := config.MCPAllowedHosts(); err != nil {
		return nil, err
	}
	if _, err := config.RuntimeHarnessBase(); err != nil {
		return nil, err
	}
	timeout, err := config.PolicyMaxTimeoutSeconds()
	if err != nil {
		return nil, err
	}
	budget, err := config.PolicyMaxBudgetUSD()
	if err != nil {
		return nil, err
	}
	return &loadFlags{
		catalog: flags.String("catalog", "", "catalogue path (default: <source>/catalog.yaml)"),
		registries: flags.String("allowed-registries", os.Getenv("ALLOWED_IMAGE_REGISTRIES"),
			"comma-separated registry allow-list for runtime.yaml images (default: $ALLOWED_IMAGE_REGISTRIES)"),
		mcpHosts: flags.String("mcp-hosts", os.Getenv("MCP_ALLOWED_HOSTS"),
			"comma-separated MCP endpoint host allow-list (default: $MCP_ALLOWED_HOSTS)"),
		harnessBase: flags.String("harness-base", os.Getenv("RUNTIME_HARNESS_BASE"),
			"platform harness base reference <repository>@sha256:<64 hex> (default: $RUNTIME_HARNESS_BASE)"),
		harnessBasePin: flags.String("harness-base-manifest", "",
			"path to the platform harness base pin file (runtimes/harness-base.yaml) when --harness-base is empty"),
		policyTimeout: flags.Int("policy-max-timeout-seconds", timeout,
			"platform ceiling on a workspace's timeout policy"),
		policyBudget: flags.Float64("policy-max-budget-usd", budget,
			"platform ceiling on a workspace's budget policy"),
	}, nil
}

func (l loadFlags) options(workspaces []string) (factory.LoadOptions, error) {
	return l.optionsWith(factory.HarnessBaseManifestOptions{}, workspaces)
}

func (l loadFlags) optionsWith(manifestOptions factory.HarnessBaseManifestOptions, workspaces []string) (factory.LoadOptions, error) {
	registries, err := parseListFlag("--allowed-registries", *l.registries)
	if err != nil {
		return factory.LoadOptions{}, err
	}
	for _, entry := range registries {
		if err := factory.ValidateRegistryEntry(entry); err != nil {
			return factory.LoadOptions{}, fmt.Errorf("invalid --allowed-registries entry %q: %v", entry, err)
		}
	}
	hosts, err := parseListFlag("--mcp-hosts", *l.mcpHosts)
	if err != nil {
		return factory.LoadOptions{}, err
	}
	harnessBase, err := factory.ResolveHarnessBaseWithOptions(*l.harnessBase, *l.harnessBasePin, manifestOptions)
	if err != nil {
		return factory.LoadOptions{}, err
	}
	return factory.LoadOptions{
		CatalogPath:             *l.catalog,
		Workspaces:              workspaces,
		AllowedRegistries:       registries,
		MCPHosts:                hosts,
		HarnessBase:             harnessBase,
		PolicyMaxTimeoutSeconds: *l.policyTimeout,
		PolicyMaxBudgetUSD:      *l.policyBudget,
	}, nil
}

// parseListFlag applies the control plane's list rules to a flag value: an
// empty string means an empty list, and an empty or whitespace-bearing entry
// is an error rather than being dropped.
func parseListFlag(name, raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value == "" {
			return nil, fmt.Errorf("invalid %s %q: contains an empty entry", name, raw)
		}
		if strings.ContainsAny(value, " \t\r\n") {
			return nil, fmt.Errorf("invalid %s %q: entry %q contains whitespace", name, raw, value)
		}
		values = append(values, value)
	}
	return values, nil
}

// kubeClient prefers in-cluster credentials and falls back to the standard
// kubeconfig, so the command works both in the platform and on a developer's
// machine.
func kubeClient() (kubernetes.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		config, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			loadingRules, &clientcmd.ConfigOverrides{},
		).ClientConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("build Kubernetes client: %w", err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("build Kubernetes client: %w", err)
	}
	return client, nil
}

func count(n int, singular string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %ss", n, singular)
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: factoryctl <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "commands:")
	fmt.Fprintln(w, "  init       scaffold a new configuration repository tree")
	fmt.Fprintln(w, "  validate   validate a factory source tree (workspaces, runtime recipes and pins)")
	fmt.Fprintln(w, "  validate-recipe validate one runtime recipe against the platform harness base")
	fmt.Fprintln(w, "  runtime-pin render or check a reviewed external runtime pin")
	fmt.Fprintln(w, "  runtime-context render the platform Dockerfile and setup.sh for external CI")
	fmt.Fprintln(w, "  sync       publish a validated tree as versioned snapshots and pointers")
	fmt.Fprintln(w, "  board-init create or ensure a GitHub project, its Status options and board view")
	fmt.Fprintln(w, "  board-view create or update a GitHub project view")
	fmt.Fprintln(w, "  ledger     read a card, run, or pull request decision ledger view")
	fmt.Fprintln(w, "  stats      read the factory outcome scoreboard")
	fmt.Fprintln(w, "  runs       list or read stored runs")
	fmt.Fprintln(w, "  token      acquire an OIDC access token with client credentials or a refresh token")
}
