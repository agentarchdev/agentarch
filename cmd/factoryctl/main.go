// Command factoryctl validates a team-owned factory source tree.
//
// `validate` is the same loader CI and the platform run. It names the file and
// the field of every finding and exits non-zero when any is present, so a pull
// request fails before an invalid definition can become a snapshot.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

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
}
