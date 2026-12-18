// Command second-repo runs the published, digest-pinned coding-harness image
// with Docker against a fresh, small, non-AgentArch Go repository.
//
// It exercises the real container constraints (uid 65534, read-only root
// filesystem, writable HOME/module cache, no chart mask), the image's module
// proxy path for a dependency that is not in the baked module cache with the
// chart's unchanged egress allow-list, the repository's verify gate, and a
// coding follow-up on the same pull request. A fake harness replaces opencode,
// so no model is called, and a local fake GitHub API replaces github.com.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	defaultHarnessTimeout = "5m"
	repoOwner             = "secondrepo"
	repoName              = "fixture"
	initialRunID          = "11111111-2222-4333-8444-555555555555"
	followUpRunID         = "22222222-3333-4444-8555-666666666666"
	noChangeRunID         = "33333333-4444-4555-8666-777777777777"
	initialCardTitle      = "Add a Subtract helper"
	initialTask           = "Add a Subtract(a, b int) int helper in calc/sub.go."
	followUpCardTitle     = "Address pull request feedback: add Multiply"
	followUpTask          = "Add the Multiply helper requested in the pull request feedback."
	noChangeTask          = "No change is needed; leave the checkout untouched."
)

func main() {
	root := flag.String("root", ".", "repository root containing factory/catalog.yaml and deploy/values.yaml")
	keep := flag.Bool("keep", false, "keep the temporary work directory and print its path")
	image := flag.String("image", "", "override the coding-harness image (default: factory/catalog.yaml bundles.coding.image)")
	proxyImage := flag.String("proxy-image", "", "override the egress-proxy image (default: deploy/values.yaml egressProxy.image)")
	customRuntime := flag.Bool("custom-runtime", false, "run the custom non-Go runtime recipe check (builds a Node.js runtime from the acceptance recipe, activates it through a local-registry pin and the config loader, and drives coding and verify through the dispatcher to Review)")
	prebuiltRuntime := flag.Bool("prebuilt-runtime", false, "run the external/prebuilt runtime proof (factoryctl runtime-context/runtime-pin, local registry, disabled builder/pull-secret/build-API checks, and coding/verify through the dispatcher)")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if err := run(ctx, runConfig{
		root:            *root,
		keep:            *keep,
		image:           *image,
		proxyImage:      *proxyImage,
		customRuntime:   *customRuntime,
		prebuiltRuntime: *prebuiltRuntime,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "second-repo: FAIL: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("second-repo: PASS")
}

type runConfig struct {
	root            string
	keep            bool
	image           string
	proxyImage      string
	customRuntime   bool
	prebuiltRuntime bool
}

type catalog struct {
	Bundles map[string]struct {
		Image string `yaml:"image"`
	} `yaml:"bundles"`
}

type deployValues struct {
	EgressProxy struct {
		Hosts []string `yaml:"hosts"`
		Image struct {
			Repository string `yaml:"repository"`
			Digest     string `yaml:"digest"`
		} `yaml:"image"`
	} `yaml:"egressProxy"`
}

func run(ctx context.Context, opts runConfig) error {
	root, err := filepath.Abs(opts.root)
	if err != nil {
		return err
	}
	if opts.customRuntime {
		return runCustomRuntime(ctx, opts, root)
	}
	if opts.prebuiltRuntime {
		return runPrebuiltRuntime(ctx, opts, root)
	}
	if opts.image == "" {
		image, err := catalogCodingImage(filepath.Join(root, "factory", "catalog.yaml"))
		if err != nil {
			return err
		}
		opts.image = image
	}
	values, err := loadDeployValues(filepath.Join(root, "deploy", "values.yaml"))
	if err != nil {
		return err
	}
	if opts.proxyImage == "" {
		if values.EgressProxy.Image.Repository == "" || values.EgressProxy.Image.Digest == "" {
			return errors.New("deploy/values.yaml has no egressProxy.image repository/digest")
		}
		opts.proxyImage = values.EgressProxy.Image.Repository + "@" + values.EgressProxy.Image.Digest
	}
	for _, required := range []string{"github.com", "api.github.com", "proxy.golang.org", "sum.golang.org"} {
		if !contains(values.EgressProxy.Hosts, required) {
			return fmt.Errorf("deploy/values.yaml egressProxy.hosts is missing %q", required)
		}
	}

	dockerVersion, err := dockerOutput(ctx, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return fmt.Errorf("docker is not available: %w", err)
	}
	fmt.Printf("second-repo: docker %s\n", dockerVersion)
	for _, image := range []string{opts.image, opts.proxyImage} {
		if err := ensureImage(ctx, image); err != nil {
			return err
		}
	}
	fmt.Printf("second-repo: coding image %s\n", opts.image)
	fmt.Printf("second-repo: egress proxy image %s\n", opts.proxyImage)
	fmt.Printf("second-repo: egress allow-list (from deploy/values.yaml): %s\n", strings.Join(values.EgressProxy.Hosts, ", "))

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	// Docker on macOS with Colima shares /Users/<name> by default; a work
	// directory under the user's home is visible to the container on every
	// supported platform.
	cacheParent := filepath.Join(home, ".cache", "agentarch-second-repo-check")
	if err := os.MkdirAll(cacheParent, 0o755); err != nil {
		return fmt.Errorf("create cache parent: %w", err)
	}
	workDir, err := os.MkdirTemp(cacheParent, "run-")
	if err != nil {
		return fmt.Errorf("create work directory: %w", err)
	}
	if !opts.keep {
		defer removeAllWritable(workDir)
	} else {
		fmt.Printf("second-repo: keeping work directory %s\n", workDir)
	}
	if err := os.Chmod(workDir, 0o777); err != nil {
		return err
	}

	image := opts.image
	if err := probeWorkspace(ctx, image, workDir); err != nil {
		return err
	}

	fakeHarness, err := filepath.Abs(filepath.Join(root, "scripts", "acceptance", "second-repo", "fixture", "fake-harness", "opencode"))
	if err != nil {
		return err
	}
	if err := os.Chmod(fakeHarness, 0o755); err != nil {
		return fmt.Errorf("chmod fake harness: %w", err)
	}

	hostGitHome := filepath.Join(workDir, ".host-git-home")
	if err := os.MkdirAll(hostGitHome, 0o700); err != nil {
		return err
	}
	origin, baseCommit, err := buildOrigin(ctx, filepath.Join(root, "scripts", "acceptance", "second-repo", "fixture", "repo"), workDir, hostGitHome)
	if err != nil {
		return err
	}
	fmt.Printf("second-repo: fixture origin %s base %s\n", origin, baseCommit)

	fake, err := startFakeGitHub()
	if err != nil {
		return err
	}
	defer fake.Close()

	network := "secondrepo-" + randomSuffix()
	proxyName := "secondrepo-" + randomSuffix() + "-proxy"
	if err := dockerRunQuiet(ctx, "network", "create", network); err != nil {
		return fmt.Errorf("create docker network: %w", err)
	}
	defer func() {
		_ = dockerRunQuiet(context.Background(), "network", "rm", network)
	}()
	if err := startEgressProxy(ctx, proxyName, network, opts.proxyImage, values.EgressProxy.Hosts, workDir); err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = dockerRunQuiet(cleanupCtx, "rm", "-f", proxyName)
	}()

	runner := &harnessRunner{
		image:       image,
		workDir:     workDir,
		origin:      origin,
		fakeHarness: fakeHarness,
		fake:        fake,
		network:     network,
		hostGitHome: hostGitHome,
	}

	// 1. Initial run from main: works from a fresh origin, passes the gate,
	// downloads go-cmp through the proxy path, and opens one draft pull request.
	initialHome := filepath.Join(workDir, "home-initial")
	stdout, err := runner.runContainer(ctx, containerSpec{
		name:      "secondrepo-" + randomSuffix() + "-initial",
		homeDir:   initialHome,
		runID:     initialRunID,
		cardTitle: initialCardTitle,
		task:      initialTask,
		mode:      "change",
	})
	if err != nil {
		return fmt.Errorf("initial run: %w", err)
	}
	markers, err := parseMarkers(stdout)
	if err != nil {
		return fmt.Errorf("initial run markers: %w\nstdout:\n%s", err, stdout)
	}
	initialBranch := markers.Branch
	if want := "agentarch/run-" + initialRunID; initialBranch != want {
		return fmt.Errorf("initial run branch = %q, want %q", initialBranch, want)
	}
	if markers.Result == "" || markers.PullRequest == "" || markers.HeadCommit == "" {
		return fmt.Errorf("initial run markers incomplete: %+v\nstdout:\n%s", markers, stdout)
	}
	if markers.BaseCommit != baseCommit {
		return fmt.Errorf("initial run base commit = %q, want %q", markers.BaseCommit, baseCommit)
	}
	if err := checkGateOutput("initial run", stdout); err != nil {
		return err
	}
	if markers.PullRequest != fake.prURL(1) {
		return fmt.Errorf("initial run pull request = %q, want fake PR %q", markers.PullRequest, fake.prURL(1))
	}
	checks := []string{
		"initial run: gate passed and draft pull request opened",
		"initial run: commit contains only calc/sub.go",
		"initial run: no chart archives or wrapper commit",
		"initial run: module cache and proxy path used under writable HOME",
		"initial run: uid 65534, read-only root, unmasked baked charts, GOSUMDB on",
	}
	if err := checkRun(runner, runCheck{
		label:      "initial run",
		runID:      initialRunID,
		homeDir:    initialHome,
		branch:     initialBranch,
		base:       baseCommit,
		head:       markers.HeadCommit,
		commitSum:  1,
		diff:       "A\tcalc/sub.go",
		prCount:    1,
		postCount:  1,
		headCount:  1,
		prURL:      fake.prURL(1),
		prTitle:    initialCardTitle,
		prHead:     initialBranch,
		repoChecks: true,
	}); err != nil {
		return fmt.Errorf("initial run assertions: %w", err)
	}
	for _, check := range checks {
		fmt.Printf("second-repo: ok: %s\n", check)
	}

	// 2. Follow-up run: reuses the branch and pull request, fast-forwards one
	// commit containing only the follow-up file.
	followUpHome := filepath.Join(workDir, "home-followup")
	stdout, err = runner.runContainer(ctx, containerSpec{
		name:      "secondrepo-" + randomSuffix() + "-followup",
		homeDir:   followUpHome,
		runID:     followUpRunID,
		branch:    initialBranch,
		feedback:  "Please add a Multiply(a, b int) int helper in calc/mul.go for the existing calc package.",
		cardTitle: followUpCardTitle,
		task:      followUpTask,
		mode:      "change",
	})
	if err != nil {
		return fmt.Errorf("follow-up run: %w", err)
	}
	followMarkers, err := parseMarkers(stdout)
	if err != nil {
		return fmt.Errorf("follow-up run markers: %w\nstdout:\n%s", err, stdout)
	}
	if followMarkers.Branch != initialBranch {
		return fmt.Errorf("follow-up branch = %q, want %q", followMarkers.Branch, initialBranch)
	}
	if followMarkers.PullRequest != fake.prURL(1) {
		return fmt.Errorf("follow-up pull request = %q, want reused %q", followMarkers.PullRequest, fake.prURL(1))
	}
	if followMarkers.HeadCommit == markers.HeadCommit {
		return errors.New("follow-up did not push a new commit")
	}
	if followMarkers.BaseCommit != markers.HeadCommit {
		return fmt.Errorf("follow-up base commit = %q, want previous head %q", followMarkers.BaseCommit, markers.HeadCommit)
	}
	if followMarkers.Result == "" {
		return errors.New("follow-up run has no result marker")
	}
	if err := checkGateOutput("follow-up run", stdout); err != nil {
		return err
	}
	if err := checkRun(runner, runCheck{
		label:      "follow-up run",
		runID:      followUpRunID,
		homeDir:    followUpHome,
		branch:     initialBranch,
		base:       baseCommit,
		head:       followMarkers.HeadCommit,
		commitSum:  2,
		diff:       "A\tcalc/mul.go",
		prevHead:   markers.HeadCommit,
		fullDiff:   "calc/mul.go\ncalc/sub.go",
		prCount:    1,
		postCount:  1,
		headCount:  2,
		prURL:      fake.prURL(1),
		prTitle:    initialCardTitle,
		prHead:     initialBranch,
		repoChecks: true,
	}); err != nil {
		return fmt.Errorf("follow-up run assertions: %w", err)
	}
	fmt.Println("second-repo: ok: follow-up run: fast-forwarded same branch/PR with only calc/mul.go")

	// 3. No-change follow-up: prints the stopped marker, pushes nothing and
	// makes no GitHub call.
	headBeforeNoChange, err := gitLine(ctx, hostGitHome, "--git-dir", origin, "rev-parse", "refs/heads/"+initialBranch)
	if err != nil {
		return err
	}
	requestsBeforeNoChange, pullsBeforeNoChange := fake.snapshot()
	noChangeHome := filepath.Join(workDir, "home-nochange")
	stdout, err = runner.runContainer(ctx, containerSpec{
		name:      "secondrepo-" + randomSuffix() + "-nochange",
		homeDir:   noChangeHome,
		runID:     noChangeRunID,
		branch:    initialBranch,
		feedback:  "The verifier asked for no code change; confirm the existing helper tests still pass.",
		cardTitle: "Address pull request feedback: no change needed",
		task:      noChangeTask,
		mode:      "no_change",
	})
	if err != nil {
		return fmt.Errorf("no-change follow-up run: %w", err)
	}
	noChangeMarkers, err := parseMarkers(stdout)
	if err != nil {
		return fmt.Errorf("no-change markers: %w\nstdout:\n%s", err, stdout)
	}
	if noChangeMarkers.Stopped != "no_change" {
		return fmt.Errorf("no-change follow-up stopped marker = %q, want no_change", noChangeMarkers.Stopped)
	}
	if noChangeMarkers.BaseCommit != headBeforeNoChange {
		return fmt.Errorf("no-change follow-up base commit = %q, want branch head %q", noChangeMarkers.BaseCommit, headBeforeNoChange)
	}
	if err := checkGateOutput("no-change follow-up", stdout); err != nil {
		return err
	}
	if noChangeMarkers.PullRequest != "" {
		return fmt.Errorf("no-change follow-up opened pull request %q", noChangeMarkers.PullRequest)
	}
	requestsAfter, pullsAfter := fake.snapshot()
	if len(requestsAfter) != len(requestsBeforeNoChange) || len(pullsAfter) != len(pullsBeforeNoChange) {
		return fmt.Errorf("no-change follow-up called GitHub: requests %d -> %d, pulls %d -> %d",
			len(requestsBeforeNoChange), len(requestsAfter), len(pullsBeforeNoChange), len(pullsAfter))
	}
	headAfterNoChange, err := gitLine(ctx, hostGitHome, "--git-dir", origin, "rev-parse", "refs/heads/"+initialBranch)
	if err != nil {
		return err
	}
	if headAfterNoChange != headBeforeNoChange {
		return fmt.Errorf("no-change follow-up moved %s from %s to %s", initialBranch, headBeforeNoChange, headAfterNoChange)
	}
	if err := checkDiag(filepath.Join(workDir, "diag-"+noChangeRunID+".txt"), noChangeHome); err != nil {
		return fmt.Errorf("no-change follow-up diagnostics: %w", err)
	}
	if err := checkModuleCache(noChangeHome); err != nil {
		return fmt.Errorf("no-change follow-up module cache: %w", err)
	}
	fmt.Println("second-repo: ok: no-change follow-up: stopped no_change, no push, no GitHub call")

	// The whole run must never touch main.
	mainRef, err := gitLine(ctx, hostGitHome, "--git-dir", origin, "rev-parse", "refs/heads/main")
	if err != nil {
		return err
	}
	if mainRef != baseCommit {
		return fmt.Errorf("main moved from %s to %s", baseCommit, mainRef)
	}
	return nil
}

type harnessRunner struct {
	image       string
	workDir     string
	origin      string
	fakeHarness string
	fake        *fakeGitHub
	network     string
	hostGitHome string
}

type containerSpec struct {
	name      string
	homeDir   string
	runID     string
	branch    string
	feedback  string
	cardTitle string
	task      string
	mode      string
	// Custom-runtime fields. The default Go check leaves these empty and keeps
	// its existing environment and image. Custom runs select the dispatcher
	// role, inject workspace-declared command lists, and point at a fake model
	// gateway instead of the dead host:9 endpoint.
	customCommands bool
	platform       string
	runnerRole     string
	gateCommands   []string
	verifyCommands []string
	instructions   string
	modelBaseURL   string
	envExtra       map[string]string
	workspace      string
	agent          string
	targetRunID    string
	targetCommit   string
	targetPRURL    string
	targetPRNumber string
	targetBase     string
	// runWorkspace, when set, is mounted as /workspace for this run. Custom
	// runs use a fresh directory per run to avoid reusing a checkout or racing
	// with a previous container's teardown; the shared origin is mounted into
	// it so pushes and fetches still reach the same bare repository.
	runWorkspace string
}

type containerResult struct {
	stdout   []byte
	stderr   []byte
	exitCode int
}

func (r *harnessRunner) runContainer(ctx context.Context, spec containerSpec) ([]byte, error) {
	result, err := r.runContainerResult(ctx, spec)
	if err != nil {
		return nil, err
	}
	if result.exitCode == 0 {
		return result.stdout, nil
	}
	return nil, fmt.Errorf("container exited %d\nstdout:\n%s\nstderr:\n%s",
		result.exitCode, result.stdout, result.stderr)
}

func (r *harnessRunner) runContainerResult(ctx context.Context, spec containerSpec) (containerResult, error) {
	if err := os.MkdirAll(spec.homeDir, 0o777); err != nil {
		return containerResult{}, err
	}
	if err := os.Chmod(spec.homeDir, 0o777); err != nil {
		return containerResult{}, err
	}
	workspace := spec.workspace
	if workspace == "" {
		workspace = "secondrepo"
	}
	agent := spec.agent
	if agent == "" {
		agent = "implementation"
	}
	instructions := spec.instructions
	if instructions == "" {
		instructions = "Work in the Go module. Keep the change focused and run make verify."
	}
	modelBaseURL := spec.modelBaseURL
	if modelBaseURL == "" {
		modelBaseURL = "http://host.docker.internal:9/v1"
	}
	env := map[string]string{
		"AGENTARCH_RUN_ID":          spec.runID,
		"AGENTARCH_WORKSPACE":       workspace,
		"AGENTARCH_AGENT":           agent,
		"AGENTARCH_REPOSITORY":      repoOwner + "/" + repoName,
		"AGENTARCH_CARD_TITLE":      spec.cardTitle,
		"AGENTARCH_TASK":            spec.task,
		"AGENTARCH_CARD_URL":        "https://github.com/" + repoOwner + "/" + repoName + "/issues/1",
		"AGENTARCH_INSTRUCTIONS":    instructions,
		"AGENTARCH_MODEL":           "deepseek-flash",
		"OPENAI_BASE_URL":           modelBaseURL,
		"OPENAI_API_KEY":            "secondrepo-fake-key",
		"GIT_TOKEN":                 "secondrepo-fake-token",
		"HOME":                      "/home/agent",
		"AGENTARCH_GITHUB_API":      r.fake.BaseURL(),
		"AGENTARCH_CLONE_URL":       "/workspace/origin.git",
		"AGENTARCH_HARNESS_TIMEOUT": defaultHarnessTimeout,
		"SECOND_REPO_FAKE_MODE":     spec.mode,
		// The chart's egress proxy admits only its allow-list. Keep the fake
		// GitHub and loopback on the direct path.
		"HTTP_PROXY":  "http://egress-proxy:8080",
		"HTTPS_PROXY": "http://egress-proxy:8080",
		"NO_PROXY":    "host.docker.internal,localhost,127.0.0.1",
	}
	if spec.customCommands {
		// Workspace-declared command lists (or an intentionally empty list for
		// a verify run, which the adapter does not send a coding gate to).
		if len(spec.gateCommands) > 0 {
			raw, err := json.Marshal(spec.gateCommands)
			if err != nil {
				return containerResult{}, fmt.Errorf("encode gate commands: %w", err)
			}
			env["AGENTARCH_GATE_COMMANDS"] = string(raw)
		}
		if len(spec.verifyCommands) > 0 {
			raw, err := json.Marshal(spec.verifyCommands)
			if err != nil {
				return containerResult{}, fmt.Errorf("encode verify commands: %w", err)
			}
			env["AGENTARCH_VERIFY_COMMANDS"] = string(raw)
		}
	} else {
		// The fixture's bundled Go gate; the pinned 0.6.0 image still uses its
		// built-in equivalent until a runtime image is built and pinned from
		// the recipe.
		env["AGENTARCH_GATE_COMMANDS"] = `["go build ./...","make verify"]`
		env["AGENTARCH_VERIFY_COMMANDS"] = `["make verify"]`
	}
	if spec.runnerRole != "" {
		env["AGENTARCH_RUNNER_ROLE"] = spec.runnerRole
	}
	if spec.branch != "" {
		env["AGENTARCH_BRANCH"] = spec.branch
	}
	if spec.feedback != "" {
		env["AGENTARCH_FEEDBACK"] = spec.feedback
	}
	if spec.targetRunID != "" {
		env["AGENTARCH_TARGET_RUN_ID"] = spec.targetRunID
	}
	if spec.targetCommit != "" {
		env["AGENTARCH_TARGET_COMMIT"] = spec.targetCommit
	}
	if spec.targetPRURL != "" {
		env["AGENTARCH_TARGET_PR_URL"] = spec.targetPRURL
	}
	if spec.targetPRNumber != "" {
		env["AGENTARCH_TARGET_PR_NUMBER"] = spec.targetPRNumber
	}
	if spec.targetBase != "" {
		env["AGENTARCH_TARGET_BASE_COMMIT"] = spec.targetBase
	}
	for name, value := range spec.envExtra {
		env[name] = value
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)

	args := []string{
		"run", "--rm",
		"--pull=never",
		"--name", spec.name,
		"--network", r.network,
		"--read-only",
		"--user", "65534:65534",
		"--tmpfs", "/tmp:rw,exec,size=256m",
		"--add-host", "host.docker.internal:host-gateway",
	}
	if spec.platform != "" {
		args = append(args, "--platform", spec.platform)
	}
	workspaceSource := r.workDir
	if spec.runWorkspace != "" {
		removeAllWritable(spec.runWorkspace)
		if err := os.MkdirAll(spec.runWorkspace, 0o777); err != nil {
			return containerResult{}, err
		}
		if err := os.Chmod(spec.runWorkspace, 0o777); err != nil {
			return containerResult{}, err
		}
		workspaceSource = spec.runWorkspace
	}
	args = append(args,
		"-v", workspaceSource+":/workspace:rw",
		"-v", spec.homeDir+":/home/agent:rw",
		// The fake harness replaces opencode only; nothing else in the image
		// is masked, including /opt/agentarch/charts.
		"-v", r.fakeHarness+":/usr/local/bin/opencode:ro",
	)
	if spec.runWorkspace != "" {
		args = append(args, "-v", r.workDir+"/origin.git:/workspace/origin.git:rw")
	}
	for _, name := range names {
		args = append(args, "-e", name+"="+env[name])
	}
	args = append(args, r.image)

	runCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "docker", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if runCtx.Err() != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_ = exec.CommandContext(cleanupCtx, "docker", "rm", "-f", spec.name).Run()
		return containerResult{}, fmt.Errorf("container timed out after %s\nstdout:\n%s\nstderr:\n%s",
			runCtx.Err(), stdout.String(), stderr.String())
	}
	if err == nil {
		return containerResult{stdout: stdout.Bytes(), stderr: stderr.Bytes()}, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return containerResult{stdout: stdout.Bytes(), stderr: stderr.Bytes(), exitCode: exitErr.ExitCode()}, nil
	}
	return containerResult{}, fmt.Errorf("docker run: %w", err)
}

type runCheck struct {
	label      string
	runID      string
	homeDir    string
	branch     string
	base       string
	head       string
	commitSum  int
	diff       string
	prevHead   string
	fullDiff   string
	prCount    int
	postCount  int
	headCount  int
	prURL      string
	prTitle    string
	prHead     string
	repoChecks bool
}

func checkRun(r *harnessRunner, c runCheck) error {
	head, err := gitLine(context.Background(), r.hostGitHome, "--git-dir", r.origin, "rev-parse", "refs/heads/"+c.branch)
	if err != nil {
		return err
	}
	if head != c.head {
		return fmt.Errorf("%s: branch head %s, marker head %s", c.label, head, c.head)
	}
	count, err := gitLine(context.Background(), r.hostGitHome, "--git-dir", r.origin, "rev-list", "--count", c.base+".."+c.head)
	if err != nil {
		return err
	}
	if count != strconv.Itoa(c.commitSum) {
		return fmt.Errorf("%s: %s..%s has %s commits, want %d", c.label, c.base, c.head, count, c.commitSum)
	}
	diff, err := gitLine(context.Background(), r.hostGitHome, "--git-dir", r.origin, "diff", "--name-status", c.base, c.head)
	if err != nil {
		return err
	}
	if c.prevHead != "" {
		stepDiff, err := gitLine(context.Background(), r.hostGitHome, "--git-dir", r.origin, "diff", "--name-status", c.prevHead, c.head)
		if err != nil {
			return err
		}
		if stepDiff != c.diff {
			return fmt.Errorf("%s: follow-up change = %q, want %q", c.label, stepDiff, c.diff)
		}
		if _, err := gitOutput(context.Background(), r.hostGitHome, "--git-dir", r.origin, "merge-base", "--is-ancestor", c.prevHead, c.head); err != nil {
			return fmt.Errorf("%s: %s is not an ancestor of %s (not a fast-forward)", c.label, c.prevHead, c.head)
		}
		fullDiff, err := gitLine(context.Background(), r.hostGitHome, "--git-dir", r.origin, "diff", "--name-only", c.base, c.head)
		if err != nil {
			return err
		}
		if fullDiff != c.fullDiff {
			return fmt.Errorf("%s: full PR diff = %q, want %q", c.label, fullDiff, c.fullDiff)
		}
	} else if diff != c.diff {
		return fmt.Errorf("%s: change = %q, want %q", c.label, diff, c.diff)
	}

	tree, err := gitLine(context.Background(), r.hostGitHome, "--git-dir", r.origin, "ls-tree", "-r", "--name-only", c.head)
	if err != nil {
		return err
	}
	for _, path := range strings.Split(strings.TrimSpace(tree), "\n") {
		if path == "" {
			continue
		}
		if strings.HasPrefix(path, "deploy/charts/") || strings.HasSuffix(path, ".tgz") || strings.HasSuffix(path, ".tar.gz") ||
			strings.HasPrefix(path, "ledger/") || strings.HasPrefix(path, ".agents/") || strings.HasPrefix(path, ".factory/") {
			return fmt.Errorf("%s: branch tree contains unexpected path %q", c.label, path)
		}
	}
	if c.repoChecks {
		// The wrapper leaves the checkout on the host bind mount; the baked
		// charts must never have been copied into this non-AgentArch tree.
		if _, err := os.Stat(filepath.Join(r.workDir, "repo", "deploy", "charts")); err == nil {
			return fmt.Errorf("%s: checkout contains deploy/charts", c.label)
		}
	}

	requests, pulls := r.fake.snapshot()
	if len(pulls) != c.prCount {
		return fmt.Errorf("%s: fake GitHub holds %d pull requests, want %d", c.label, len(pulls), c.prCount)
	}
	if pulls[0].URL != c.prURL {
		return fmt.Errorf("%s: pull request URL %q, want %q", c.label, pulls[0].URL, c.prURL)
	}
	if pulls[0].Head != c.prHead {
		return fmt.Errorf("%s: pull request head %q, want %q", c.label, pulls[0].Head, c.prHead)
	}
	if pulls[0].Base != "main" {
		return fmt.Errorf("%s: pull request base %q, want main", c.label, pulls[0].Base)
	}
	if c.prevHead == "" {
		if pulls[0].Title != c.prTitle {
			return fmt.Errorf("%s: pull request title %q, want %q", c.label, pulls[0].Title, c.prTitle)
		}
		if len(requests) != 2 || requests[0].Method != http.MethodGet || requests[1].Method != http.MethodPost {
			return fmt.Errorf("%s: expected one GET and one POST to fake GitHub, got %+v", c.label, requests)
		}
		var body struct {
			Head  string `json:"head"`
			Base  string `json:"base"`
			Title string `json:"title"`
			Draft bool   `json:"draft"`
		}
		if err := json.Unmarshal([]byte(requests[1].Body), &body); err != nil {
			return fmt.Errorf("%s: decode pull request create body: %w", c.label, err)
		}
		if body.Head != c.prHead || body.Base != "main" || body.Title != c.prTitle || !body.Draft {
			return fmt.Errorf("%s: pull request create body = %+v", c.label, body)
		}
	} else {
		posts := 0
		gets := 0
		for _, request := range requests {
			if strings.Contains(request.Path, "/pulls") {
				if request.Method == http.MethodPost {
					posts++
				}
				if request.Method == http.MethodGet {
					gets++
				}
			}
		}
		if posts != c.postCount || gets != c.headCount {
			return fmt.Errorf("%s: fake GitHub calls = %d GET, %d POST; want %d GET, %d POST", c.label, gets, posts, c.headCount, c.postCount)
		}
	}

	if err := checkDiag(filepath.Join(r.workDir, "diag-"+c.runID+".txt"), c.homeDir); err != nil {
		return fmt.Errorf("%s: diagnostics: %w", c.label, err)
	}
	if err := checkModuleCache(c.homeDir); err != nil {
		return fmt.Errorf("%s: module cache: %w", c.label, err)
	}
	return nil
}

// checkGateOutput proves the wrapper's gate actually built and tested the
// fixture module; the wrapper only pushes or reports no_change after it.
func checkGateOutput(label string, stdout []byte) error {
	text := string(stdout)
	if !strings.Contains(text, "go test ./...") {
		return fmt.Errorf("%s: gate output does not show go test ./...", label)
	}
	passed := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "FAIL") {
			return fmt.Errorf("%s: gate output contains a FAIL line: %s", label, line)
		}
		if strings.HasPrefix(line, "ok ") && strings.Contains(line, "example.com/secondrepo/calc") {
			passed = true
		}
	}
	if !passed {
		return fmt.Errorf("%s: gate output does not show the calc package tests passing", label)
	}
	return nil
}

func checkDiag(path, homeDir string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read harness diagnostics %s: %w", path, err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			got[name] = value
		}
	}
	want := map[string]string{
		"uid":              "65534",
		"rootfs":           "readonly",
		"home_writable":    "yes",
		"home":             "/home/agent",
		"gomodcache":       "/home/agent/go/pkg/mod",
		"gocache":          "/home/agent/.cache/go-build",
		"goproxy":          "file:///opt/agentarch/gomodcache/cache/download,https://proxy.golang.org|direct",
		"gosumdb":          "sum.golang.org",
		"baked_has_go_cmp": "no",
		"git_token_set":    "no",
	}
	for name, value := range want {
		if got[name] != value {
			return fmt.Errorf("%s = %q, want %q (diagnostics: %v)", name, got[name], value, got)
		}
	}
	charts, err := strconv.Atoi(got["charts_tgz"])
	if err != nil || charts <= 0 {
		return fmt.Errorf("charts_tgz = %q, want the unmasked baked chart archives to be visible", got["charts_tgz"])
	}
	// The writable HOME is the container's own volume, not the host path name.
	if _, err := os.Stat(filepath.Join(homeDir, ".home-probe")); err != nil {
		return fmt.Errorf("HOME probe was not written under the mounted home: %w", err)
	}
	return nil
}

// checkModuleCache proves the dependency absent from the baked seed was
// downloaded into the per-run cache under the writable HOME and written to
// disk by the gate.
func checkModuleCache(homeDir string) error {
	zip := filepath.Join(homeDir, "go", "pkg", "mod", "cache", "download", "github.com", "google", "go-cmp", "@v", "v0.7.0.zip")
	info, err := os.Stat(zip)
	if err != nil {
		return fmt.Errorf("go-cmp was not downloaded into the per-run module cache: %w", err)
	}
	if info.Size() == 0 {
		return errors.New("go-cmp module zip is empty")
	}
	extracted := filepath.Join(homeDir, "go", "pkg", "mod", "github.com", "google", "go-cmp@v0.7.0")
	if info, err := os.Stat(extracted); err != nil || !info.IsDir() {
		return fmt.Errorf("go-cmp was not extracted into the per-run module cache: %v", err)
	}
	return nil
}

func probeWorkspace(ctx context.Context, image, workDir string) error {
	marker := filepath.Join(workDir, ".secondrepo-probe")
	token := "secondrepo-" + randomSuffix()
	if err := os.WriteFile(marker, []byte(token+"\n"), 0o644); err != nil {
		return fmt.Errorf("write workspace probe: %w", err)
	}
	defer os.Remove(marker)
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, "docker", "run", "--rm", "--pull=never", "--network", "none",
		"--entrypoint", "/bin/cat", "-v", workDir+":/workspace:ro", image, "/workspace/.secondrepo-probe").CombinedOutput()
	if err != nil {
		return fmt.Errorf("work directory %s is not visible inside Docker (on macOS Colima use a path under the user's home): %v: %s", workDir, err, strings.TrimSpace(string(out)))
	}
	got := strings.TrimSpace(string(out))
	// Docker prints a platform-mismatch warning on stderr when an amd64 image
	// runs on an arm64 host; it is not part of the probe's output.
	if idx := strings.LastIndex(got, "\n"); idx >= 0 && strings.HasPrefix(got, "WARNING:") {
		got = strings.TrimSpace(got[idx+1:])
	}
	if got != token {
		return fmt.Errorf("work directory %s probe read %q, want %q", workDir, got, token)
	}
	return nil
}

func catalogCodingImage(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read catalog: %w", err)
	}
	var parsed catalog
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("parse catalog %s: %w", path, err)
	}
	bundle, ok := parsed.Bundles["coding"]
	if !ok || strings.TrimSpace(bundle.Image) == "" {
		return "", fmt.Errorf("%s has no bundles.coding.image", path)
	}
	return bundle.Image, nil
}

func loadDeployValues(path string) (deployValues, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return deployValues{}, fmt.Errorf("read deploy values: %w", err)
	}
	var parsed deployValues
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return deployValues{}, fmt.Errorf("parse deploy values %s: %w", path, err)
	}
	if len(parsed.EgressProxy.Hosts) == 0 {
		return deployValues{}, fmt.Errorf("%s has no egressProxy.hosts", path)
	}
	return parsed, nil
}

func ensureImage(ctx context.Context, image string) error {
	inspectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := exec.CommandContext(inspectCtx, "docker", "image", "inspect", image, "--format", "{{.Id}}").Run(); err == nil {
		return nil
	}
	fmt.Printf("second-repo: pulling %s\n", image)
	pullCtx, pullCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer pullCancel()
	cmd := exec.CommandContext(pullCtx, "docker", "pull", image)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	return nil
}

func startEgressProxy(ctx context.Context, name, network, image string, hosts []string, workDir string) error {
	hostsFile := filepath.Join(workDir, "egress-hosts.txt")
	var content strings.Builder
	content.WriteString("# Rendered from deploy/values.yaml egressProxy.hosts\n")
	for _, host := range hosts {
		content.WriteString(host + "\n")
	}
	if err := os.WriteFile(hostsFile, []byte(content.String()), 0o644); err != nil {
		return err
	}
	args := []string{
		"run", "-d", "--rm",
		"--pull=never",
		"--name", name,
		"--network", network,
		"--network-alias", "egress-proxy",
		"--read-only",
		"--user", "65534:65534",
		"-e", "EGRESS_PROXY_HOSTS_FILE=/etc/egress-proxy/hosts.txt",
		"-v", hostsFile + ":/etc/egress-proxy/hosts.txt:ro",
		"-p", "127.0.0.1::8080",
		image,
	}
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("start egress proxy: %w: %s", err, strings.TrimSpace(string(out)))
	}
	portOut, err := dockerOutput(ctx, "port", name, "8080/tcp")
	if err != nil {
		return fmt.Errorf("read egress proxy port: %w", err)
	}
	addr := strings.TrimSpace(strings.Split(portOut, "\n")[0])
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(20 * time.Second)
	for {
		response, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				fmt.Printf("second-repo: egress proxy %s healthy on %s\n", name, addr)
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("egress proxy %s did not become healthy at %s", name, addr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func dockerOutput(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func dockerRunQuiet(ctx context.Context, args ...string) error {
	_, err := dockerOutput(ctx, args...)
	return err
}

func randomSuffix() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(raw[:])
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func gitLine(ctx context.Context, gitHome string, args ...string) (string, error) {
	out, err := gitOutput(ctx, gitHome, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitOutput(ctx context.Context, gitHome string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = fixtureGitEnv(os.Environ(), gitHome)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func buildOrigin(ctx context.Context, templateDir, workDir, gitHome string) (string, string, error) {
	seed := filepath.Join(workDir, "seed")
	origin := filepath.Join(workDir, "origin.git")
	if err := copyTree(templateDir, seed); err != nil {
		return "", "", fmt.Errorf("copy fixture template: %w", err)
	}
	run := func(dir string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = fixtureGitEnv(os.Environ(), gitHome)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
		}
		return out.String(), nil
	}
	if _, err := run(seed, "init", "-q", "-b", "main"); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "add", "-A"); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false", "commit", "-q", "-m", "secondrepo fixture base"); err != nil {
		return "", "", err
	}
	head, err := run(seed, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	base := strings.TrimSpace(head)
	if _, err := run(workDir, "init", "--bare", "-q", "-b", "main", origin); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "remote", "add", "origin", origin); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "push", "-q", "origin", "main"); err != nil {
		return "", "", err
	}
	if err := os.RemoveAll(seed); err != nil {
		return "", "", err
	}
	if err := chmodTree(origin, 0o777); err != nil {
		return "", "", err
	}
	return origin, base, nil
}

func fixtureGitEnv(base []string, home string) []string {
	env := make([]string, 0, len(base)+12)
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "GIT_") && name != "GIT_CONFIG_NOSYSTEM" {
			continue
		}
		if name == "HOME" {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+home,
		"GIT_AUTHOR_NAME=Second Repo Fixture",
		"GIT_AUTHOR_EMAIL=fixture@example.com",
		"GIT_AUTHOR_DATE=2026-12-02T00:00:00Z",
		"GIT_COMMITTER_NAME=Second Repo Fixture",
		"GIT_COMMITTER_EMAIL=fixture@example.com",
		"GIT_COMMITTER_DATE=2026-12-02T00:00:00Z",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture contains non-regular file %s", rel)
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(filepath.Join(dst, rel), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(output, input); err != nil {
			output.Close()
			return err
		}
		return output.Close()
	})
}

// removeAllWritable removes a work directory whose Go module cache contains
// read-only directories created by the container's uid 65534. The host user
// cannot unlink entries inside a 0555 directory until it is made writable.
func removeAllWritable(root string) {
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			_ = os.Chmod(path, 0o777)
		}
		return nil
	})
	_ = os.RemoveAll(root)
}

func chmodTree(root string, mode os.FileMode) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Type().IsRegular() {
			return os.Chmod(path, mode)
		}
		return nil
	})
}

type markers struct {
	Result               string
	PullRequest          string
	Branch               string
	BaseCommit           string
	HeadCommit           string
	Stopped              string
	Outcome              string
	Verification         string
	VerificationFindings string
}

func parseMarkers(stdout []byte) (markers, error) {
	lines := strings.Split(string(stdout), "\n")
	begin, end, nonce := -1, -1, ""
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "agentarch-run: markers-begin ") {
			begin = i
			nonce = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: markers-begin "))
			end = -1
		} else if begin >= 0 && strings.HasPrefix(line, "agentarch-run: markers-end ") &&
			strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: markers-end ")) == nonce {
			end = i
		}
	}
	if begin < 0 || end < 0 {
		return markers{}, errors.New("no complete marker frame")
	}
	var m markers
	for _, line := range lines[begin+1 : end] {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "agentarch-run: result "):
			m.Result = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: result "))
		case strings.HasPrefix(line, "agentarch-run: pull-request "):
			m.PullRequest = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: pull-request "))
		case strings.HasPrefix(line, "agentarch-run: branch "):
			m.Branch = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: branch "))
		case strings.HasPrefix(line, "agentarch-run: base-commit "):
			m.BaseCommit = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: base-commit "))
		case strings.HasPrefix(line, "agentarch-run: head-commit "):
			m.HeadCommit = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: head-commit "))
		case strings.HasPrefix(line, "agentarch-run: stopped "):
			m.Stopped = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: stopped "))
		case strings.HasPrefix(line, "agentarch-run: outcome "):
			m.Outcome = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: outcome "))
		case line == "agentarch-run: verification-pass":
			m.Verification = "pass"
		case line == "agentarch-run: verification-fail":
			m.Verification = "fail"
		case strings.HasPrefix(line, "agentarch-run: verification-findings "):
			m.VerificationFindings = strings.TrimSpace(strings.TrimPrefix(line, "agentarch-run: verification-findings "))
		}
	}
	return m, nil
}

type ghRequest struct {
	Method string
	Path   string
	Body   string
}

type prRecord struct {
	URL    string
	Number int
	Head   string
	Base   string
	Title  string
	Body   string
	Draft  bool
}

type fakeGitHub struct {
	listener net.Listener
	server   *http.Server
	host     string
	mu       sync.Mutex
	requests []ghRequest
	pulls    []prRecord
}

func startFakeGitHub() (*fakeGitHub, error) {
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, fmt.Errorf("listen for fake GitHub: %w", err)
	}
	f := &fakeGitHub{listener: listener, host: "host.docker.internal"}
	f.server = &http.Server{
		Handler:           http.HandlerFunc(f.handle),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = f.server.Serve(listener) }()
	return f, nil
}

func (f *fakeGitHub) BaseURL() string {
	return "http://" + net.JoinHostPort(f.host, strconv.Itoa(f.listener.Addr().(*net.TCPAddr).Port))
}

func (f *fakeGitHub) prURL(number int) string {
	return fmt.Sprintf("https://github.com/%s/%s/pull/%d", repoOwner, repoName, number)
}

func (f *fakeGitHub) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := f.server.Shutdown(ctx)
	if closeErr := f.listener.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (f *fakeGitHub) snapshot() ([]ghRequest, []prRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ghRequest{}, f.requests...), append([]prRecord{}, f.pulls...)
}

func (f *fakeGitHub) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	f.mu.Lock()
	f.requests = append(f.requests, ghRequest{Method: r.Method, Path: r.URL.RequestURI(), Body: string(body)})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
		head := r.URL.Query().Get("head")
		f.mu.Lock()
		matches := make([]map[string]any, 0, len(f.pulls))
		for _, pull := range f.pulls {
			if head == repoOwner+":"+pull.Head {
				matches = append(matches, map[string]any{
					"html_url": pull.URL,
					"number":   pull.Number,
					"draft":    pull.Draft,
				})
			}
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(matches)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
		var payload struct {
			Title string `json:"title"`
			Head  string `json:"head"`
			Base  string `json:"base"`
			Body  string `json:"body"`
			Draft bool   `json:"draft"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, "invalid pull request body", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		number := len(f.pulls) + 1
		pull := prRecord{
			URL:    f.prURL(number),
			Number: number,
			Head:   payload.Head,
			Base:   payload.Base,
			Title:  payload.Title,
			Body:   payload.Body,
			Draft:  payload.Draft,
		}
		f.pulls = append(f.pulls, pull)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"html_url": pull.URL,
			"number":   pull.Number,
			"draft":    pull.Draft,
		})
	default:
		http.NotFound(w, r)
	}
}
