package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/agentarchdev/agentarch/internal/auth"
	appconfig "github.com/agentarchdev/agentarch/internal/config"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

const (
	prebuiltRegistryPath       = "team"
	prebuiltRuntimeImagePrefix = prebuiltRegistryPath + "/runtimes/" + customRuntimeName
	prebuiltDisabledMessage    = "runtime builder is not enabled in this deployment"
	prebuiltPinCommit          = "0000000000000000000000000000000000000000"
	prebuiltPinTime            = "2026-12-17T00:00:00Z"
	prebuiltUserToken          = "prebuilt-user-token"
	prebuiltInternalToken      = "prebuilt-internal-token"
)

func prebuiltAllowedRegistry(registryHost string) string {
	return registryHost + "/" + prebuiltRegistryPath
}

func prebuiltDisallowedRegistry(registryHost string) string {
	return registryHost + "/" + prebuiltRegistryPath + "-other"
}

// runPrebuiltRuntime proves the external/prebuilt runtime workflow without any
// live credential: factoryctl renders the build context and pin, a local
// registry serves the digest-pinned image, the config loader activates it with
// the builder disabled, the chart merges pull secrets, the disabled build API
// answers 503, the worker performs no action, and the real dispatcher, wrappers
// and handoff service run the coding and verify scenarios.
func runPrebuiltRuntime(ctx context.Context, opts runConfig, root string) error {
	if opts.image != "" {
		return errors.New("--image cannot be combined with --prebuilt-runtime: the prebuilt runtime image is built from the acceptance recipe")
	}
	if opts.customRuntime {
		return errors.New("--custom-runtime and --prebuilt-runtime cannot be combined")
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
		return fmt.Errorf("read prebuilt runtime recipe fixture: %w", err)
	}
	recipe, failure := runtimebuild.ValidateRecipeBytes(customRecipePath, customRuntimeName, recipeRaw, manifest.Reference())
	if failure != nil {
		return fmt.Errorf("prebuilt runtime recipe is invalid: %s/%s: %s", failure.Stage, failure.Reason, failure.Message)
	}
	recipeDigest := factory.RecipeDigest(recipeRaw)

	dockerVersion, err := dockerOutput(ctx, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return fmt.Errorf("docker is not available: %w", err)
	}
	fmt.Printf("second-repo prebuilt-runtime: docker %s\n", dockerVersion)
	for _, image := range []string{manifest.Reference(), opts.proxyImage, "registry:2"} {
		if err := ensureImage(ctx, image); err != nil {
			return err
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	cacheParent := filepath.Join(home, ".cache", "agentarch-second-repo-prebuilt-check")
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
		fmt.Printf("second-repo prebuilt-runtime: keeping work directory %s\n", workDir)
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
		prebuilt:     true,
	}
	scenario.fakeHarness, err = filepath.Abs(filepath.Join(root, customFixtureHarness))
	if err != nil {
		return err
	}
	if err := os.Chmod(scenario.fakeHarness, 0o755); err != nil {
		return fmt.Errorf("chmod custom fake harness: %w", err)
	}

	factoryctlBin := filepath.Join(workDir, "factoryctl")
	if err := buildFactoryctl(ctx, root, factoryctlBin); err != nil {
		return err
	}
	configRepo := filepath.Join(workDir, "config-repo")
	if err := materializePrebuiltConfig(configRepo, filepath.Join(root, customRuntimeDir), recipeRaw); err != nil {
		return err
	}

	defer scenario.cleanupRegistry()
	defer scenario.cleanupPrebuiltImages()
	if err := scenario.buildPrebuiltRuntimeImage(ctx, root, factoryctlBin, configRepo); err != nil {
		return err
	}
	fmt.Printf("second-repo prebuilt-runtime: built external image %s (%s) with pin %s\n",
		scenario.imageRef, scenario.imageID, customPinPath)
	if err := scenario.assertImageContract(ctx); err != nil {
		return err
	}
	if err := scenario.materializeAndLoadConfig(ctx); err != nil {
		return err
	}
	if err := scenario.assertAllowListRejectsNonMatchingPath(); err != nil {
		return err
	}
	if err := verifyDisabledRuntimeBuilderConfig(scenario.registryHost, scenario.manifest.Reference()); err != nil {
		return err
	}
	if err := assertChartRuntimePullSecrets(ctx, root, scenario.registryHost, scenario.manifest.Reference()); err != nil {
		return err
	}
	if err := assertDisabledRuntimeBuildAPI(ctx, scenario.registryHost, scenario.manifest.Reference(), scenario.recipeDigest); err != nil {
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
	fmt.Printf("second-repo prebuilt-runtime: fixture origin %s base %s\n", scenario.origin, scenario.baseCommit)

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

	scenario.network = "secondrepo-prebuilt-" + randomSuffix()
	proxyName := "secondrepo-prebuilt-" + randomSuffix() + "-proxy"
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

func buildFactoryctl(ctx context.Context, root, out string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "./cmd/factoryctl")
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build factoryctl: %w\n%s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func runFactoryctl(ctx context.Context, root, binary string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("factoryctl %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

// materializePrebuiltConfig writes the fixture workspace tree plus the recipe
// so factoryctl runtime-pin can generate the external pin in place.
func materializePrebuiltConfig(repoDir, fixtureRoot string, recipeRaw []byte) error {
	if err := copyTree(filepath.Join(fixtureRoot, "workspace"), repoDir); err != nil {
		return fmt.Errorf("copy prebuilt workspace fixture: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "runtimes", "pins"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(repoDir, customRecipePath), recipeRaw, 0o644); err != nil {
		return err
	}
	return nil
}

func (s *customScenario) buildPrebuiltRuntimeImage(ctx context.Context, root, factoryctlBin, configRepo string) error {
	contextDir := filepath.Join(s.workDir, "build-context")
	recipeFile := filepath.Join(configRepo, filepath.FromSlash(customRecipePath))
	if _, err := runFactoryctl(ctx, root, factoryctlBin,
		"runtime-context",
		"--file", recipeFile,
		"--harness-base", s.manifest.Reference(),
		"--out", contextDir,
		"--commit", prebuiltPinCommit,
	); err != nil {
		return err
	}
	dockerfile, err := os.ReadFile(filepath.Join(contextDir, "Dockerfile"))
	if err != nil {
		return fmt.Errorf("read runtime-context Dockerfile: %w", err)
	}
	if !strings.Contains(string(dockerfile), "FROM "+s.manifest.Reference()) {
		return fmt.Errorf("runtime-context Dockerfile does not build FROM the configured harness base %s", s.manifest.Reference())
	}
	if _, err := os.Stat(filepath.Join(contextDir, "setup.sh")); err != nil {
		return fmt.Errorf("runtime-context did not render setup.sh: %w", err)
	}

	localTag := "agentarch-prebuilt-" + customRuntimeName + ":local-" + randomSuffix()
	args := []string{
		"build", "--platform", "linux/amd64",
		"--file", filepath.Join(contextDir, "Dockerfile"),
		"--tag", localTag,
		contextDir,
	}
	buildCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(buildCtx, "docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("build prebuilt runtime image: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	s.localTag = localTag
	id, err := dockerOutput(ctx, "image", "inspect", localTag, "--format", "{{.Id}}")
	if err != nil {
		return err
	}
	s.imageID = strings.TrimSpace(id)

	registryName := "secondrepo-prebuilt-" + randomSuffix() + "-registry"
	if err := dockerRunQuiet(ctx, "run", "-d", "--rm", "--name", registryName,
		"-p", "127.0.0.1::5000", "registry:2"); err != nil {
		return fmt.Errorf("start local registry: %w", err)
	}
	s.registryName = registryName
	portOut, err := dockerOutput(ctx, "port", registryName, "5000/tcp")
	if err != nil {
		return fmt.Errorf("read local registry port: %w", err)
	}
	addr := strings.TrimSpace(strings.Split(portOut, "\n")[0])
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return fmt.Errorf("parse local registry address %q: %v", addr, err)
	}
	s.registryHost = "localhost:" + port
	remoteTag := s.registryHost + "/" + prebuiltRuntimeImagePrefix + ":local"
	if err := dockerRunQuiet(ctx, "tag", localTag, remoteTag); err != nil {
		return err
	}
	pushCtx, pushCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer pushCancel()
	if out, err := exec.CommandContext(pushCtx, "docker", "push", remoteTag).CombinedOutput(); err != nil {
		return fmt.Errorf("push prebuilt runtime image to local registry: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	digestsOut, err := dockerOutput(ctx, "image", "inspect", remoteTag, "--format", "{{json .RepoDigests}}")
	if err != nil {
		return err
	}
	var digests []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(digestsOut)), &digests); err != nil {
		return fmt.Errorf("decode pushed image digests: %w", err)
	}
	prefix := s.registryHost + "/" + prebuiltRuntimeImagePrefix + "@sha256:"
	for _, ref := range digests {
		if strings.HasPrefix(ref, prefix) {
			s.imageRef = ref
			break
		}
	}
	if s.imageRef == "" {
		return fmt.Errorf("pushed image has no digest reference with prefix %q: %v", prefix, digests)
	}

	pinArgs := []string{
		"runtime-pin",
		"--source", configRepo,
		"--runtime", customRuntimeName,
		"--recipe", customRecipePath,
		"--image", s.imageRef,
		"--platforms", "linux/amd64",
		"--built-from-commit", prebuiltPinCommit,
		"--built-at", prebuiltPinTime,
		"--signature", "unsigned",
		"--harness-base", s.manifest.Reference(),
		"--allowed-registries", s.allowedRegistry(),
	}
	if out, err := runFactoryctl(ctx, root, factoryctlBin, pinArgs...); err != nil {
		return err
	} else {
		fmt.Fprintf(os.Stdout, "second-repo prebuilt-runtime: %s", out)
	}
	pinBytes, err := os.ReadFile(filepath.Join(configRepo, filepath.FromSlash(customPinPath)))
	if err != nil {
		return fmt.Errorf("read generated external pin: %w", err)
	}
	pinText := string(pinBytes)
	for _, want := range []string{"builder: external", "image: " + s.imageRef, "recipe_digest: " + s.recipeDigest} {
		if !strings.Contains(pinText, want) {
			return fmt.Errorf("external pin does not contain %q:\n%s", want, pinText)
		}
	}
	if strings.Contains(pinText, "build_id:") {
		return fmt.Errorf("external pin unexpectedly contains a platform build_id:\n%s", pinText)
	}
	if _, err := runFactoryctl(ctx, root, factoryctlBin, append(append([]string(nil), pinArgs...), "--check")...); err != nil {
		return fmt.Errorf("factoryctl runtime-pin --check failed on the freshly generated pin: %w", err)
	}
	disallowedArgs := append([]string(nil), pinArgs...)
	for i := range disallowedArgs {
		if disallowedArgs[i] == "--allowed-registries" {
			disallowedArgs[i+1] = prebuiltDisallowedRegistry(s.registryHost)
			break
		}
	}
	if _, err := runFactoryctl(ctx, root, factoryctlBin, append(disallowedArgs, "--check")...); err == nil {
		return fmt.Errorf("factoryctl runtime-pin accepted image %s with non-matching path allow-list %s", s.imageRef, prebuiltDisallowedRegistry(s.registryHost))
	} else if !strings.Contains(err.Error(), "not allowed; allowed: "+prebuiltDisallowedRegistry(s.registryHost)) {
		return fmt.Errorf("factoryctl runtime-pin rejected non-matching path allow-list for the wrong reason: %w", err)
	}
	fmt.Printf("second-repo prebuilt-runtime: ok: factoryctl runtime-context rendered the build context and runtime-pin wrote a checked external pin using host/path allow-list %s and rejected non-matching path %s\n",
		s.allowedRegistry(), prebuiltDisallowedRegistry(s.registryHost))
	return nil
}

func (s *customScenario) assertAllowListRejectsNonMatchingPath() error {
	configDir := filepath.Join(s.workDir, "config-repo")
	disallowed := prebuiltDisallowedRegistry(s.registryHost)
	_, err := factory.Load(configDir, factory.LoadOptions{
		HarnessBase:       s.manifest.Reference(),
		AllowedRegistries: []string{disallowed},
	})
	if err == nil {
		return fmt.Errorf("config loader accepted %s with non-matching path allow-list %s", s.imageRef, disallowed)
	}
	if !strings.Contains(err.Error(), "not allowed; allowed: "+disallowed) {
		return fmt.Errorf("config loader rejected non-matching path allow-list for the wrong reason: %w", err)
	}
	fmt.Printf("second-repo prebuilt-runtime: ok: config loader accepted host/path allow-list %s and rejected non-matching path %s\n",
		s.allowedRegistry(), disallowed)
	return nil
}

func (s *customScenario) cleanupPrebuiltImages() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if s.localTag != "" {
		_ = dockerRunQuiet(ctx, "image", "rm", "-f", s.localTag)
	}
	if s.registryHost != "" {
		_ = dockerRunQuiet(ctx, "image", "rm", "-f", s.registryHost+"/"+prebuiltRuntimeImagePrefix+":local")
	}
	if s.imageRef != "" {
		_ = dockerRunQuiet(ctx, "image", "rm", "-f", s.imageRef)
	}
}

// runtimeBuilderConfigWithEnv parses the deployment's runtime builder
// configuration with a controlled environment, matching process startup.
func runtimeBuilderConfigWithEnv(overrides map[string]string) (runtimebuild.Config, error) {
	keys := []string{
		"RUNTIME_BUILDER_ENABLED", "RUNTIME_BUILD_PROVIDER",
		"RUNTIME_IMAGE_REGISTRY", "RUNTIME_BUILD_REGISTRY",
		"RUNTIME_IMAGE_PREFIX", "RUNTIME_BUILD_IMAGE_PREFIX",
		"RUNTIME_HARNESS_BASE", "ALLOWED_IMAGE_REGISTRIES",
		"RUNTIME_BUILD_PLATFORM_REPOSITORY", "RUNTIME_BUILD_WORKFLOW_REF",
		"RUNTIME_BUILD_WORKFLOW_FILE", "RUNTIME_BUILD_CONFIG_REPOSITORY",
		"RUNTIME_BUILD_CONFIG_REPOSITORIES", "RUNTIME_BUILD_APP_SECRET",
		"RUNTIME_BUILD_ALLOWED_PRINCIPALS", "RUNTIME_BUILD_CONCURRENCY",
		"RUNTIME_BUILD_TIMEOUT", "RUNTIME_BUILD_POLL_INTERVAL",
	}
	previous := make(map[string]string, len(keys))
	for _, key := range keys {
		previous[key] = os.Getenv(key)
		if err := os.Unsetenv(key); err != nil {
			return runtimebuild.Config{}, err
		}
	}
	defer func() {
		for _, key := range keys {
			if previous[key] == "" {
				_ = os.Unsetenv(key)
			} else {
				_ = os.Setenv(key, previous[key])
			}
		}
	}()
	for key, value := range overrides {
		if err := os.Setenv(key, value); err != nil {
			return runtimebuild.Config{}, err
		}
	}
	return appconfig.RuntimeBuilder()
}

func verifyDisabledRuntimeBuilderConfig(registryHost, baseRef string) error {
	allowedRegistry := prebuiltAllowedRegistry(registryHost)
	imageRepository := registryHost + "/" + prebuiltRuntimeImagePrefix
	disallowedRegistry := prebuiltDisallowedRegistry(registryHost)
	cfg, err := runtimeBuilderConfigWithEnv(map[string]string{
		"RUNTIME_BUILDER_ENABLED":  "false",
		"RUNTIME_BUILD_PROVIDER":   runtimebuild.ProviderNone,
		"RUNTIME_HARNESS_BASE":     baseRef,
		"ALLOWED_IMAGE_REGISTRIES": allowedRegistry,
	})
	if err != nil {
		return fmt.Errorf("parse disabled runtime builder configuration: %w", err)
	}
	if cfg.Enabled || cfg.Provider != runtimebuild.ProviderNone || cfg.EffectiveEnabled() {
		return fmt.Errorf("runtime builder configuration = %+v, want disabled provider none", cfg)
	}
	if cfg.HarnessBase != baseRef {
		return fmt.Errorf("runtime builder harness base = %q, want %q", cfg.HarnessBase, baseRef)
	}
	if len(cfg.AllowedRegistries) != 1 || cfg.AllowedRegistries[0] != allowedRegistry {
		return fmt.Errorf("runtime builder allowed registries = %v, want [%s]", cfg.AllowedRegistries, allowedRegistry)
	}
	if !cfg.ImageRegistryAllowed(imageRepository) {
		return fmt.Errorf("runtime builder rejected allowed image repository %s under %s", imageRepository, allowedRegistry)
	}
	disallowedImage := disallowedRegistry + "/runtimes/" + customRuntimeName
	if cfg.ImageRegistryAllowed(disallowedImage) {
		return fmt.Errorf("runtime builder accepted non-matching repository %s under %s", disallowedImage, allowedRegistry)
	}
	fmt.Printf("second-repo prebuilt-runtime: ok: RUNTIME_BUILDER_ENABLED=false RUNTIME_BUILD_PROVIDER=none effective disabled with harness base %s and host/path registry allow-list %s (non-matching path rejected)\n",
		baseRef, allowedRegistry)
	return nil
}

func assertChartRuntimePullSecrets(ctx context.Context, root, registryHost, baseRef string) error {
	cmd := exec.CommandContext(ctx, "helm",
		"template", "agentarch", filepath.Join(root, "deploy"),
		"-n", "prod",
		"-f", filepath.Join(root, "deploy", "values-production.example.yaml"),
		"--set", "control-plane.factory.runtimeHarnessBase="+baseRef,
		"--set", "images.pullSecrets[0]=shared-pull",
		"--set", "images.pullSecrets[1].name=image-only",
		"--set", "control-plane.runtimeRegistries.pullSecrets[0]=runtime-only",
		"--set", "control-plane.runtimeRegistries.pullSecrets[1].name=shared-pull",
		"--set", "control-plane.runtimeRegistries.pullSecrets[2].name=runtime-two",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("render chart with runtime pull secrets: %w\n%s", err, strings.TrimSpace(string(output)))
	}
	if err := assertRuntimePullSecretManifest(string(output)); err != nil {
		return err
	}
	fmt.Printf("second-repo prebuilt-runtime: ok: chart merged images.pullSecrets and runtimeRegistries.pullSecrets on the runtime SandboxTemplate only (registry %s)\n",
		registryHost)
	return nil
}

func assertRuntimePullSecretManifest(rendered string) error {
	decoder := yaml.NewDecoder(strings.NewReader(rendered))
	var docs []map[string]any
	for {
		var doc map[string]any
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("decode rendered chart: %w", err)
		}
		if len(doc) > 0 {
			docs = append(docs, doc)
		}
	}
	find := func(kind, name string) map[string]any {
		for _, doc := range docs {
			if stringValue(doc["kind"]) == kind && stringValue(nested(doc, "metadata", "name")) == name {
				return doc
			}
		}
		return nil
	}
	sandbox := find("SandboxTemplate", "agent-run")
	if sandbox == nil {
		return errors.New("rendered chart has no agent-run SandboxTemplate")
	}
	gotSandbox := pullSecretNames(nested(sandbox, "spec", "podTemplate", "spec", "imagePullSecrets"))
	wantSandbox := []string{"shared-pull", "image-only", "runtime-only", "runtime-two"}
	if !sameStrings(gotSandbox, wantSandbox) {
		return fmt.Errorf("SandboxTemplate imagePullSecrets = %v, want %v", gotSandbox, wantSandbox)
	}
	for _, name := range []string{"agentarch-control-plane", "agentarch-control-plane-worker", "agentarch-control-plane-factory-sync"} {
		deployment := find("Deployment", name)
		if deployment == nil {
			return fmt.Errorf("rendered chart has no Deployment %s", name)
		}
		got := pullSecretNames(nested(deployment, "spec", "template", "spec", "imagePullSecrets"))
		want := []string{"shared-pull", "image-only"}
		if !sameStrings(got, want) {
			return fmt.Errorf("%s imagePullSecrets = %v, want %v", name, got, want)
		}
	}
	for _, doc := range docs {
		if stringValue(doc["kind"]) == "SandboxTemplate" && stringValue(nested(doc, "metadata", "name")) == "agent-run" {
			continue
		}
		raw, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "runtime-only") {
			return fmt.Errorf("runtime pull secret leaked onto %s/%s", stringValue(doc["kind"]), stringValue(nested(doc, "metadata", "name")))
		}
	}
	return nil
}

func nested(value any, keys ...string) any {
	current := value
	for _, key := range keys {
		m, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = m[key]
	}
	return current
}

func stringValue(value any) string {
	s, _ := value.(string)
	return s
}

func pullSecretNames(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		names = append(names, stringValue(m["name"]))
	}
	return names
}

type prebuiltInertBuilder struct {
	mu    sync.Mutex
	calls []string
}

func (b *prebuiltInertBuilder) record(method string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, method)
}

func (b *prebuiltInertBuilder) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls)
}

func (b *prebuiltInertBuilder) Dispatch(context.Context, runtimebuild.Build) (runtimebuild.WorkflowRun, error) {
	b.record("Dispatch")
	return runtimebuild.WorkflowRun{}, errors.New("unexpected runtime builder dispatch while disabled")
}

func (b *prebuiltInertBuilder) FindRun(context.Context, string) (runtimebuild.WorkflowRun, bool, error) {
	b.record("FindRun")
	return runtimebuild.WorkflowRun{}, false, errors.New("unexpected runtime builder FindRun while disabled")
}

func (b *prebuiltInertBuilder) GetRun(context.Context, int64) (runtimebuild.WorkflowRun, error) {
	b.record("GetRun")
	return runtimebuild.WorkflowRun{}, errors.New("unexpected runtime builder GetRun while disabled")
}

func (b *prebuiltInertBuilder) ListJobs(context.Context, int64) ([]runtimebuild.WorkflowJob, error) {
	b.record("ListJobs")
	return nil, errors.New("unexpected runtime builder ListJobs while disabled")
}

func (b *prebuiltInertBuilder) ListArtifacts(context.Context, int64) ([]runtimebuild.WorkflowArtifact, error) {
	b.record("ListArtifacts")
	return nil, errors.New("unexpected runtime builder ListArtifacts while disabled")
}

func (b *prebuiltInertBuilder) DownloadArtifact(context.Context, runtimebuild.WorkflowArtifact, int) ([]byte, error) {
	b.record("DownloadArtifact")
	return nil, errors.New("unexpected runtime builder DownloadArtifact while disabled")
}

func (b *prebuiltInertBuilder) GetJobLog(context.Context, int64, int) (string, error) {
	b.record("GetJobLog")
	return "", errors.New("unexpected runtime builder GetJobLog while disabled")
}

func (b *prebuiltInertBuilder) CancelRun(context.Context, int64) error {
	b.record("CancelRun")
	return errors.New("unexpected runtime builder CancelRun while disabled")
}

func assertDisabledRuntimeBuildAPI(ctx context.Context, registryHost, baseRef, recipeDigest string) error {
	baseImage, baseDigest := splitBaseRef(baseRef)
	allowedRegistry := prebuiltAllowedRegistry(registryHost)
	disabledCfg, err := runtimeBuilderConfigWithEnv(map[string]string{
		"RUNTIME_BUILDER_ENABLED":  "false",
		"RUNTIME_BUILD_PROVIDER":   runtimebuild.ProviderNone,
		"RUNTIME_HARNESS_BASE":     baseRef,
		"ALLOWED_IMAGE_REGISTRIES": allowedRegistry,
	})
	if err != nil {
		return fmt.Errorf("parse disabled runtime builder env: %w", err)
	}
	noneCfg := (runtimebuild.Config{
		Enabled:           true,
		Provider:          runtimebuild.ProviderNone,
		HarnessBase:       baseRef,
		AllowedRegistries: []string{allowedRegistry},
	}).Normalize()
	for _, tc := range []struct {
		name string
		cfg  runtimebuild.Config
	}{
		{"disabled", disabledCfg},
		{"provider-none", noneCfg},
	} {
		if err := assertDisabledRuntimeBuildAPICase(ctx, tc.name, tc.cfg, registryHost, baseImage, baseDigest, recipeDigest); err != nil {
			return err
		}
	}
	return nil
}

func splitBaseRef(ref string) (string, string) {
	at := strings.LastIndex(ref, "@")
	if at < 0 {
		return ref, ""
	}
	digest := strings.TrimPrefix(ref[at+1:], "sha256:")
	return ref[:at], digest
}

func assertDisabledRuntimeBuildAPICase(ctx context.Context, name string, cfg runtimebuild.Config,
	registryHost, baseImage, baseDigest, recipeDigest string) error {
	store := runtimebuild.NewMemoryStore()
	prepared := runtimebuild.PreparedBuild{
		Repository:      "agentarchdev/agentarch-config",
		RecipeCommit:    prebuiltPinCommit,
		RecipePath:      customRecipePath,
		Runtime:         customRuntimeName,
		RecipeDigest:    recipeDigest,
		RecipeYAML:      "name: " + customRuntimeName + "\n",
		BaseImage:       baseImage,
		BaseDigest:      baseDigest,
		Platforms:       []string{"linux/amd64"},
		Trigger:         runtimebuild.TriggerRequest,
		ImageRepository: registryHost + "/" + prebuiltRuntimeImagePrefix,
		RequestedBy:     runtimebuild.RequestedPrincipal("user-1", "tester"),
		RequestHash:     "prebuilt-proof-request-hash",
	}
	now := time.Now().UTC()
	build, created, err := store.CreateBuild(ctx, prepared, "prebuilt-proof-idempotency", now)
	if err != nil || !created {
		return fmt.Errorf("%s: seed queued build: created=%v err=%v", name, created, err)
	}
	baseStateBefore, err := store.GetBaseState(ctx)
	if err != nil {
		return fmt.Errorf("%s: read initial base state: %w", name, err)
	}
	builder := &prebuiltInertBuilder{}
	svc := runtimebuild.NewService(cfg, store, nil, builder, nil, "prebuilt-proof")
	svc.Worker = true
	if svc.Enabled() {
		return fmt.Errorf("%s: service reports enabled for %+v", name, cfg)
	}
	userAuth, err := auth.NewDev(prebuiltUserToken, "development")
	if err != nil {
		return err
	}
	mux := httpapi.New(httpapi.Deps{
		UserAuth:      userAuth,
		InternalAuth:  auth.NewInternal(prebuiltInternalToken),
		RuntimeBuilds: svc,
	})
	routes := []struct {
		method string
		path   string
		body   string
		user   bool
	}{
		{"POST", "/v1/runtime-builds", `{"repository":"agentarchdev/agentarch-config","commit":"` + prebuiltPinCommit + `","runtime":"` + customRuntimeName + `","recipe_path":"` + customRecipePath + `","platforms":["linux/amd64"]}`, true},
		{"GET", "/v1/runtime-builds", "", true},
		{"GET", "/v1/runtime-builds/" + build.ID, "", true},
		{"POST", "/v1/runtime-builds/" + build.ID + "/cancel", "", true},
		{"POST", "/v1/runtime-builds/" + build.ID + "/pin", "", true},
		{"POST", "/v1/internal/runtime-builds/base-updates", "", false},
		{"POST", "/v1/internal/runtime-builds/" + build.ID + "/poll", "", false},
	}
	for _, route := range routes {
		token := prebuiltInternalToken
		if route.user {
			token = prebuiltUserToken
		}
		rec := performRuntimeBuildRequest(mux, route.method, route.path, route.body, token, "prebuilt-proof-idem")
		if err := expectProblem(rec, http.StatusServiceUnavailable, prebuiltDisabledMessage); err != nil {
			return fmt.Errorf("%s: %s %s: %w", name, route.method, route.path, err)
		}
	}
	for _, route := range []struct {
		method string
		path   string
	}{
		{"GET", "/v1/runtime-builds"},
		{"POST", "/v1/runtime-builds"},
		{"GET", "/v1/runtime-builds/" + build.ID},
		{"POST", "/v1/runtime-builds/" + build.ID + "/cancel"},
		{"POST", "/v1/runtime-builds/" + build.ID + "/pin"},
	} {
		rec := performRuntimeBuildRequest(mux, route.method, route.path, "", "", "prebuilt-proof-idem")
		if err := expectProblem(rec, http.StatusUnauthorized, ""); err != nil {
			return fmt.Errorf("%s: unauthenticated %s %s: %w", name, route.method, route.path, err)
		}
	}
	for _, route := range []struct {
		method string
		path   string
	}{
		{"POST", "/v1/internal/runtime-builds/base-updates"},
		{"POST", "/v1/internal/runtime-builds/" + build.ID + "/poll"},
	} {
		rec := performRuntimeBuildRequest(mux, route.method, route.path, "", prebuiltUserToken, "")
		if err := expectProblem(rec, http.StatusUnauthorized, ""); err != nil {
			return fmt.Errorf("%s: user token on internal %s %s: %w", name, route.method, route.path, err)
		}
	}
	if err := svc.RunOnce(ctx); err != nil {
		return fmt.Errorf("%s: RunOnce while disabled: %w", name, err)
	}
	if builder.count() != 0 {
		return fmt.Errorf("%s: provider %q performed %d builder calls while disabled", name, cfg.Provider, builder.count())
	}
	list, failure := store.ListBuilds(ctx, runtimebuild.ListFilter{})
	if failure != nil {
		return fmt.Errorf("%s: list seeded builds: %v", name, failure)
	}
	if len(list.Items) != 1 || list.Items[0].ID != build.ID || list.Items[0].Status != runtimebuild.StatusQueued {
		return fmt.Errorf("%s: seeded build changed while disabled: %+v", name, list.Items)
	}
	baseStateAfter, err := store.GetBaseState(ctx)
	if err != nil {
		return fmt.Errorf("%s: read final base state: %w", name, err)
	}
	if baseStateAfter != baseStateBefore {
		return fmt.Errorf("%s: base state changed while disabled: %+v -> %+v", name, baseStateBefore, baseStateAfter)
	}
	fmt.Printf("second-repo prebuilt-runtime: ok: %s (provider=%s) build API returned 503 %q on create/read/list/cancel/pin/internal-poll/base-update, 401 unauthenticated, and caused zero builder calls or build/base mutations\n",
		name, cfg.Provider, prebuiltDisabledMessage)
	return nil
}

func performRuntimeBuildRequest(mux http.Handler, method, path, body, token, idempotencyKey string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	return recorder
}

func expectProblem(recorder *httptest.ResponseRecorder, status int, detail string) error {
	if recorder.Code != status {
		return fmt.Errorf("status = %d, want %d; body %s", recorder.Code, status, recorder.Body.String())
	}
	var problem map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
		return fmt.Errorf("decode problem body %q: %w", recorder.Body.String(), err)
	}
	if got := problem["status"]; got != float64(status) {
		return fmt.Errorf("problem status = %v, want %d; body %s", got, status, recorder.Body.String())
	}
	if _, ok := problem["title"]; !ok {
		return fmt.Errorf("problem has no title: %s", recorder.Body.String())
	}
	if detail != "" {
		if got := problem["detail"]; got != detail {
			return fmt.Errorf("problem detail = %v, want %q; body %s", got, detail, recorder.Body.String())
		}
	}
	return nil
}
