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
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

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
	catalog := flags.String("catalog", "", "catalogue path (default: <source>/catalog.yaml)")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	tree, err := factory.Load(*source, factory.LoadOptions{CatalogPath: *catalog})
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
	catalog := flags.String("catalog", "", "catalogue path (default: <source>/catalog.yaml)")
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

	tree, err := factory.Load(*source, factory.LoadOptions{
		CatalogPath: *catalog,
		Workspaces:  workspaceList,
	})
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
}
