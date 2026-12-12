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
	"strconv"
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	boardgithub "github.com/bolacha/agento/internal/board/github"
	"github.com/bolacha/agento/internal/factory"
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
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "sync":
		return runSync(args[1:], stdout, stderr)
	case "board-view":
		return runBoardView(args[1:], stdout, stderr)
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
	load := addLoadFlags(flags)
	if err := flags.Parse(args); err != nil {
		return 2
	}

	tree, err := factory.Load(*source, load.options(nil))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "factory: %s and %s valid\n",
		count(len(tree.Workspaces), "workspace"), count(tree.AgentCount(), "agent"))
	return 0
}

func runSync(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("sync", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("source", "factory", "factory source tree to publish")
	load := addLoadFlags(flags)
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

	tree, err := factory.Load(*source, load.options(workspaceList))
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
	catalog       *string
	registries    *string
	mcpHosts      *string
	policyTimeout *int
	policyBudget  *float64
}

func addLoadFlags(flags *flag.FlagSet) *loadFlags {
	return &loadFlags{
		catalog: flags.String("catalog", "", "catalogue path (default: <source>/catalog.yaml)"),
		registries: flags.String("allowed-registries", os.Getenv("ALLOWED_IMAGE_REGISTRIES"),
			"comma-separated registry allow-list for runtime.yaml images (default: $ALLOWED_IMAGE_REGISTRIES)"),
		mcpHosts: flags.String("mcp-hosts", os.Getenv("MCP_ALLOWED_HOSTS"),
			"comma-separated MCP endpoint host allow-list (default: $MCP_ALLOWED_HOSTS)"),
		policyTimeout: flags.Int("policy-max-timeout-seconds",
			envInt("POLICY_MAX_TIMEOUT_SECONDS", factory.DefaultPolicyMaxTimeoutSeconds),
			"platform ceiling on a workspace's timeout policy"),
		policyBudget: flags.Float64("policy-max-budget-usd",
			envFloat("POLICY_MAX_BUDGET_USD", factory.DefaultPolicyMaxBudgetUSD),
			"platform ceiling on a workspace's budget policy"),
	}
}

func (l loadFlags) options(workspaces []string) factory.LoadOptions {
	return factory.LoadOptions{
		CatalogPath:             *l.catalog,
		Workspaces:              workspaces,
		AllowedRegistries:       splitList(*l.registries),
		MCPHosts:                splitList(*l.mcpHosts),
		PolicyMaxTimeoutSeconds: *l.policyTimeout,
		PolicyMaxBudgetUSD:      *l.policyBudget,
	}
}

func envInt(name string, def int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return def
	}
	return value
}

func envFloat(name string, def float64) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(name)), 64)
	if err != nil || value <= 0 {
		return def
	}
	return value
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
	fmt.Fprintln(w, "  validate   validate a factory source tree")
	fmt.Fprintln(w, "  sync       publish a validated tree as versioned snapshots and pointers")
	fmt.Fprintln(w, "  board-view create or update a GitHub project view")
}
