// Command golden-eval validates the golden-set fixtures, runs the local
// evaluation harness, builds blind-grading packets and reports the graded
// result. It never calls a model during dry-run, blinded or report.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/scripts/acceptance/golden/eval"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	command := os.Args[1]
	args := os.Args[2:]
	var err error
	switch command {
	case "dry-run":
		err = cmdDryRun(args)
	case "validate":
		err = cmdValidate(args)
	case "run":
		err = cmdRun(args)
	case "blinded":
		err = cmdBlinded(args)
	case "report":
		err = cmdReport(args)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "golden-eval: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: golden-eval <dry-run|validate|run|blinded|report> [flags]")
	fmt.Fprintln(os.Stderr, "  approved 6-run pilot: golden-eval run --out <dir> --cards G-07,G-19 --repetitions 1")
}

func defaultRoot() string {
	return "scripts/acceptance/golden"
}

func cmdDryRun(args []string) error {
	flags := flag.NewFlagSet("dry-run", flag.ContinueOnError)
	root := flags.String("root", defaultRoot(), "golden directory containing manifest.yaml")
	checkRuntime := flags.Bool("check-runtime", true, "check Docker, dev/.env.local and local LiteLLM")
	strict := flags.Bool("strict", false, "exit non-zero when a runtime prerequisite is a blocker")
	if err := flags.Parse(args); err != nil {
		return err
	}
	report, err := eval.RunDryRun(context.Background(), *root, *checkRuntime)
	if err != nil {
		return err
	}
	eval.PrintDryRun(os.Stdout, report)
	if *strict {
		for _, item := range report.Prerequisites {
			if !item.OK {
				return fmt.Errorf("prerequisite blocker: %s: %s", item.Name, item.Detail)
			}
		}
	}
	return nil
}

func cmdValidate(args []string) error {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	root := flags.String("root", defaultRoot(), "golden directory containing manifest.yaml")
	if err := flags.Parse(args); err != nil {
		return err
	}
	bundle, err := eval.LoadBundle(*root)
	if err != nil {
		return err
	}
	plan, err := bundle.Expand()
	if err != nil {
		return err
	}
	fmt.Printf("valid: %d cards, %d lessons on/negative, %d runs (%d train, %d held-out)\n",
		len(bundle.Cards), len(bundle.Lessons["on"]), plan.Counts.TotalRuns, plan.Counts.TrainRuns, plan.Counts.HeldOutRuns)
	return nil
}

func cmdRun(args []string) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	root := flags.String("root", defaultRoot(), "golden directory containing manifest.yaml")
	out := flags.String("out", "", "output directory for run records and artifacts")
	cards := flags.String("cards", "", "comma-separated card ids to include (approved pilot: G-07,G-19 with --repetitions 1)")
	repetitions := flags.Int("repetitions", 0, "limit to the first N repetitions (approved pilot uses 1; 0 uses the manifest)")
	maxRuns := flags.Int("max-runs", 0, "limit the number of runs (0 uses the filtered plan)")
	force := flags.Bool("force", false, "rerun records that already exist")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*out) == "" {
		return fmt.Errorf("--out is required")
	}
	bundle, err := eval.LoadBundle(*root)
	if err != nil {
		return err
	}
	plan, err := bundle.Expand()
	if err != nil {
		return err
	}
	var cardIDs []string
	if strings.TrimSpace(*cards) != "" {
		for _, id := range strings.Split(*cards, ",") {
			cardIDs = append(cardIDs, strings.TrimSpace(id))
		}
	}
	runs := eval.FilterPlan(plan, cardIDs, *repetitions, *maxRuns)
	if len(runs) == 0 {
		return fmt.Errorf("no runs match the filter")
	}
	masterKey := os.Getenv("LITELLM_MASTER_KEY")
	if strings.TrimSpace(masterKey) == "" {
		return fmt.Errorf("LITELLM_MASTER_KEY is not set; load dev/.env.local before a model run")
	}
	keys, err := eval.NewLiteLLM(bundle.Manifest.Runtime.LiteLLMAdminURL, masterKey)
	if err != nil {
		return err
	}
	if err := preflightImage(bundle.Manifest.Image); err != nil {
		return err
	}
	runner := &eval.Runner{
		Bundle: bundle, OutputDir: *out,
		Runtime: eval.DockerRuntime{DockerBin: "docker"},
		Keys:    keys, Force: *force,
	}
	summary, err := runner.Execute(context.Background(), runs)
	if err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(summary, "", "  ")
	fmt.Println(string(raw))
	return nil
}

func preflightImage(image string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "image", "inspect", image, "--format", "{{.Id}}").CombinedOutput(); err != nil {
		return fmt.Errorf("pinned coding-harness image is not present locally: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func cmdBlinded(args []string) error {
	flags := flag.NewFlagSet("blinded", flag.ContinueOnError)
	root := flags.String("root", defaultRoot(), "golden directory containing manifest.yaml")
	sweep := flags.String("sweep", "", "sweep output directory containing runs/")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*sweep) == "" {
		return fmt.Errorf("--sweep is required")
	}
	bundle, err := eval.LoadBundle(*root)
	if err != nil {
		return err
	}
	summary, err := eval.GenerateBlindPacket(bundle, *sweep)
	if err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(summary, "", "  ")
	fmt.Println(string(raw))
	return nil
}

func cmdReport(args []string) error {
	flags := flag.NewFlagSet("report", flag.ContinueOnError)
	root := flags.String("root", defaultRoot(), "golden directory containing manifest.yaml")
	sweep := flags.String("sweep", "", "sweep output directory containing runs/, sealed/ and grading/")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*sweep) == "" {
		return fmt.Errorf("--sweep is required")
	}
	bundle, err := eval.LoadBundle(*root)
	if err != nil {
		return err
	}
	report, err := eval.ComputeReport(bundle, *sweep)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*sweep, "report.json"), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	markdown := eval.FormatReportMarkdown(report)
	if err := os.WriteFile(filepath.Join(*sweep, "report.md"), []byte(markdown), 0o644); err != nil {
		return err
	}
	fmt.Print(markdown)
	return nil
}
