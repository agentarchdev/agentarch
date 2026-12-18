package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

const (
	customRuntimeName       = "node-workbench"
	customInitialRunID      = "44444444-2222-4333-8444-555555555555"
	customNoChangeRunID     = "55555555-3333-4444-8555-666666666666"
	customGateFailRunID     = "66666666-4444-4555-8666-777777777777"
	customVerifyRunID       = "77777777-5555-4666-8777-888888888888"
	customVerifyFailRunID   = "88888888-6666-4777-8888-999999999999"
	customCardTitle         = "Add a Subtract helper"
	customTask              = "Add a Subtract(a, b) helper in src/sub.js with a matching test in test/sub.test.js."
	customModelReview       = "custom runtime acceptance review: no issues found"
	customRecipePath        = "runtimes/" + customRuntimeName + ".yaml"
	customPinPath           = "runtimes/pins/" + customRuntimeName + ".yaml"
	customRuntimeDir        = "scripts/acceptance/second-repo/fixture/custom-runtime"
	customFixtureRecipePath = customRuntimeDir + "/recipe.yaml"
	customFixtureWorkspace  = customRuntimeDir + "/workspace"
	customFixtureRepo       = customRuntimeDir + "/repo"
	customFixtureHarness    = customRuntimeDir + "/fake-harness/opencode"
)

// customScenario holds the resolved configuration and fixtures for the custom
// runtime check.
type customScenario struct {
	root          string
	workDir       string
	hostGitHome   string
	manifest      factory.HarnessBaseManifest
	recipeRaw     []byte
	recipe        factory.Recipe
	recipeDigest  string
	imageRef      string
	imageID       string
	registryHost  string
	registryName  string
	localTag      string
	prebuilt      bool
	proxyImage    string
	egressHosts   []string
	origin        string
	baseCommit    string
	fake          *fakeGitHub
	fakeModel     *fakeModelGateway
	network       string
	runner        *harnessRunner
	snapshots     map[string]factory.Snapshot
	workspaces    map[string]factory.Workspace
	fakeHarness   string
	codingHead    string
	initialBranch string
}

func (s *customScenario) allowedRegistry() string {
	if s.prebuilt {
		return prebuiltAllowedRegistry(s.registryHost)
	}
	return s.registryHost
}

func runCustomRuntime(ctx context.Context, opts runConfig, root string) error {
	if opts.image != "" {
		return errors.New("--image cannot be combined with --custom-runtime: the custom runtime image is built from the acceptance recipe")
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

	manifest, err := factory.LoadHarnessBaseManifest(filepath.Join(root, "runtimes", "harness-base.yaml"))
	if err != nil {
		return fmt.Errorf("load platform harness base manifest: %w", err)
	}
	recipeRaw, err := os.ReadFile(filepath.Join(root, customFixtureRecipePath))
	if err != nil {
		return fmt.Errorf("read custom runtime recipe fixture: %w", err)
	}
	recipe, failure := runtimebuild.ValidateRecipeBytes(customRecipePath, customRuntimeName, recipeRaw, manifest.Reference())
	if failure != nil {
		return fmt.Errorf("custom runtime recipe is invalid: %s/%s: %s", failure.Stage, failure.Reason, failure.Message)
	}
	recipeDigest := factory.RecipeDigest(recipeRaw)

	dockerVersion, err := dockerOutput(ctx, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return fmt.Errorf("docker is not available: %w", err)
	}
	fmt.Printf("second-repo custom-runtime: docker %s\n", dockerVersion)
	for _, image := range []string{manifest.Reference(), opts.proxyImage, "registry:2"} {
		if err := ensureImage(ctx, image); err != nil {
			return err
		}
	}
	fmt.Printf("second-repo custom-runtime: recipe %s base %s digest %s\n",
		recipe.Name, manifest.Reference(), recipeDigest)

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	cacheParent := filepath.Join(home, ".cache", "agentarch-second-repo-custom-check")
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
		fmt.Printf("second-repo custom-runtime: keeping work directory %s\n", workDir)
	}
	if err := os.Chmod(workDir, 0o777); err != nil {
		return err
	}

	scenario := &customScenario{
		root:         root,
		workDir:      workDir,
		manifest:     manifest,
		recipeRaw:    recipeRaw,
		recipe:       recipe,
		recipeDigest: recipeDigest,
		proxyImage:   opts.proxyImage,
		egressHosts:  values.EgressProxy.Hosts,
		snapshots:    map[string]factory.Snapshot{},
		workspaces:   map[string]factory.Workspace{},
	}
	scenario.fakeHarness, err = filepath.Abs(filepath.Join(root, customFixtureHarness))
	if err != nil {
		return err
	}
	if err := os.Chmod(scenario.fakeHarness, 0o755); err != nil {
		return fmt.Errorf("chmod custom fake harness: %w", err)
	}

	// Build the runtime image from the validated recipe using the platform's
	// generated Dockerfile and setup script, then push it to a local registry
	// so the pin is a real digest-pinned image the loader can activate.
	if err := scenario.buildRuntimeImage(ctx); err != nil {
		return err
	}
	defer scenario.cleanupRegistry()
	fmt.Printf("second-repo custom-runtime: built image %s (%s) from fixture %s (pin path %s)\n",
		scenario.imageRef, scenario.imageID, customFixtureRecipePath, customRecipePath)
	if err := scenario.assertImageContract(ctx); err != nil {
		return err
	}
	if err := scenario.materializeAndLoadConfig(ctx); err != nil {
		return err
	}
	if err := scenario.assertDispatcherAndToolchain(ctx); err != nil {
		return err
	}

	// Fixture repository, origins and fake services.
	scenario.hostGitHome = filepath.Join(workDir, ".host-git-home")
	if err := os.MkdirAll(scenario.hostGitHome, 0o700); err != nil {
		return err
	}
	scenario.origin, scenario.baseCommit, err = buildOrigin(ctx, filepath.Join(root, customFixtureRepo), workDir, scenario.hostGitHome)
	if err != nil {
		return err
	}
	fmt.Printf("second-repo custom-runtime: fixture origin %s base %s\n", scenario.origin, scenario.baseCommit)

	scenario.fake, err = startFakeGitHub()
	if err != nil {
		return err
	}
	defer scenario.fake.Close()
	scenario.fakeModel, err = startFakeModelGateway(customModelReview)
	if err != nil {
		return err
	}
	defer scenario.fakeModel.Close()

	scenario.network = "secondrepo-custom-" + randomSuffix()
	proxyName := "secondrepo-custom-" + randomSuffix() + "-proxy"
	if err := dockerRunQuiet(ctx, "network", "create", scenario.network); err != nil {
		return fmt.Errorf("create docker network: %w", err)
	}
	defer func() { _ = dockerRunQuiet(context.Background(), "network", "rm", scenario.network) }()
	if err := startEgressProxy(ctx, proxyName, scenario.network, scenario.proxyImage, scenario.egressHosts, workDir); err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = dockerRunQuiet(cleanupCtx, "rm", "-f", proxyName)
	}()
	if err := probeWorkspace(ctx, scenario.imageRef, workDir); err != nil {
		return err
	}

	scenario.runner = &harnessRunner{
		image:       scenario.imageRef,
		workDir:     workDir,
		origin:      scenario.origin,
		fakeHarness: scenario.fakeHarness,
		fake:        scenario.fake,
		network:     scenario.network,
		hostGitHome: scenario.hostGitHome,
	}

	if err := scenario.runScenarios(ctx); err != nil {
		return err
	}
	return nil
}

func (s *customScenario) buildRuntimeImage(ctx context.Context) error {
	contextDir := filepath.Join(s.workDir, "build-context")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return err
	}
	dockerfile := runtimebuild.GenerateDockerfile(s.recipe, runtimebuild.BaseRef{
		Image: s.manifest.Repository, Digest: s.manifest.Digest,
	}, s.recipeDigest, "local-acceptance")
	setup := runtimebuild.GenerateSetupScript(s.recipe)
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(contextDir, "setup.sh"), []byte(setup), 0o644); err != nil {
		return err
	}
	localTag := "agentarch-runtime-" + customRuntimeName + ":local-" + randomSuffix()
	args := []string{
		"build", "--platform", "linux/amd64",
		"--file", filepath.Join(contextDir, "Dockerfile"),
		"--tag", localTag,
		contextDir,
	}
	buildCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(buildCtx, "docker", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("build custom runtime image: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	id, err := dockerOutput(ctx, "image", "inspect", localTag, "--format", "{{.Id}}")
	if err != nil {
		return err
	}
	s.imageID = strings.TrimSpace(id)

	// Start an ephemeral local registry and push the built image so the pin
	// records a real digest of the recipe-built image.
	registryName := "secondrepo-custom-" + randomSuffix() + "-registry"
	if err := dockerRunQuiet(ctx, "run", "-d", "--rm", "--name", registryName,
		"-p", "127.0.0.1::5000", "registry:2"); err != nil {
		return fmt.Errorf("start local registry: %w", err)
	}
	// The registry must be removed after all container runs; deferring here
	// would tear it down before the caller uses imageRef. The caller defers a
	// cleanup through s.cleanupRegistry, set below.
	s.registryName = registryName
	portOut, err := dockerOutput(ctx, "port", registryName, "5000/tcp")
	if err != nil {
		return fmt.Errorf("read local registry port: %w", err)
	}
	addr := strings.TrimSpace(strings.Split(portOut, "\n")[0])
	s.registryHost = strings.TrimPrefix(addr, "http://")
	remoteTag := s.registryHost + "/agentarch/" + customRuntimeName + ":local"
	if err := dockerRunQuiet(ctx, "tag", localTag, remoteTag); err != nil {
		return err
	}
	pushCtx, pushCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer pushCancel()
	if out, err := exec.CommandContext(pushCtx, "docker", "push", remoteTag).CombinedOutput(); err != nil {
		return fmt.Errorf("push custom runtime image to local registry: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	digestsOut, err := dockerOutput(ctx, "image", "inspect", remoteTag, "--format", "{{json .RepoDigests}}")
	if err != nil {
		return err
	}
	var digests []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(digestsOut)), &digests); err != nil {
		return fmt.Errorf("decode pushed image digests: %w", err)
	}
	prefix := s.registryHost + "/agentarch/" + customRuntimeName + "@sha256:"
	for _, ref := range digests {
		if strings.HasPrefix(ref, prefix) {
			s.imageRef = ref
			break
		}
	}
	if s.imageRef == "" {
		return fmt.Errorf("pushed image has no digest reference with prefix %q: %v", prefix, digests)
	}
	return nil
}

// registryName is set by buildRuntimeImage and removed by the caller's
// cleanup so imageRef stays available to every container run.
func (s *customScenario) cleanupRegistry() {
	if s.registryName != "" {
		_ = dockerRunQuiet(context.Background(), "rm", "-f", s.registryName)
	}
}

func (s *customScenario) assertImageContract(ctx context.Context) error {
	arch, err := dockerOutput(ctx, "image", "inspect", s.imageID, "--format", "{{.Architecture}}")
	if err != nil {
		return err
	}
	if got := strings.TrimSpace(arch); got != "amd64" {
		return fmt.Errorf("custom runtime image architecture = %q, want amd64 (recipe declares linux/amd64)", got)
	}
	user, err := dockerOutput(ctx, "image", "inspect", s.imageID, "--format", "{{.Config.User}}")
	if err != nil {
		return err
	}
	if got := strings.TrimSpace(user); got != "65534" && got != "65534:65534" {
		return fmt.Errorf("custom runtime image USER = %q, want 65534", got)
	}
	entrypoint, err := dockerOutput(ctx, "image", "inspect", s.imageID, "--format", "{{json .Config.Entrypoint}}")
	if err != nil {
		return err
	}
	if !strings.Contains(entrypoint, "agentarch-dispatcher") {
		return fmt.Errorf("custom runtime image entrypoint = %s, want the platform dispatcher", strings.TrimSpace(entrypoint))
	}
	fmt.Printf("second-repo custom-runtime: ok: image contract: linux/amd64, USER %s, dispatcher entrypoint %s\n",
		strings.TrimSpace(user), strings.TrimSpace(entrypoint))
	return nil
}

// materializeCustomRuntimeConfig writes the fixture workspace tree plus the
// validated recipe and a matching pin into repoDir. fixtureRoot is the
// custom-runtime fixture directory (the one holding recipe.yaml, workspace/
// and repo/). It is shared by the live check and the Docker-free unit test.
func materializeCustomRuntimeConfig(repoDir, fixtureRoot string, recipeRaw []byte, recipe factory.Recipe,
	recipeDigest, baseRef, imageRef string) error {
	if err := copyTree(filepath.Join(fixtureRoot, "workspace"), repoDir); err != nil {
		return fmt.Errorf("copy custom workspace fixture: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "runtimes", "pins"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(repoDir, customRecipePath), recipeRaw, 0o644); err != nil {
		return err
	}
	pin, err := runtimebuild.RenderPin(runtimebuild.PinInput{
		Runtime:      customRuntimeName,
		RecipePath:   customRecipePath,
		RecipeDigest: recipeDigest,
		Base:         baseRef,
		Image:        imageRef,
		Platforms:    recipe.RecipePlatforms(),
		BuildID:      "rb_local_acceptance",
		BuiltFrom:    "0000000000000000000000000000000000000000",
		BuiltAt:      "2026-12-17T00:00:00Z",
		Signature:    runtimebuild.SignatureUnsigned,
	})
	if err != nil {
		return fmt.Errorf("render custom runtime pin: %w", err)
	}
	return os.WriteFile(filepath.Join(repoDir, customPinPath), pin, 0o644)
}

func (s *customScenario) materializeAndLoadConfig(ctx context.Context) error {
	configDir := filepath.Join(s.workDir, "config-repo")
	if !s.prebuilt {
		if err := materializeCustomRuntimeConfig(configDir, filepath.Join(s.root, customRuntimeDir), s.recipeRaw, s.recipe,
			s.recipeDigest, s.manifest.Reference(), s.imageRef); err != nil {
			return err
		}
	}
	tree, err := factory.Load(configDir, factory.LoadOptions{
		HarnessBase:       s.manifest.Reference(),
		AllowedRegistries: []string{s.allowedRegistry()},
	})
	if err != nil {
		return fmt.Errorf("load custom runtime config repository: %w", err)
	}
	for _, workspace := range tree.Workspaces {
		s.workspaces[workspace.Name] = workspace
		snapshot, err := factory.BuildSnapshot(workspace)
		if err != nil {
			return fmt.Errorf("build snapshot for %s: %w", workspace.Name, err)
		}
		s.snapshots[workspace.Name] = snapshot
	}
	if err := s.assertWorkspaceSnapshots(); err != nil {
		return err
	}
	fmt.Printf("second-repo custom-runtime: ok: config loader activated %s pin %s (recipe %s)\n",
		customRuntimeName, s.imageRef, s.recipeDigest)
	fmt.Printf("second-repo custom-runtime: ok: workspace ws gate=%s verify=%s\n",
		jsonList(s.snapshots["ws"].Agents["implementation"].GateCommands),
		jsonList(s.snapshots["ws"].Agents["verifier"].Checks))
	return nil
}

func (s *customScenario) assertWorkspaceSnapshots() error {
	type want struct {
		gate   []string
		verify []string
	}
	wants := map[string]want{
		"ws": {
			gate:   []string{"node --test", "node scripts/gate-check.js"},
			verify: []string{"node --test", "node scripts/verify-check.js"},
		},
		"ws-gatefail": {
			gate:   []string{`node -e "console.error('workspace-gate-failed'); process.exit(1)"`},
			verify: []string{"node --test"},
		},
		"ws-verifyfail": {
			gate:   []string{"node --test", "node scripts/gate-check.js"},
			verify: []string{`node -e "console.error('workspace-verify-failed'); process.exit(1)"`},
		},
	}
	for name, expected := range wants {
		snapshot, ok := s.snapshots[name]
		if !ok {
			return fmt.Errorf("config loader skipped workspace %q", name)
		}
		workspace, ok := s.workspaces[name]
		if !ok {
			return fmt.Errorf("workspace %q missing", name)
		}
		runtime, ok := snapshot.Runtimes[customRuntimeName]
		if !ok {
			return fmt.Errorf("%s: snapshot does not record runtime %q", name, customRuntimeName)
		}
		if runtime.Image != s.imageRef || runtime.RecipeDigest != s.recipeDigest ||
			runtime.Base != s.manifest.Reference() ||
			strings.Join(runtime.Platforms, ",") != strings.Join(s.recipe.RecipePlatforms(), ",") {
			return fmt.Errorf("%s: snapshot runtime = %+v, want image %s digest %s base %s platforms %v",
				name, runtime, s.imageRef, s.recipeDigest, s.manifest.Reference(), s.recipe.RecipePlatforms())
		}
		if len(runtime.EgressHosts) != len(s.recipe.EgressHosts) {
			return fmt.Errorf("%s: snapshot egress hosts = %v, want %v", name, runtime.EgressHosts, s.recipe.EgressHosts)
		}
		implementation, ok := snapshot.Agents["implementation"]
		if !ok {
			return fmt.Errorf("%s: implementation agent missing", name)
		}
		verifier, ok := snapshot.Agents["verifier"]
		if !ok {
			return fmt.Errorf("%s: verifier agent missing", name)
		}
		if !implementation.Coding() || !verifier.Verify() {
			return fmt.Errorf("%s: agent kinds coding=%q verify=%q", name, implementation.Kind, verifier.Kind)
		}
		if implementation.Image != s.imageRef || verifier.Image != s.imageRef {
			return fmt.Errorf("%s: agent images coding=%q verify=%q, want one runtime image %s",
				name, implementation.Image, verifier.Image, s.imageRef)
		}
		if !sameStrings(implementation.GateCommands, expected.gate) {
			return fmt.Errorf("%s: coding gate commands = %v, want workspace-declared %v", name, implementation.GateCommands, expected.gate)
		}
		if !sameStrings(implementation.Checks, expected.verify) || !sameStrings(verifier.Checks, expected.verify) {
			return fmt.Errorf("%s: verify commands coding=%v verifier=%v, want workspace-declared %v",
				name, implementation.Checks, verifier.Checks, expected.verify)
		}
		for _, command := range append(append([]string{}, implementation.GateCommands...), implementation.Checks...) {
			if !strings.Contains(command, "node") || strings.Contains(command, "recipe-default") {
				return fmt.Errorf("%s: command %q is not a workspace-declared Node command", name, command)
			}
		}
		for _, agent := range []factory.SnapshotAgent{implementation, verifier} {
			found := false
			for _, env := range agent.Env {
				if env.Name == "ACCEPTANCE_RUNTIME" && env.Value == customRuntimeName {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("%s: %s agent lacks recipe env ACCEPTANCE_RUNTIME=%s", name, agent.Name, customRuntimeName)
			}
		}
		if workspace.Settings.Board == nil || workspace.Settings.Board.SuccessColumn != "Review" ||
			workspace.Settings.Board.FailureColumn != "Blocked" || workspace.Settings.Board.ProjectNumber != "1" {
			return fmt.Errorf("%s: workspace board settings = %+v, want project 1 Review/Blocked", name, workspace.Settings.Board)
		}
	}
	return nil
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func jsonList(values []string) string {
	raw, _ := json.Marshal(values)
	return string(raw)
}

func (s *customScenario) assertDispatcherAndToolchain(ctx context.Context) error {
	runProbe := func(role string, extra ...string) (int, string, error) {
		args := []string{"run", "--rm", "--pull=never", "--platform", "linux/amd64", "--network", "none"}
		for _, item := range extra {
			args = append(args, item)
		}
		if role != "" {
			args = append(args, "-e", "AGENTARCH_RUNNER_ROLE="+role)
		}
		args = append(args, s.imageRef)
		cmd := exec.CommandContext(ctx, "docker", args...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out), nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), string(out), nil
		}
		return -1, string(out), err
	}
	code, out, err := runProbe("")
	if err != nil {
		return err
	}
	if code != 2 || !strings.Contains(out, "AGENTARCH_RUNNER_ROLE is not set") {
		return fmt.Errorf("dispatcher with no role: exit %d output %q, want exit 2 naming AGENTARCH_RUNNER_ROLE", code, strings.TrimSpace(out))
	}
	code, out, err = runProbe("shell")
	if err != nil {
		return err
	}
	if code != 2 || !strings.Contains(out, "is not a runner role") {
		return fmt.Errorf("dispatcher with unknown role: exit %d output %q, want exit 2 refusing the role", code, strings.TrimSpace(out))
	}
	// Inspect the installed toolchain with an explicit shell entrypoint; the
	// coding and verify flows below all use the image's dispatcher entrypoint.
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--platform", "linux/amd64", "--network", "none",
		"--entrypoint", "/bin/sh", s.imageRef, "-c",
		"node --version; if command -v go >/dev/null 2>&1; then echo go-present; else echo go-absent; fi; if command -v opencode >/dev/null 2>&1; then echo opencode-present; else echo opencode-absent; fi")
	toolchain, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("probe custom runtime toolchain: %w: %s", err, strings.TrimSpace(string(toolchain)))
	}
	text := string(toolchain)
	if !strings.Contains(text, "go-absent") {
		return fmt.Errorf("custom runtime image carries Go, want no Go toolchain: %s", strings.TrimSpace(text))
	}
	if !strings.Contains(text, "opencode-present") {
		return fmt.Errorf("custom runtime image lacks opencode from the platform base: %s", strings.TrimSpace(text))
	}
	if !strings.Contains(text, "v") || !strings.Contains(text, ".") {
		return fmt.Errorf("custom runtime image lacks Node.js: %s", strings.TrimSpace(text))
	}
	fmt.Printf("second-repo custom-runtime: ok: dispatcher refused missing/unknown roles and toolchain probe: %s\n",
		strings.Join(strings.Fields(strings.ReplaceAll(strings.TrimSpace(text), "\n", " ")), " "))
	return nil
}

func (s *customScenario) agentEnv(snapshot factory.Snapshot, agent string) map[string]string {
	env := map[string]string{}
	if resolved, ok := snapshot.Agents[agent]; ok {
		for _, entry := range resolved.Env {
			if entry.Value != "" {
				env[entry.Name] = entry.Value
			}
		}
	}
	return env
}

func (s *customScenario) runWorkspace(runID string) string {
	return filepath.Join(s.workDir, "runs", runID)
}

func (s *customScenario) diagPath(runID string) string {
	return filepath.Join(s.runWorkspace(runID), "diag-"+runID+".txt")
}

func (s *customScenario) customSpec(name, workspace, runID, home string, snapshot factory.Snapshot, agent string) containerSpec {
	resolved := snapshot.Agents[agent]
	return containerSpec{
		name:           "secondrepo-custom-" + randomSuffix() + "-" + name,
		homeDir:        home,
		runID:          runID,
		cardTitle:      customCardTitle,
		task:           customTask,
		customCommands: true,
		platform:       "linux/amd64",
		runnerRole:     resolved.Kind,
		gateCommands:   resolved.GateCommands,
		verifyCommands: resolved.Checks,
		instructions:   resolved.Instructions,
		modelBaseURL:   s.fakeModel.BaseURL(),
		envExtra:       s.agentEnv(snapshot, agent),
		workspace:      workspace,
		agent:          agent,
		runWorkspace:   s.runWorkspace(runID),
	}
}

func (s *customScenario) runScenarios(ctx context.Context) error {
	ws := s.snapshots["ws"]
	codingAgent := ws.Agents["implementation"]
	verifierAgent := ws.Agents["verifier"]

	// 1. Coding run through the dispatcher: workspace-declared non-Go gate
	// commands run in a read-only-root uid 65534 container and the wrapper
	// opens one draft pull request.
	initialSpec := s.customSpec("coding", "ws", customInitialRunID, filepath.Join(s.workDir, "home-coding"), ws, "implementation")
	initialSpec.mode = "change"
	initialStdout, err := s.runner.runContainer(ctx, initialSpec)
	if err != nil {
		return fmt.Errorf("custom coding run: %w", err)
	}
	initialMarkers, err := parseMarkers(initialStdout)
	if err != nil {
		return fmt.Errorf("custom coding run markers: %w\nstdout:\n%s", err, initialStdout)
	}
	if initialMarkers.Outcome != "succeeded" {
		return fmt.Errorf("custom coding outcome = %q, want succeeded", initialMarkers.Outcome)
	}
	if initialMarkers.PullRequest != s.fake.prURL(1) || initialMarkers.Branch != "agentarch/run-"+customInitialRunID {
		return fmt.Errorf("custom coding markers = %+v", initialMarkers)
	}
	if initialMarkers.BaseCommit != s.baseCommit || initialMarkers.HeadCommit == "" || initialMarkers.HeadCommit == s.baseCommit {
		return fmt.Errorf("custom coding base/head = %q/%q, want base %q and a new head", initialMarkers.BaseCommit, initialMarkers.HeadCommit, s.baseCommit)
	}
	if initialMarkers.Stopped != "" || initialMarkers.Verification != "" {
		return fmt.Errorf("custom coding markers carry unexpected stop/verification: %+v", initialMarkers)
	}
	initialText := string(initialStdout)
	if !strings.Contains(initialText, "gate-check-ok") {
		return fmt.Errorf("custom coding run output does not show workspace gate check:\n%s", initialText)
	}
	if strings.Contains(initialText, "verify-check-ok") {
		return fmt.Errorf("custom coding run ran verify commands during coding gate:\n%s", initialText)
	}
	if strings.Contains(initialText, "recipe-default-gate-must-not-run") || strings.Contains(initialText, "recipe-default-verify-must-not-run") {
		return fmt.Errorf("custom coding run used a recipe default command instead of workspace checks:\n%s", initialText)
	}
	if err := s.checkCustomDiag(s.diagPath(customInitialRunID), "coding", codingAgent.GateCommands); err != nil {
		return fmt.Errorf("custom coding diagnostics: %w", err)
	}
	if err := s.checkCustomCommit(codingAgent, customInitialRunID, initialMarkers, 1); err != nil {
		return err
	}
	s.initialBranch = initialMarkers.Branch
	s.codingHead = initialMarkers.HeadCommit
	fmt.Println("second-repo custom-runtime: ok: coding role via dispatcher ran workspace-declared Node gate commands, preserved constraints, opened draft PR")

	// 2. No-change follow-up: the wrapper stops without pushing or calling GitHub.
	headBeforeNoChange, err := gitLine(ctx, s.hostGitHome, "--git-dir", s.origin, "rev-parse", "refs/heads/"+s.initialBranch)
	if err != nil {
		return err
	}
	requestsBefore, pullsBefore := s.fake.snapshot()
	noChangeSpec := s.customSpec("nochange", "ws", customNoChangeRunID, filepath.Join(s.workDir, "home-nochange"), ws, "implementation")
	noChangeSpec.branch = s.initialBranch
	noChangeSpec.feedback = "No change is needed; leave the checkout untouched."
	noChangeSpec.mode = "no_change"
	noChangeStdout, err := s.runner.runContainer(ctx, noChangeSpec)
	if err != nil {
		return fmt.Errorf("custom no-change follow-up: %w", err)
	}
	noChangeMarkers, err := parseMarkers(noChangeStdout)
	if err != nil {
		return fmt.Errorf("custom no-change markers: %w\nstdout:\n%s", err, noChangeStdout)
	}
	if noChangeMarkers.Stopped != "no_change" || noChangeMarkers.Outcome != "succeeded" {
		return fmt.Errorf("custom no-change markers = %+v, want stopped no_change outcome succeeded", noChangeMarkers)
	}
	if noChangeMarkers.BaseCommit != headBeforeNoChange || noChangeMarkers.PullRequest != "" {
		return fmt.Errorf("custom no-change markers = %+v, want unchanged base %s and no PR", noChangeMarkers, headBeforeNoChange)
	}
	if !strings.Contains(string(noChangeStdout), "gate-check-ok") {
		return fmt.Errorf("custom no-change follow-up did not run the workspace gate")
	}
	requestsAfter, pullsAfter := s.fake.snapshot()
	if len(requestsAfter) != len(requestsBefore) || len(pullsAfter) != len(pullsBefore) {
		return fmt.Errorf("custom no-change follow-up called GitHub: requests %d -> %d, pulls %d -> %d",
			len(requestsBefore), len(requestsAfter), len(pullsBefore), len(pullsAfter))
	}
	headAfterNoChange, err := gitLine(ctx, s.hostGitHome, "--git-dir", s.origin, "rev-parse", "refs/heads/"+s.initialBranch)
	if err != nil {
		return err
	}
	if headAfterNoChange != headBeforeNoChange {
		return fmt.Errorf("custom no-change follow-up moved %s from %s to %s", s.initialBranch, headBeforeNoChange, headAfterNoChange)
	}
	if err := s.checkCustomDiag(s.diagPath(customNoChangeRunID), "coding", codingAgent.GateCommands); err != nil {
		return fmt.Errorf("custom no-change diagnostics: %w", err)
	}
	fmt.Println("second-repo custom-runtime: ok: coding no-change stop printed stopped no_change, pushed nothing and made no GitHub call")

	// 3. Gate failure with a workspace-declared failing Node gate: framed
	// failure marker names stage gate, no branch/PR, handoff lands on Blocked.
	gateFailSnap := s.snapshots["ws-gatefail"]
	gateFailAgent := gateFailSnap.Agents["implementation"]
	gateFailSpec := s.customSpec("gatefail", "ws-gatefail", customGateFailRunID, filepath.Join(s.workDir, "home-gatefail"), gateFailSnap, "implementation")
	gateFailSpec.mode = "change"
	requestsBeforeGateFail, pullsBeforeGateFail := s.fake.snapshot()
	gateFailResult, err := s.runner.runContainerResult(ctx, gateFailSpec)
	if err != nil {
		return fmt.Errorf("custom gate-failure run: %w", err)
	}
	if gateFailResult.exitCode != 1 {
		return fmt.Errorf("custom gate failure exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", gateFailResult.exitCode, gateFailResult.stdout, gateFailResult.stderr)
	}
	gateFailMarkers, err := parseMarkers(gateFailResult.stdout)
	if err != nil {
		return fmt.Errorf("custom gate-failure markers: %w\nstdout:\n%s", err, gateFailResult.stdout)
	}
	if !strings.HasPrefix(gateFailMarkers.Outcome, "failed stage gate reason gate failed:") ||
		!strings.Contains(gateFailMarkers.Outcome, "workspace-gate-failed") {
		return fmt.Errorf("custom gate-failure outcome = %q, want failed stage gate naming workspace-gate-failed", gateFailMarkers.Outcome)
	}
	if gateFailMarkers.PullRequest != "" || gateFailMarkers.Result != "" || gateFailMarkers.Verification != "" {
		return fmt.Errorf("custom gate-failure markers carry success fields: %+v", gateFailMarkers)
	}
	if !strings.Contains(string(gateFailResult.stdout), "workspace-gate-failed") {
		return fmt.Errorf("custom gate-failure output does not show the workspace-declared failing gate:\n%s", gateFailResult.stdout)
	}
	if _, err := gitOutput(ctx, s.hostGitHome, "--git-dir", s.origin, "rev-parse", "--verify", "--quiet", "refs/heads/agentarch/run-"+customGateFailRunID); err == nil {
		return errors.New("custom gate-failure run pushed a branch")
	}
	requestsAfterGateFail, pullsAfterGateFail := s.fake.snapshot()
	if len(requestsAfterGateFail) != len(requestsBeforeGateFail) || len(pullsAfterGateFail) != len(pullsBeforeGateFail) {
		return fmt.Errorf("custom gate-failure run called GitHub: requests %d -> %d, pulls %d -> %d",
			len(requestsBeforeGateFail), len(requestsAfterGateFail), len(pullsBeforeGateFail), len(pullsAfterGateFail))
	}
	if err := s.checkCustomDiag(s.diagPath(customGateFailRunID), "coding", gateFailAgent.GateCommands); err != nil {
		return fmt.Errorf("custom gate-failure diagnostics: %w", err)
	}
	gateFailArtifact := handoff.BuildArtifact(string(gateFailResult.stdout), "")
	if gateFailArtifact.Outcome == nil || gateFailArtifact.Outcome.Result != "failed" ||
		gateFailArtifact.Outcome.Stage != "gate" || !strings.Contains(gateFailArtifact.Outcome.Reason, "workspace-gate-failed") {
		return fmt.Errorf("custom gate-failure parsed outcome = %+v, want failed stage gate", gateFailArtifact.Outcome)
	}
	gateFailBoard := newCustomBoard("Todo")
	gateFailHandoff, err := runCustomHandoff(ctx, gateFailBoard, gateFailFailRequest(gateFailArtifact, gateFailAgent))
	if err != nil {
		return fmt.Errorf("custom gate-failure handoff: %w", err)
	}
	if gateFailHandoff.Column != "Blocked" || !gateFailHandoff.Moved || gateFailBoard.Column() != "Blocked" {
		return fmt.Errorf("custom gate-failure handoff = %+v board column %q, want Blocked", gateFailHandoff, gateFailBoard.Column())
	}
	gateFailComment := gateFailBoard.LastComment()
	if !strings.Contains(gateFailComment, "- Outcome: **failed** at stage `gate`") || !strings.Contains(gateFailComment, "workspace-gate-failed") {
		return fmt.Errorf("custom gate-failure card comment = %q", gateFailComment)
	}
	fmt.Println("second-repo custom-runtime: ok: coding gate failure emitted framed failed stage gate marker, pushed nothing, and handoff landed Blocked")

	// 4. Verify role through the dispatcher on the exact pushed commit. The
	// same runtime image runs workspace-declared Node verify commands and the
	// fake model gateway replaces the verifier model.
	verifySpec := s.customSpec("verify", "ws", customVerifyRunID, filepath.Join(s.workDir, "home-verify"), ws, "verifier")
	verifySpec.targetRunID = customInitialRunID
	verifySpec.targetCommit = s.codingHead
	verifySpec.targetPRURL = s.fake.prURL(1)
	verifySpec.targetPRNumber = "1"
	verifySpec.targetBase = s.baseCommit
	verifySpec.gateCommands = nil
	verifySpec.workspace = "ws"
	verifySpec.agent = "verifier"
	verifyStdout, err := s.runner.runContainer(ctx, verifySpec)
	if err != nil {
		return fmt.Errorf("custom verify run: %w", err)
	}
	verifyMarkers, err := parseMarkers(verifyStdout)
	if err != nil {
		return fmt.Errorf("custom verify markers: %w\nstdout:\n%s", err, verifyStdout)
	}
	if verifyMarkers.Outcome != "succeeded" || verifyMarkers.Verification != "pass" {
		return fmt.Errorf("custom verify markers = %+v, want outcome succeeded verification-pass", verifyMarkers)
	}
	if verifyMarkers.HeadCommit != s.codingHead || !strings.Contains(verifyMarkers.Result, "verification passed at "+s.codingHead) {
		return fmt.Errorf("custom verify markers = %+v, want exact head %s", verifyMarkers, s.codingHead)
	}
	if verifyMarkers.PullRequest != "" || verifyMarkers.Branch != "" {
		return fmt.Errorf("custom verify markers carry a pull request or branch: %+v", verifyMarkers)
	}
	findings, err := parseCustomFindings(verifyMarkers.VerificationFindings)
	if err != nil {
		return fmt.Errorf("custom verify findings: %w\nraw: %s", err, verifyMarkers.VerificationFindings)
	}
	if len(findings.Checks) != 2 || findings.Checks[0].Command != verifierAgent.Checks[0] || findings.Checks[1].Command != verifierAgent.Checks[1] {
		return fmt.Errorf("custom verify checks = %+v, want workspace-declared %v", findings.Checks, verifierAgent.Checks)
	}
	for _, check := range findings.Checks {
		if !check.Passed {
			return fmt.Errorf("custom verify check %q failed: %s", check.Command, check.Output)
		}
	}
	if !strings.Contains(findings.Checks[0].Output, "ok ") && !strings.Contains(findings.Checks[0].Output, "# pass") {
		return fmt.Errorf("custom verify node test output = %q, want passing node --test output", findings.Checks[0].Output)
	}
	probe := "verify-check-ok uid=65534 rootfs=readonly home_writable=yes git_token_set=no"
	if !strings.Contains(findings.Checks[1].Output, probe) {
		return fmt.Errorf("custom verify constraint probe = %q, want %q", findings.Checks[1].Output, probe)
	}
	if strings.Contains(verifyMarkers.VerificationFindings, "recipe-default") {
		return fmt.Errorf("custom verify findings used a recipe default command: %s", verifyMarkers.VerificationFindings)
	}
	if findings.Review != customModelReview {
		return fmt.Errorf("custom verify review = %q, want %q", findings.Review, customModelReview)
	}
	if len(findings.Issues) != 0 {
		return fmt.Errorf("custom verify issues = %v, want none", findings.Issues)
	}
	if _, err := os.Stat(filepath.Join(s.workDir, "home-verify", ".verify-home-probe")); err != nil {
		return fmt.Errorf("verify check did not write HOME probe under the mounted home: %w", err)
	}
	modelRequests := s.fakeModel.snapshot()
	if len(modelRequests) != 1 {
		return fmt.Errorf("custom verify made %d model requests, want 1", len(modelRequests))
	}
	if modelRequests[0].Path != "/v1/chat/completions" || modelRequests[0].Authorization != "Bearer secondrepo-fake-key" {
		return fmt.Errorf("custom verify model request = %+v", modelRequests[0])
	}
	if !strings.Contains(modelRequests[0].Body, s.codingHead) || !strings.Contains(modelRequests[0].Body, "secondrepo/fixture") ||
		!strings.Contains(modelRequests[0].Body, "node scripts/verify-check.js") ||
		strings.Contains(modelRequests[0].Body, "recipe-default") {
		return fmt.Errorf("custom verify model prompt body missing expected context:\n%s", modelRequests[0].Body)
	}
	headAfterVerify, err := gitLine(ctx, s.hostGitHome, "--git-dir", s.origin, "rev-parse", "refs/heads/"+s.initialBranch)
	if err != nil {
		return err
	}
	if headAfterVerify != s.codingHead {
		return fmt.Errorf("verify run moved %s from %s to %s", s.initialBranch, s.codingHead, headAfterVerify)
	}
	requestsAfterVerify, pullsAfterVerify := s.fake.snapshot()
	if len(requestsAfterVerify) != len(requestsBeforeGateFail) || len(pullsAfterVerify) != len(pullsBeforeGateFail) {
		return fmt.Errorf("verify run made GitHub calls: requests %d, pulls %d", len(requestsAfterVerify), len(pullsAfterVerify))
	}
	verifyArtifact := handoff.BuildArtifact(string(verifyStdout), "")
	if verifyArtifact.Verification == nil || verifyArtifact.Verification.Result != "pass" ||
		verifyArtifact.HeadCommit != s.codingHead || verifyArtifact.PullRequest != nil ||
		verifyArtifact.Outcome == nil || verifyArtifact.Outcome.Result != "succeeded" {
		return fmt.Errorf("custom verify artifact = %+v, want pass at %s", verifyArtifact, s.codingHead)
	}
	fmt.Println("second-repo custom-runtime: ok: verify role via dispatcher ran workspace-declared Node checks, constraints and fake-model review, emitted framed verification-pass")

	// 5. Real handoff moves the card to the workspace's Review column.
	reviewBoard := newCustomBoard("Verify")
	reviewRequest := handoff.Request{
		WorkspaceID:   "ws",
		Provider:      handoff.ProviderGitHub,
		Ref:           board.ItemRef{Board: "1", Item: "PVTI_node_workbench"},
		Status:        "succeeded",
		RunID:         customVerifyRunID,
		BudgetUSD:     0.25,
		Mapping:       &handoff.Mapping{ProjectNumber: "1", SuccessColumn: "Review", FailureColumn: "Blocked"},
		Verification:  verifyArtifact.Verification,
		VerifierAgent: "verifier",
		VerifierModel: "deepseek-flash",
		VerifierImage: verifierAgent.Image,
		TargetRunID:   customInitialRunID,
		TargetCommit:  s.codingHead,
		Coding:        false,
		StartedColumn: "Verify",
		HumanColumns:  []string{"Review"},
		OccurredAt:    time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
	}
	reviewOutcome, err := runCustomHandoff(ctx, reviewBoard, reviewRequest)
	if err != nil {
		return fmt.Errorf("custom review handoff: %w", err)
	}
	if reviewOutcome.Column != "Review" || !reviewOutcome.Moved || reviewOutcome.Found != "Verify" ||
		reviewBoard.Column() != "Review" {
		return fmt.Errorf("custom review handoff = %+v board column %q, want moved Verify -> Review", reviewOutcome, reviewBoard.Column())
	}
	reviewComment := reviewBoard.LastComment()
	wantVerificationLine := fmt.Sprintf("- Verification: **pass** by verifier / deepseek-flash on target commit `%s` (target run `%s`)",
		s.codingHead, customInitialRunID)
	if !strings.Contains(reviewComment, wantVerificationLine) {
		return fmt.Errorf("custom review card comment missing verification line %q:\n%s", wantVerificationLine, reviewComment)
	}
	if !strings.Contains(reviewComment, "node scripts/verify-check.js") {
		return fmt.Errorf("custom review card comment drops findings:\n%s", reviewComment)
	}
	fmt.Println("second-repo custom-runtime: ok: verify pass handoff moved the card from Verify to Review with verification evidence")

	// 6. Workspace-declared failing verify check: framed verification-fail
	// marker and handoff lands Blocked.
	verifyFailSnap := s.snapshots["ws-verifyfail"]
	verifyFailAgent := verifyFailSnap.Agents["verifier"]
	verifyFailSpec := s.customSpec("verifyfail", "ws-verifyfail", customVerifyFailRunID, filepath.Join(s.workDir, "home-verifyfail"), verifyFailSnap, "verifier")
	verifyFailSpec.targetRunID = customInitialRunID
	verifyFailSpec.targetCommit = s.codingHead
	verifyFailSpec.targetPRURL = s.fake.prURL(1)
	verifyFailSpec.targetPRNumber = "1"
	verifyFailSpec.targetBase = s.baseCommit
	verifyFailSpec.gateCommands = nil
	verifyFailSpec.agent = "verifier"
	verifyFailResult, err := s.runner.runContainerResult(ctx, verifyFailSpec)
	if err != nil {
		return fmt.Errorf("custom verify-failure run: %w", err)
	}
	if verifyFailResult.exitCode != 1 {
		return fmt.Errorf("custom verify failure exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", verifyFailResult.exitCode, verifyFailResult.stdout, verifyFailResult.stderr)
	}
	verifyFailMarkers, err := parseMarkers(verifyFailResult.stdout)
	if err != nil {
		return fmt.Errorf("custom verify-failure markers: %w\nstdout:\n%s", err, verifyFailResult.stdout)
	}
	if !strings.HasPrefix(verifyFailMarkers.Outcome, "failed stage verify reason verification failed:") {
		return fmt.Errorf("custom verify-failure outcome = %q, want failed stage verify", verifyFailMarkers.Outcome)
	}
	if verifyFailMarkers.Verification != "fail" || verifyFailMarkers.HeadCommit != s.codingHead {
		return fmt.Errorf("custom verify-failure markers = %+v, want verification-fail at %s", verifyFailMarkers, s.codingHead)
	}
	failFindings, err := parseCustomFindings(verifyFailMarkers.VerificationFindings)
	if err != nil {
		return fmt.Errorf("custom verify-failure findings: %w", err)
	}
	if len(failFindings.Checks) != 1 || failFindings.Checks[0].Command != verifyFailAgent.Checks[0] ||
		failFindings.Checks[0].Passed || !strings.Contains(failFindings.Checks[0].Output, "workspace-verify-failed") {
		return fmt.Errorf("custom verify-failure checks = %+v, want failing workspace-declared check %v", failFindings.Checks, verifyFailAgent.Checks)
	}
	if len(failFindings.Issues) == 0 {
		return errors.New("custom verify failure reported no issues")
	}
	if len(s.fakeModel.snapshot()) != 2 {
		return fmt.Errorf("custom verify failures made %d model requests, want 2 total", len(s.fakeModel.snapshot()))
	}
	verifyFailArtifact := handoff.BuildArtifact(string(verifyFailResult.stdout), "")
	if verifyFailArtifact.Verification == nil || verifyFailArtifact.Verification.Result != "fail" ||
		verifyFailArtifact.Outcome == nil || verifyFailArtifact.Outcome.Stage != "verify" {
		return fmt.Errorf("custom verify-failure artifact = %+v", verifyFailArtifact)
	}
	verifyFailBoard := newCustomBoard("Verify")
	verifyFailRequest := handoff.Request{
		WorkspaceID:   "ws",
		Provider:      handoff.ProviderGitHub,
		Ref:           board.ItemRef{Board: "1", Item: "PVTI_node_workbench_fail"},
		Status:        "failed",
		RunID:         customVerifyFailRunID,
		BudgetUSD:     0.25,
		Mapping:       &handoff.Mapping{ProjectNumber: "1", SuccessColumn: "Review", FailureColumn: "Blocked"},
		Verification:  verifyFailArtifact.Verification,
		VerifierAgent: "verifier",
		VerifierModel: "deepseek-flash",
		VerifierImage: verifyFailAgent.Image,
		TargetRunID:   customInitialRunID,
		TargetCommit:  s.codingHead,
		Coding:        false,
		StartedColumn: "Verify",
		HumanColumns:  []string{"Review"},
		OccurredAt:    time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
	}
	verifyFailHandoff, err := runCustomHandoff(ctx, verifyFailBoard, verifyFailRequest)
	if err != nil {
		return fmt.Errorf("custom verify-failure handoff: %w", err)
	}
	if verifyFailHandoff.Column != "Blocked" || !verifyFailHandoff.Moved || verifyFailBoard.Column() != "Blocked" {
		return fmt.Errorf("custom verify-failure handoff = %+v board column %q, want Blocked", verifyFailHandoff, verifyFailBoard.Column())
	}
	wantFailLine := fmt.Sprintf("- Verification: **fail** by verifier / deepseek-flash on target commit `%s` (target run `%s`)",
		s.codingHead, customInitialRunID)
	if !strings.Contains(verifyFailBoard.LastComment(), wantFailLine) {
		return fmt.Errorf("custom verify-failure card comment missing %q:\n%s", wantFailLine, verifyFailBoard.LastComment())
	}
	fmt.Println("second-repo custom-runtime: ok: verify failure emitted framed verification-fail marker and handoff landed Blocked")

	// Final invariants: main untouched and exactly one pull request.
	mainRef, err := gitLine(ctx, s.hostGitHome, "--git-dir", s.origin, "rev-parse", "refs/heads/main")
	if err != nil {
		return err
	}
	if mainRef != s.baseCommit {
		return fmt.Errorf("main moved from %s to %s", s.baseCommit, mainRef)
	}
	finalRequests, finalPulls := s.fake.snapshot()
	if len(finalPulls) != 1 || len(finalRequests) != 2 {
		return fmt.Errorf("final fake GitHub state: %d requests, %d pulls; want 2 requests, 1 pull", len(finalRequests), len(finalPulls))
	}
	if len(s.fakeModel.snapshot()) != 2 {
		return fmt.Errorf("final fake model requests = %d, want 2", len(s.fakeModel.snapshot()))
	}
	fmt.Printf("second-repo custom-runtime: ok: main untouched at %s; one draft PR; card reached Review\n", s.baseCommit)
	return nil
}

func (s *customScenario) checkCustomDiag(path, role string, gateCommands []string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read custom harness diagnostics %s: %w", path, err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			got[name] = value
		}
	}
	want := map[string]string{
		"uid":                "65534",
		"rootfs":             "readonly",
		"home_writable":      "yes",
		"home":               "/home/agent",
		"go_present":         "no",
		"runner_role":        role,
		"acceptance_runtime": customRuntimeName,
		"git_token_set":      "no",
	}
	for name, value := range want {
		if got[name] != value {
			return fmt.Errorf("%s = %q, want %q (diagnostics: %v)", name, got[name], value, got)
		}
	}
	if !strings.HasPrefix(got["node_version"], "v") {
		return fmt.Errorf("node_version = %q, want Node.js version from the recipe toolchain", got["node_version"])
	}
	gateInjected, err := decodeCommandList(got["gate_commands"])
	if err != nil {
		return fmt.Errorf("diagnostics gate_commands = %q: %w", got["gate_commands"], err)
	}
	verifyInjected, err := decodeCommandList(got["verify_commands"])
	if err != nil {
		return fmt.Errorf("diagnostics verify_commands = %q: %w", got["verify_commands"], err)
	}
	if len(gateInjected) == 0 || len(verifyInjected) == 0 {
		return fmt.Errorf("injected commands = gate %v verify %v, want workspace-declared Node commands", gateInjected, verifyInjected)
	}
	for _, command := range append(append([]string{}, gateInjected...), verifyInjected...) {
		if !strings.Contains(command, "node") || strings.Contains(command, "recipe-default") {
			return fmt.Errorf("injected command %q is not a workspace-declared Node command", command)
		}
	}
	if len(gateCommands) > 0 && !sameStrings(gateInjected, gateCommands) {
		return fmt.Errorf("diagnostics gate_commands = %v, want %v", gateInjected, gateCommands)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "repo")); err != nil {
		return fmt.Errorf("checkout directory missing: %w", err)
	}
	return nil
}

func decodeCommandList(raw string) ([]string, error) {
	var commands []string
	if err := json.Unmarshal([]byte(raw), &commands); err != nil {
		return nil, err
	}
	return commands, nil
}

func (s *customScenario) checkCustomCommit(agent factory.SnapshotAgent, runID string, m markers, wantCommits int) error {
	head, err := gitLine(context.Background(), s.hostGitHome, "--git-dir", s.origin, "rev-parse", "refs/heads/"+m.Branch)
	if err != nil {
		return err
	}
	if head != m.HeadCommit {
		return fmt.Errorf("branch head %s, marker head %s", head, m.HeadCommit)
	}
	count, err := gitLine(context.Background(), s.hostGitHome, "--git-dir", s.origin, "rev-list", "--count", s.baseCommit+".."+m.HeadCommit)
	if err != nil {
		return err
	}
	if count != strconv.Itoa(wantCommits) {
		return fmt.Errorf("%s..%s has %s commits, want %d", s.baseCommit, m.HeadCommit, count, wantCommits)
	}
	diff, err := gitLine(context.Background(), s.hostGitHome, "--git-dir", s.origin, "diff", "--name-status", s.baseCommit, m.HeadCommit)
	if err != nil {
		return err
	}
	got := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(diff), "\n") {
		if line != "" {
			got[line] = true
		}
	}
	for _, want := range []string{"A\tsrc/sub.js", "A\ttest/sub.test.js"} {
		if !got[want] {
			return fmt.Errorf("commit diff = %q, missing %q", diff, want)
		}
	}
	if len(got) != 2 {
		return fmt.Errorf("commit diff = %q, want only src/sub.js and test/sub.test.js", diff)
	}
	tree, err := gitLine(context.Background(), s.hostGitHome, "--git-dir", s.origin, "ls-tree", "-r", "--name-only", m.HeadCommit)
	if err != nil {
		return err
	}
	for _, path := range strings.Split(strings.TrimSpace(tree), "\n") {
		if path == "" {
			continue
		}
		if strings.HasPrefix(path, "deploy/charts/") || strings.HasSuffix(path, ".tgz") || strings.HasSuffix(path, ".tar.gz") ||
			strings.HasPrefix(path, "ledger/") || strings.HasPrefix(path, ".agents/") || strings.HasPrefix(path, ".factory/") {
			return fmt.Errorf("branch tree contains unexpected path %q", path)
		}
	}
	requests, pulls := s.fake.snapshot()
	if len(pulls) != 1 {
		return fmt.Errorf("fake GitHub holds %d pull requests, want 1", len(pulls))
	}
	pull := pulls[0]
	if pull.URL != s.fake.prURL(1) || pull.Head != m.Branch || pull.Base != "main" || pull.Title != customCardTitle || !pull.Draft {
		return fmt.Errorf("fake GitHub pull request = %+v", pull)
	}
	if len(requests) != 2 || requests[0].Method != http.MethodGet || requests[1].Method != http.MethodPost {
		return fmt.Errorf("fake GitHub requests = %+v, want one GET and one POST", requests)
	}
	var body struct {
		Head  string `json:"head"`
		Base  string `json:"base"`
		Title string `json:"title"`
		Draft bool   `json:"draft"`
	}
	if err := json.Unmarshal([]byte(requests[1].Body), &body); err != nil {
		return fmt.Errorf("decode pull request body: %w", err)
	}
	if body.Head != m.Branch || body.Base != "main" || body.Title != customCardTitle || !body.Draft {
		return fmt.Errorf("pull request create body = %+v", body)
	}
	_ = runID
	_ = agent
	return nil
}

type customFindings struct {
	Checks []struct {
		Command string `json:"command"`
		Passed  bool   `json:"passed"`
		Output  string `json:"output"`
	} `json:"checks"`
	Review string   `json:"review"`
	Issues []string `json:"issues"`
}

func parseCustomFindings(raw string) (customFindings, error) {
	var findings customFindings
	if err := json.Unmarshal([]byte(raw), &findings); err != nil {
		return findings, err
	}
	return findings, nil
}

func gateFailFailRequest(artifact handoff.Artifact, agent factory.SnapshotAgent) handoff.Request {
	return handoff.Request{
		WorkspaceID:   "ws-gatefail",
		Provider:      handoff.ProviderGitHub,
		Ref:           board.ItemRef{Board: "1", Item: "PVTI_node_workbench_gatefail"},
		Status:        "failed",
		RunID:         customGateFailRunID,
		BudgetUSD:     0.10,
		Mapping:       &handoff.Mapping{ProjectNumber: "1", SuccessColumn: "Review", FailureColumn: "Blocked"},
		Outcome:       artifact.Outcome,
		Coding:        true,
		StartedColumn: "Todo",
		HumanColumns:  []string{"Review"},
		OccurredAt:    time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
		VerifierImage: agent.Image,
	}
}

// fake model gateway
type modelRequest struct {
	Path          string
	Authorization string
	Body          string
}

type fakeModelGateway struct {
	listener net.Listener
	server   *http.Server
	review   string
	mu       sync.Mutex
	requests []modelRequest
}

func startFakeModelGateway(review string) (*fakeModelGateway, error) {
	// Listen on all interfaces: on Linux host.docker.internal resolves to the
	// bridge gateway address, while Docker Desktop maps it to loopback.
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, fmt.Errorf("listen for fake model gateway: %w", err)
	}
	gateway := &fakeModelGateway{listener: listener, review: review}
	gateway.server = &http.Server{
		Handler:           http.HandlerFunc(gateway.handle),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = gateway.server.Serve(listener) }()
	return gateway, nil
}

func (g *fakeModelGateway) BaseURL() string {
	port := strconv.Itoa(g.listener.Addr().(*net.TCPAddr).Port)
	return "http://" + net.JoinHostPort("host.docker.internal", port) + "/v1"
}

func (g *fakeModelGateway) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := g.server.Shutdown(ctx)
	if closeErr := g.listener.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (g *fakeModelGateway) snapshot() []modelRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]modelRequest{}, g.requests...)
}

func (g *fakeModelGateway) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	g.mu.Lock()
	g.requests = append(g.requests, modelRequest{
		Path:          r.URL.Path,
		Authorization: r.Header.Get("Authorization"),
		Body:          string(body),
	})
	g.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": g.review}}},
	})
}

// fake board + handoff wiring
type customBoard struct {
	mu            sync.Mutex
	column        string
	comments      []string
	commentMarker []string
	moves         []string
}

func newCustomBoard(initial string) *customBoard {
	return &customBoard{column: initial}
}

func (b *customBoard) Read(_ context.Context, ref board.ItemRef) (board.Item, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return board.Item{Ref: ref, Column: b.column, HasComment: len(b.comments) > 0}, nil
}

func (b *customBoard) Move(_ context.Context, _ board.ItemRef, column string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.column = column
	b.moves = append(b.moves, column)
	return nil
}

func (b *customBoard) Comment(_ context.Context, _ board.ItemRef, body, marker string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, existing := range b.commentMarker {
		if existing == marker {
			return nil
		}
	}
	b.comments = append(b.comments, body)
	b.commentMarker = append(b.commentMarker, marker)
	return nil
}

func (b *customBoard) Column() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.column
}

func (b *customBoard) LastComment() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.comments) == 0 {
		return ""
	}
	return b.comments[len(b.comments)-1]
}

type customBoardSecrets struct{}

func (customBoardSecrets) Credentials(_ context.Context, _ string) (boardconfig.Credentials, error) {
	return boardconfig.Credentials{Token: "acceptance-board-token"}, nil
}

type customBoardTokens struct{}

func (customBoardTokens) Token(_ context.Context, creds githubapp.Credentials) (string, error) {
	if creds.Token != "" {
		return creds.Token, nil
	}
	return "acceptance-board-token", nil
}

func runCustomHandoff(ctx context.Context, b *customBoard, req handoff.Request) (handoff.Outcome, error) {
	service := &handoff.Service{
		Secrets: customBoardSecrets{},
		Tokens:  customBoardTokens{},
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
	}
	return service.Handoff(ctx, req)
}
