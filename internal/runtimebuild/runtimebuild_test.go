package runtimebuild

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

const (
	testHarnessRepo  = "ghcr.io/agentarchdev/agentarch/harness-base"
	testBaseDigest   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testBaseRef      = testHarnessRepo + "@" + testBaseDigest
	testImageDigest  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testCommit       = "8af1200a1b2c3d4e5f60718293a4b5c6d7e8f901"
	testRepo         = "agentarchdev/agentarch-config"
	testRuntime      = "workbench"
	testRecipeDigest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

func testRecipeYAML(name, base string, platforms ...string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "name: %s\n", name)
	fmt.Fprintf(&b, "base: %s\n", base)
	b.WriteString("setup:\n  - echo hello\n")
	if len(platforms) > 0 {
		b.WriteString("platforms:\n")
		for _, p := range platforms {
			fmt.Fprintf(&b, "  - %s\n", p)
		}
	}
	return []byte(b.String())
}

func testConfig() Config {
	return Config{
		Enabled:            true,
		PlatformRepository: "agentarchdev/agentarch",
		WorkflowRef:        "main",
		WorkflowFile:       "runtime-build.yml",
		Registry:           "ghcr.io",
		ImagePrefix:        "agentarchdev/agentarch/runtimes",
		HarnessBase:        testBaseRef,
		ConfigRepository:   testRepo,
		ConfigRepositories: []string{"repocompanion/agentarch-config"},
		AllowedRegistries:  []string{"ghcr.io"},
		Concurrency:        1,
		BuildTimeout:       45 * time.Minute,
		PollInterval:       10 * time.Second,
		AllowedPrincipals:  []string{"alice"},
	}.Normalize()
}

type fakeReader struct {
	commits       map[string]bool
	files         map[string][]byte // repo|ref|path
	readFails     map[string]int    // repo|ref|path -> remaining transient failures
	defaultBranch string
}

func newFakeReader() *fakeReader {
	return &fakeReader{commits: map[string]bool{}, files: map[string][]byte{}, readFails: map[string]int{}, defaultBranch: "main"}
}

func (f *fakeReader) failReadOnce(repo, ref, path string) {
	f.readFails[repo+"|"+ref+"|"+path]++
}

func (f *fakeReader) put(repo, ref, path string, raw []byte) {
	f.files[repo+"|"+ref+"|"+path] = raw
	f.commits[repo+"|"+ref] = true
}

func (f *fakeReader) markCommit(repo, commit string) {
	f.commits[repo+"|"+commit] = true
}

func (f *fakeReader) ReadRecipe(_ context.Context, repo, commit, path string) ([]byte, error) {
	key := repo + "|" + commit + "|" + path
	if remaining := f.readFails[key]; remaining > 0 {
		f.readFails[key] = remaining - 1
		return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "transient config-repository read failure"}
	}
	if !f.commits[repo+"|"+commit] {
		return nil, &RecipeReadError{Kind: "commit_not_found", Detail: "commit not found"}
	}
	raw, ok := f.files[repo+"|"+commit+"|"+path]
	if !ok {
		return nil, &RecipeReadError{Kind: "recipe_not_found", Detail: "recipe not found"}
	}
	return raw, nil
}

func (f *fakeReader) DefaultBranch(_ context.Context, repo string) (string, error) {
	return f.defaultBranch, nil
}

func (f *fakeReader) BranchHead(_ context.Context, repo, branch string) (string, error) {
	if branch != f.defaultBranch {
		return "", &RecipeReadError{Kind: "recipe_not_found", Detail: "branch not found"}
	}
	for key := range f.files {
		parts := strings.SplitN(key, "|", 3)
		if len(parts) == 3 && parts[0] == repo && parts[1] == branch {
			_ = parts
		}
	}
	// Tests key files by the branch name itself, so main's head is "main".
	return f.defaultBranch, nil
}

func (f *fakeReader) ListRecipes(_ context.Context, repo, ref string) ([]string, error) {
	seen := map[string]bool{}
	for key := range f.files {
		parts := strings.SplitN(key, "|", 3)
		if len(parts) != 3 || parts[0] != repo || parts[1] != ref {
			continue
		}
		path := parts[2]
		if strings.HasPrefix(path, "runtimes/") && strings.HasSuffix(path, ".yaml") &&
			!strings.HasPrefix(path, "runtimes/pins/") {
			name := strings.TrimSuffix(strings.TrimPrefix(path, "runtimes/"), ".yaml")
			if !strings.Contains(name, "/") {
				seen[name] = true
			}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sortStrings(names)
	return names, nil
}

func (f *fakeReader) PathExists(_ context.Context, repo, ref, path string) (bool, error) {
	_, ok := f.files[repo+"|"+ref+"|"+path]
	return ok, nil
}

type fakeBuilder struct {
	mu          sync.Mutex
	dispatched  []Build
	dispatchErr error
	runs        map[int64]WorkflowRun
	nextRunID   int64
	jobs        []WorkflowJob
	artifacts   []WorkflowArtifact
	artifactZip []byte
	logText     string
	getRunErr   error
	findRunErr  error
	downloadErr error
	cancelCalls []int64
}

func newFakeBuilder() *fakeBuilder {
	return &fakeBuilder{runs: map[int64]WorkflowRun{}, nextRunID: 100}
}

func (f *fakeBuilder) Dispatch(_ context.Context, build Build) (WorkflowRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dispatchErr != nil {
		return WorkflowRun{}, f.dispatchErr
	}
	f.dispatched = append(f.dispatched, build)
	f.nextRunID++
	run := WorkflowRun{ID: f.nextRunID, Status: "queued", DisplayTitle: RunTitle(build.ID),
		HTMLURL: "https://github.com/agentarchdev/agentarch/actions/runs/1"}
	f.runs[run.ID] = run
	return run, nil
}

func (f *fakeBuilder) FindRun(_ context.Context, buildID string) (WorkflowRun, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.findRunErr != nil {
		return WorkflowRun{}, false, f.findRunErr
	}
	for _, run := range f.runs {
		if run.DisplayTitle == RunTitle(buildID) {
			return run, true, nil
		}
	}
	return WorkflowRun{}, false, nil
}

func (f *fakeBuilder) setRun(run WorkflowRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[run.ID] = run
}

func (f *fakeBuilder) GetRun(_ context.Context, runID int64) (WorkflowRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getRunErr != nil {
		return WorkflowRun{}, f.getRunErr
	}
	run, ok := f.runs[runID]
	if !ok {
		return WorkflowRun{}, &GitHubError{Method: "GET", Path: "/runs", StatusCode: http.StatusNotFound}
	}
	return run, nil
}

func (f *fakeBuilder) ListJobs(_ context.Context, _ int64) ([]WorkflowJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowJob(nil), f.jobs...), nil
}

func (f *fakeBuilder) ListArtifacts(_ context.Context, _ int64) ([]WorkflowArtifact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WorkflowArtifact(nil), f.artifacts...), nil
}

func (f *fakeBuilder) DownloadArtifact(_ context.Context, _ WorkflowArtifact, _ int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.downloadErr != nil {
		return nil, f.downloadErr
	}
	return f.artifactZip, nil
}

func (f *fakeBuilder) GetJobLog(_ context.Context, _ int64, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logText, nil
}

func (f *fakeBuilder) CancelRun(_ context.Context, runID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalls = append(f.cancelCalls, runID)
	return nil
}

func makeResultZip(t *testing.T, result BuildResult) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(ArtifactName + ".json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func successResult(build Build) BuildResult {
	return BuildResult{
		BuildID:         build.ID,
		RuntimeName:     build.Recipe.Name,
		RecipeDigest:    build.Recipe.Digest,
		BaseImage:       build.Base.Image,
		BaseDigest:      build.Base.Digest,
		Platforms:       append([]string(nil), build.Platforms.Requested...),
		ImageRepository: build.ImageRepository,
		ImageDigest:     testImageDigest,
		PlatformDigests: map[string]string{
			"linux/amd64": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
			"linux/arm64": "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		},
		ProvenanceRef:   "inline in image",
		SBOMRef:         "inline in image",
		SignatureStatus: SignatureSigned,
		Status:          ResultSuccess,
	}
}

// --- fake PinGitHub ---

type fakePinGitHub struct {
	branches   map[string]map[string][]byte
	branchSHAs map[string]string
	prs        map[int]PullRequest
	nextPR     int
	defaultRef string
	defaultSHA string
	recipePath string
	recipeRaw  []byte
	getFileErr error
	createErr  error
	calls      []string
}

func newFakePinGitHub(recipePath string, recipe []byte) *fakePinGitHub {
	return &fakePinGitHub{
		branches:   map[string]map[string][]byte{},
		branchSHAs: map[string]string{},
		prs:        map[int]PullRequest{},
		nextPR:     10,
		defaultRef: "main",
		defaultSHA: "main-head-sha",
		recipePath: recipePath,
		recipeRaw:  recipe,
	}
}

func (f *fakePinGitHub) DefaultBranchHead(_ context.Context, _ string) (string, string, error) {
	f.calls = append(f.calls, "default-branch-head")
	return f.defaultRef, f.defaultSHA, nil
}

func (f *fakePinGitHub) BranchHeadInfo(_ context.Context, _ string, branch string) (string, bool, error) {
	f.calls = append(f.calls, "branch-head:"+branch)
	sha, ok := f.branchSHAs[branch]
	return sha, ok, nil
}

func (f *fakePinGitHub) GetFile(_ context.Context, _ string, ref, path string) (RemoteFile, bool, error) {
	f.calls = append(f.calls, "get:"+ref+":"+path)
	if f.getFileErr != nil {
		return RemoteFile{}, false, f.getFileErr
	}
	if (ref == f.defaultRef || ref == f.defaultSHA) && path == f.recipePath {
		return RemoteFile{Path: path, SHA: "recipe-sha", Content: f.recipeRaw, Exists: true}, true, nil
	}
	if files, ok := f.branches[ref]; ok {
		if content, ok := files[path]; ok {
			return RemoteFile{Path: path, SHA: "sha-" + path, Content: content, Exists: true}, true, nil
		}
	}
	return RemoteFile{Path: path}, false, nil
}

func (f *fakePinGitHub) CreateBranch(_ context.Context, _ string, branch, sha string) error {
	f.calls = append(f.calls, "create-branch:"+branch)
	f.branches[branch] = map[string][]byte{}
	f.branchSHAs[branch] = sha
	return nil
}

func (f *fakePinGitHub) PutFile(_ context.Context, _ string, branch, path, _ string, content []byte, _ string) error {
	f.calls = append(f.calls, "put:"+branch+":"+path)
	if branch == f.defaultRef {
		return errors.New("proposer must never write the default branch")
	}
	if f.branches[branch] == nil {
		f.branches[branch] = map[string][]byte{}
	}
	f.branches[branch][path] = append([]byte(nil), content...)
	return nil
}

func (f *fakePinGitHub) ListOpenPRs(_ context.Context, _ string) ([]PullRequest, error) {
	f.calls = append(f.calls, "list-prs")
	var out []PullRequest
	for _, pr := range f.prs {
		if pr.State == "open" {
			out = append(out, pr)
		}
	}
	return out, nil
}

func (f *fakePinGitHub) CreatePR(_ context.Context, _ string, title, body, head, base string) (PullRequest, error) {
	f.calls = append(f.calls, "create-pr:"+head)
	if f.createErr != nil {
		return PullRequest{}, f.createErr
	}
	f.nextPR++
	pr := PullRequest{Number: f.nextPR, HTMLURL: fmt.Sprintf("https://github.com/%s/pull/%d", testRepo, f.nextPR),
		Title: title, Body: body, State: "open"}
	pr.Head.Ref = head
	pr.Base.Ref = base
	f.prs[pr.Number] = pr
	return pr, nil
}

func (f *fakePinGitHub) UpdatePR(_ context.Context, _ string, number int, title, body string) (PullRequest, error) {
	f.calls = append(f.calls, fmt.Sprintf("update-pr:%d", number))
	pr := f.prs[number]
	pr.Title = title
	pr.Body = body
	f.prs[number] = pr
	return pr, nil
}

func (f *fakePinGitHub) ClosePR(_ context.Context, _ string, number int) error {
	f.calls = append(f.calls, fmt.Sprintf("close-pr:%d", number))
	pr := f.prs[number]
	pr.State = "closed"
	f.prs[number] = pr
	return nil
}

func (f *fakePinGitHub) AddLabel(_ context.Context, _ string, number int, label string) error {
	f.calls = append(f.calls, fmt.Sprintf("label:%d:%s", number, label))
	return nil
}

// --- validation tests ---

func TestValidateCreate(t *testing.T) {
	cfg := testConfig()
	reader := newFakeReader()
	reader.markCommit(testRepo, testCommit)
	recipe := testRecipeYAML(testRuntime, testBaseRef)
	reader.put(testRepo, testCommit, "runtimes/workbench.yaml", recipe)

	prepared, failure := ValidateCreate(context.Background(), cfg, reader, CreateRequest{
		Commit: testCommit, Runtime: testRuntime,
	}, RequestedBy{Subject: "sub", Login: "alice"})
	if failure != nil {
		t.Fatalf("unexpected failure: %v", failure)
	}
	if prepared.RecipeDigest != factory.RecipeDigest(recipe) {
		t.Fatalf("recipe digest = %s", prepared.RecipeDigest)
	}
	if prepared.BaseImage != testHarnessRepo || prepared.BaseDigest != testBaseDigest {
		t.Fatalf("base = %+v", prepared.BaseImage)
	}
	if strings.Join(prepared.Platforms, ",") != "linux/amd64,linux/arm64" {
		t.Fatalf("platforms = %v", prepared.Platforms)
	}

	// Explicit subset without arm64.
	prepared, failure = ValidateCreate(context.Background(), cfg, reader, CreateRequest{
		Commit: testCommit, Runtime: testRuntime, Platforms: []string{"linux/amd64"},
	}, RequestedBy{})
	if failure != nil || strings.Join(prepared.Platforms, ",") != "linux/amd64" {
		t.Fatalf("subset failure=%v platforms=%v", failure, prepared.Platforms)
	}

	cases := []struct {
		name   string
		req    CreateRequest
		reason string
		status int
	}{
		{"missing runtime", CreateRequest{Commit: testCommit}, "bad_request", 422},
		{"bad runtime name", CreateRequest{Commit: testCommit, Runtime: "Bad_Name"}, "bad_request", 422},
		{"short commit", CreateRequest{Commit: "abc", Runtime: testRuntime}, "bad_request", 422},
		{"non-hex commit", CreateRequest{Commit: strings.Repeat("z", 40), Runtime: testRuntime}, "bad_request", 422},
		{"unknown repository", CreateRequest{Commit: testCommit, Runtime: testRuntime, Repository: "evil/repo"}, "bad_request", 422},
		{"recipe outside runtimes", CreateRequest{Commit: testCommit, Runtime: testRuntime, RecipePath: "other/x.yaml"}, "bad_request", 422},
		{"recipe traversal", CreateRequest{Commit: testCommit, Runtime: testRuntime, RecipePath: "runtimes/../x.yaml"}, "bad_request", 422},
		{"platforms missing amd64", CreateRequest{Commit: testCommit, Runtime: testRuntime, Platforms: []string{"linux/arm64"}}, "platforms_invalid", 422},
		{"unsupported platform", CreateRequest{Commit: testCommit, Runtime: testRuntime, Platforms: []string{"linux/amd64", "linux/s390x"}}, "platforms_invalid", 422},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, failure := ValidateCreate(context.Background(), cfg, reader, tc.req, RequestedBy{})
			if failure == nil {
				t.Fatalf("expected failure")
			}
			if failure.Reason != tc.reason || failure.Status != tc.status {
				t.Fatalf("got %d/%s (%s), want %d/%s", failure.Status, failure.Reason, failure.Message, tc.status, tc.reason)
			}
		})
	}
}

func TestValidateCreateRecipeFailures(t *testing.T) {
	cfg := testConfig()
	cases := []struct {
		name   string
		recipe []byte
		reason string
	}{
		{"name mismatch", testRecipeYAML("other", testBaseRef), "recipe_name_mismatch"},
		{"stale base digest", testRecipeYAML(testRuntime, testHarnessRepo+"@sha256:1234567890123456789012345678901234567890123456789012345678901234"), "base_digest_mismatch"},
		{"non harness base", testRecipeYAML(testRuntime, "docker.io/library/alpine@sha256:1234567890123456789012345678901234567890123456789012345678901234"), "base_not_harness"},
		{"secret literal", []byte("name: workbench\nbase: " + testBaseRef + "\nsetup:\n  - export TOKEN=ghp_abcdefghijklmnop\n"), "secret_like_literal"},
		{"invalid yaml field", []byte("name: workbench\nbase: " + testBaseRef + "\nunknown: true\n"), "recipe_invalid"},
		{"too large", append(testRecipeYAML(testRuntime, testBaseRef), bytes.Repeat([]byte("#"), factory.MaxRecipeBytes)...), "recipe_too_large"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := newFakeReader()
			reader.markCommit(testRepo, testCommit)
			reader.put(testRepo, testCommit, "runtimes/workbench.yaml", tc.recipe)
			_, failure := ValidateCreate(context.Background(), cfg, reader,
				CreateRequest{Commit: testCommit, Runtime: testRuntime}, RequestedBy{})
			if failure == nil || failure.Reason != tc.reason {
				t.Fatalf("got %v, want reason %s", failure, tc.reason)
			}
		})
	}
	// Registry allow-list fails closed.
	reader := newFakeReader()
	reader.markCommit(testRepo, testCommit)
	reader.put(testRepo, testCommit, "runtimes/workbench.yaml", testRecipeYAML(testRuntime, testBaseRef))
	noRegistry := cfg
	noRegistry.AllowedRegistries = nil
	if _, failure := ValidateCreate(context.Background(), noRegistry, reader,
		CreateRequest{Commit: testCommit, Runtime: testRuntime}, RequestedBy{}); failure == nil || failure.Reason != "registry_not_allowed" {
		t.Fatalf("empty allowlist: got %v", failure)
	}
	// Fetch failures.
	reader2 := newFakeReader()
	if _, failure := ValidateCreate(context.Background(), cfg, reader2,
		CreateRequest{Commit: testCommit, Runtime: testRuntime}, RequestedBy{}); failure == nil || failure.Reason != "commit_not_found" {
		t.Fatalf("missing commit: got %v", failure)
	}
	reader3 := newFakeReader()
	reader3.markCommit(testRepo, testCommit)
	if _, failure := ValidateCreate(context.Background(), cfg, reader3,
		CreateRequest{Commit: testCommit, Runtime: testRuntime}, RequestedBy{}); failure == nil || failure.Reason != "recipe_not_found" {
		t.Fatalf("missing recipe: got %v", failure)
	}
}

// --- generation tests ---

func TestGenerateDockerfileAndSetup(t *testing.T) {
	recipe := factory.Recipe{
		Name: "workbench",
		Base: testBaseRef,
		Setup: []string{
			"apt-get update",
			"echo \"step\"",
		},
		Env: map[string]string{
			"B": "plain",
			"A": "line1\nline2 \"quoted\" $HOME \\",
		},
	}
	base := BaseRef{Image: testHarnessRepo, Digest: testBaseDigest}
	dockerfile := GenerateDockerfile(recipe, base, testRecipeDigest, testCommit)

	lines := strings.Split(strings.TrimSpace(dockerfile), "\n")
	if lines[0] != "FROM "+testBaseRef {
		t.Fatalf("first line = %q", lines[0])
	}
	if lines[1] != "USER 0" {
		t.Fatalf("second line = %q", lines[1])
	}
	if !strings.HasSuffix(lines[len(lines)-1], "USER 65534") {
		t.Fatalf("last line = %q", lines[len(lines)-1])
	}
	for _, want := range []string{
		`LABEL dev.agentarch.runtime.name="workbench"`,
		`LABEL dev.agentarch.runtime.recipe.digest="` + testRecipeDigest + `"`,
		`LABEL org.opencontainers.image.revision="` + testCommit + `"`,
		`ENV A="line1\nline2 \"quoted\" \$HOME \\"`,
		`ENV B="plain"`,
		"COPY setup.sh /tmp/agentarch-setup.sh",
		"RUN sh /tmp/agentarch-setup.sh",
		"RUN rm -f /tmp/agentarch-setup.sh",
	} {
		if !strings.Contains(dockerfile, want) {
			t.Fatalf("dockefile missing %q:\n%s", want, dockerfile)
		}
	}
	// No line other than the platform-controlled ones may begin with EXPOSE,
	// ENTRYPOINT, CMD, FROM, USER, ARG or SHELL.
	for _, line := range lines {
		for _, instruction := range []string{"FROM ", "USER ", "ENTRYPOINT", "CMD ", "EXPOSE ", "ARG ", "SHELL "} {
			if strings.HasPrefix(line, instruction) &&
				line != "FROM "+testBaseRef && line != "USER 0" && line != "USER 65534" {
				t.Fatalf("unexpected instruction line %q", line)
			}
		}
	}
	setup := GenerateSetupScript(recipe)
	if !strings.HasPrefix(setup, "#!/bin/sh\nset -eu\n") {
		t.Fatalf("setup script header: %q", setup)
	}
	if !strings.Contains(setup, "echo \"agentarch-setup-step ${agentarch_platform} 1\"\napt-get update\n") {
		t.Fatalf("setup script commands:\n%s", setup)
	}
	if !strings.HasSuffix(setup, "echo \"agentarch-setup-complete ${agentarch_platform}\"\n") {
		t.Fatalf("setup script lacks completion marker:\n%s", setup)
	}
}

func TestRenderPinValidatedByFactory(t *testing.T) {
	raw := testRecipeYAML(testRuntime, testBaseRef)
	recipe, errs := factory.ValidateRecipe("runtimes/workbench.yaml", raw, factory.RecipeValidationOptions{
		HarnessBase: testBaseRef, ExpectedName: testRuntime,
	})
	if len(errs) > 0 {
		t.Fatalf("recipe invalid: %v", errs)
	}
	pinBytes, err := RenderPin(PinInput{
		Runtime:      testRuntime,
		RecipePath:   "runtimes/workbench.yaml",
		RecipeDigest: factory.RecipeDigest(raw),
		Base:         testBaseRef,
		Image:        "ghcr.io/agentarchdev/agentarch/runtimes/workbench@" + testImageDigest,
		Platforms:    []string{"linux/amd64", "linux/arm64"},
		BuildID:      "rb_1234",
		BuiltFrom:    testCommit,
		BuiltAt:      "2026-12-17T12:00:00Z",
		Provenance:   "inline in image",
		SBOM:         "inline in image",
		Signature:    SignatureSigned,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pinBytes), "platforms: [linux/amd64, linux/arm64]") {
		t.Fatalf("pin platforms not flow style:\n%s", pinBytes)
	}
	if _, errs := factory.ValidatePin("runtimes/pins/workbench.yaml", pinBytes, testRuntime, recipe,
		factory.RecipeDigest(raw), []string{"ghcr.io"}, testBaseRef); len(errs) > 0 {
		t.Fatalf("factory rejected rendered pin: %v\n%s", errs, pinBytes)
	}
	// Changing recipe bytes invalidates the pin (activation contract).
	changed := append(append([]byte(nil), raw...), []byte("# changed\n")...)
	if _, errs := factory.ValidatePin("runtimes/pins/workbench.yaml", pinBytes, testRuntime, recipe,
		factory.RecipeDigest(changed), []string{"ghcr.io"}, testBaseRef); len(errs) == 0 {
		t.Fatalf("pin accepted a stale recipe digest")
	}
	if !strings.Contains(string(pinBytes), "build_id: rb_1234") || strings.Contains(string(pinBytes), "builder:") {
		t.Fatalf("builder pin must keep build_id and omit builder:\n%s", pinBytes)
	}
}

func TestRenderPinRejectsInvalidMetadataBounds(t *testing.T) {
	base := PinInput{
		Runtime:      testRuntime,
		RecipePath:   "runtimes/workbench.yaml",
		RecipeDigest: testRecipeDigest,
		Base:         testBaseRef,
		Image:        "ghcr.io/agentarchdev/agentarch/runtimes/workbench@" + testImageDigest,
		Platforms:    []string{"linux/amd64", "linux/arm64"},
		BuildID:      "rb_1234",
	}
	if _, err := RenderPin(base); err != nil {
		t.Fatalf("RenderPin(valid) error: %v", err)
	}
	oversized := base
	oversized.BuildID = strings.Repeat("x", factory.MaxPinBuildIDBytes+1)
	if _, err := RenderPin(oversized); err == nil || !strings.Contains(err.Error(), "build_id") {
		t.Fatalf("RenderPin(oversized build_id) = %v, want build_id error", err)
	}
	secret := base
	secret.Provenance = "ghp_abcdefghijklmnopqrstuvwxyz0123"
	if _, err := RenderPin(secret); err == nil || !strings.Contains(err.Error(), "provenance") {
		t.Fatalf("RenderPin(secret provenance) = %v, want provenance error", err)
	}
	badSignature := base
	badSignature.Signature = "verified"
	if _, err := RenderPin(badSignature); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("RenderPin(invalid signature) = %v, want signature error", err)
	}
}

func TestScrubAndTruncate(t *testing.T) {
	raw := "Authorization: Bearer abcdefghijklmnop\nGH_TOKEN=ghp_abcdefgh12345678\nkey=sk-abcdefgh12345678\ndocker login ghcr.io -u me -p secret\n-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----"
	scrubbed := Scrub(raw)
	for _, forbidden := range []string{"ghp_abcdefgh12345678", "sk-abcdefgh12345678", "abcdefghijklmnop", "BEGIN RSA PRIVATE KEY", "ghcr.io -u me"} {
		if strings.Contains(scrubbed, forbidden) {
			t.Fatalf("scrub left %q in %q", forbidden, scrubbed)
		}
	}
	if got := Truncate("abcdefghij", 4); len(got) > 4 {
		t.Fatalf("truncate = %q", got)
	}
	if got := TrimTail("0123456789", 4); got != "...(truncated)...\n6789" {
		t.Fatalf("trim tail = %q", got)
	}
}

// --- service/worker tests ---

func newTestService(t *testing.T) (*Service, *fakeReader, *fakeBuilder, *fakePinGitHub) {
	t.Helper()
	cfg := testConfig()
	reader := newFakeReader()
	reader.markCommit(testRepo, testCommit)
	recipe := testRecipeYAML(testRuntime, testBaseRef)
	reader.put(testRepo, testCommit, "runtimes/workbench.yaml", recipe)
	reader.put(testRepo, "main", "runtimes/workbench.yaml", recipe)
	builder := newFakeBuilder()
	pin := newFakePinGitHub("runtimes/workbench.yaml", recipe)
	proposer := &PinProposer{GitHub: pin, Now: func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }}
	svc := NewService(cfg, NewMemoryStore(), reader, builder, proposer, "test-owner")
	clock := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return clock }
	return svc, reader, builder, pin
}

func createTestBuild(t *testing.T, svc *Service, key string) Build {
	t.Helper()
	build, failure := svc.Create(context.Background(), CreateRequest{
		Commit: testCommit, Runtime: testRuntime,
	}, RequestedBy{Subject: "sub-1", Login: "alice"}, key)
	if failure != nil {
		t.Fatalf("create: %v (%s)", failure, failure.Message)
	}
	return build
}

func advanceClock(svc *Service, d time.Duration) {
	current := svc.Now()
	svc.Now = func() time.Time { return current.Add(d) }
}

func TestCreateIdempotencyAndConflict(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	if build.Status != StatusQueued || build.Stage != StageQueued || build.ID == "" {
		t.Fatalf("created build = %+v", build)
	}
	replay := createTestBuild(t, svc, "key-1")
	if replay.ID != build.ID {
		t.Fatalf("idempotent replay returned new build %s vs %s", replay.ID, build.ID)
	}
	// Same key, different body -> conflict.
	_, failure := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: testRuntime, Platforms: []string{"linux/amd64"}},
		RequestedBy{}, "key-1")
	if failure == nil || failure.Status != http.StatusConflict {
		t.Fatalf("conflict failure = %v", failure)
	}
	// Different key, identical content -> returns existing build.
	same := createTestBuild(t, svc, "key-2")
	if same.ID != build.ID {
		t.Fatalf("duplicate content returned new build %s vs %s", same.ID, build.ID)
	}
	// The content-duplicate key is also bound to its request body: reusing it
	// with different content is a 409, not a new build.
	_, failure = svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: testRuntime, Platforms: []string{"linux/amd64"}},
		RequestedBy{}, "key-2")
	if failure == nil || failure.Status != http.StatusConflict {
		t.Fatalf("content-duplicate key reuse failure = %v", failure)
	}
	// Different content for the same runtime while active -> 409.
	otherRecipe := testRecipeYAML(testRuntime, testBaseRef)
	otherRecipe = append(otherRecipe, []byte("# v2\n")...)
	svc.Reader.(*fakeReader).put(testRepo, testCommit, "runtimes/other.yaml", otherRecipe) // unused
	reader := svc.Reader.(*fakeReader)
	reader.put(testRepo, testCommit, "runtimes/workbench.yaml", otherRecipe)
	_, failure = svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: testRuntime}, RequestedBy{}, "key-3")
	if failure == nil || failure.Status != http.StatusConflict {
		t.Fatalf("active conflict failure = %v", failure)
	}
}

func TestWorkerDispatchPollPinSuccess(t *testing.T) {
	svc, _, builder, pin := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, build.ID)
	if got.Status != StatusDispatching || got.WorkflowRunID == 0 {
		t.Fatalf("after dispatch: %+v", got)
	}
	if len(builder.dispatched) != 1 {
		t.Fatalf("dispatched %d times", len(builder.dispatched))
	}
	// Inputs must not include a config token or platform secret.
	inputs := DispatchInputs(got, TimeoutMinutes(svc.Config.BuildTimeout))
	if len(inputs) != 9 {
		t.Fatalf("dispatch inputs = %v", inputs)
	}
	for _, key := range []string{"build_id", "runtime_name", "recipe_b64", "recipe_digest", "base_image", "base_digest", "platforms", "image_repository", "timeout_minutes"} {
		if _, ok := inputs[key]; !ok {
			t.Fatalf("missing input %s", key)
		}
	}
	if inputs["timeout_minutes"] != "45" {
		t.Fatalf("timeout_minutes = %q, want 45", inputs["timeout_minutes"])
	}
	if decoded, _ := base64.StdEncoding.DecodeString(inputs["recipe_b64"]); string(decoded) != string(testRecipeYAML(testRuntime, testBaseRef)) {
		t.Fatalf("recipe_b64 mismatch")
	}

	// Poll while running -> building, lease released so the next tick polls.
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.Get(ctx, build.ID)
	if got.Status != StatusBuilding {
		t.Fatalf("after running poll: status=%s", got.Status)
	}
	if len(pin.calls) != 0 {
		t.Fatalf("pin calls before success: %v", pin.calls)
	}

	// Finish run with a valid artifact.
	result := successResult(got)
	builder.setRun(WorkflowRun{ID: got.WorkflowRunID, Status: "completed", Conclusion: "success",
		DisplayTitle: RunTitle(got.ID), HTMLURL: "https://github.com/agentarchdev/agentarch/actions/runs/1"})
	builder.artifacts = []WorkflowArtifact{{ID: 55, Name: ArtifactName, SizeInBytes: 100}}
	builder.artifactZip = makeResultZip(t, result)
	builder.jobs = []WorkflowJob{{ID: 77, Name: "build", Conclusion: "success"}}
	builder.logText = "building... token ghp_abcdefghijklmnop should be scrubbed"
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.Get(ctx, build.ID)
	if got.Status != StatusSucceeded {
		t.Fatalf("final status = %s failure=%+v", got.Status, got.Failure)
	}
	if got.Image.Digest != testImageDigest || got.Pin.State != PinOpen || got.Pin.PRNumber == 0 {
		t.Fatalf("final build = %+v", got)
	}
	if got.Image.Reference != "ghcr.io/agentarchdev/agentarch/runtimes/workbench@"+testImageDigest {
		t.Fatalf("image reference = %s", got.Image.Reference)
	}
	if strings.Contains(got.LogsExcerpt, "ghp_abcdefghijklmnop") {
		t.Fatalf("log leaked token: %s", got.LogsExcerpt)
	}
	if got.Signature != SignatureSigned || got.BuiltAt == nil {
		t.Fatalf("signature/built_at = %s/%v", got.Signature, got.BuiltAt)
	}
	if len(got.Platforms.Actual) != 2 {
		t.Fatalf("actual platforms = %v", got.Platforms.Actual)
	}
	// Second tick is a no-op: terminal, already pinned.
	beforePinCalls := len(pin.calls)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pin.calls) != beforePinCalls {
		t.Fatalf("terminal build did another pin proposal")
	}
	// Terminal record cannot be mutated through a lease.
	if _, err := svc.Store.(*MemoryStore).UpdateLeased(ctx, build.ID, "test-owner", svc.Now(), time.Minute, func(b *Build) error {
		b.Status = StatusQueued
		return nil
	}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("terminal mutation err = %v", err)
	}
}

func TestWorkerDispatchFailure(t *testing.T) {
	svc, _, builder, _ := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	builder.dispatchErr = errors.New("boom")
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, build.ID)
	if got.Status != StatusFailed || got.Failure == nil || got.Failure.Stage != StageDispatch || got.Failure.Reason != "workflow_dispatch_failed" {
		t.Fatalf("failure = %+v", got.Failure)
	}
	// App not configured maps to app_not_configured.
	builder.dispatchErr = fmt.Errorf("%w: missing", ErrAppNotConfigured)
	reader := svc.Reader.(*fakeReader)
	reader.put(testRepo, testCommit, "runtimes/other.yaml", testRecipeYAML("other", testBaseRef))
	build2, failure := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: "other"}, RequestedBy{}, "key-2")
	if failure != nil {
		t.Fatalf("create other: %v", failure)
	}
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got2, _ := svc.Get(ctx, build2.ID)
	if got2.Failure == nil || got2.Failure.Reason != "app_not_configured" {
		t.Fatalf("app not configured failure = %+v", got2.Failure)
	}
}

func TestWorkerTimeoutAndMissingArtifact(t *testing.T) {
	svc, _, builder, _ := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	advanceClock(svc, 46*time.Minute)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, build.ID)
	if got.Status != StatusFailed || got.Failure.Stage != StageRunner || got.Failure.Reason != "timeout" {
		t.Fatalf("timeout failure = %+v", got.Failure)
	}
	if len(builder.cancelCalls) != 1 {
		t.Fatalf("cancel calls = %v", builder.cancelCalls)
	}

	// Missing artifact on a successful run -> runner/artifact_missing.
	reader := svc.Reader.(*fakeReader)
	reader.put(testRepo, testCommit, "runtimes/other.yaml", testRecipeYAML("other", testBaseRef))
	build2, failure := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: "other"}, RequestedBy{}, "key-2")
	if failure != nil {
		t.Fatal(failure)
	}
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got2, _ := svc.Get(ctx, build2.ID)
	builder.setRun(WorkflowRun{ID: got2.WorkflowRunID, Status: "completed", Conclusion: "success"})
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got2, _ = svc.Get(ctx, build2.ID)
	if got2.Failure == nil || got2.Failure.Reason != "artifact_missing" {
		t.Fatalf("missing artifact failure = %+v", got2.Failure)
	}
}

func TestWorkerResultFailuresAndSignature(t *testing.T) {
	svc, _, builder, _ := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, build.ID)
	result := successResult(got)
	result.Status = ResultFailed
	step := 2
	result.Failure = &Failure{Stage: StageSetup, Reason: "setup_failed", Step: &step, Message: "step failed token ghp_abcdefghijklmnop"}
	builder.setRun(WorkflowRun{ID: got.WorkflowRunID, Status: "completed", Conclusion: "failure"})
	builder.artifacts = []WorkflowArtifact{{ID: 55, Name: ArtifactName}}
	builder.artifactZip = makeResultZip(t, result)
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.Get(ctx, build.ID)
	if got.Status != StatusFailed || got.Failure.Stage != StageSetup || got.Failure.Reason != "setup_failed" ||
		got.Failure.Step == nil || *got.Failure.Step != 2 {
		t.Fatalf("failure = %+v", got.Failure)
	}
	if strings.Contains(got.Failure.Message, "ghp_") {
		t.Fatalf("failure message leaked token: %s", got.Failure.Message)
	}
	// No pin was opened for a failed build.
	if got.Pin.State != PinNone {
		t.Fatalf("failed build pin state = %s", got.Pin.State)
	}
}

func TestPinFailureRetry(t *testing.T) {
	svc, _, builder, pin := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, build.ID)
	result := successResult(got)
	builder.setRun(WorkflowRun{ID: got.WorkflowRunID, Status: "completed", Conclusion: "success"})
	builder.artifacts = []WorkflowArtifact{{ID: 55, Name: ArtifactName}}
	builder.artifactZip = makeResultZip(t, result)
	pin.createErr = &GitHubError{Method: "POST", Path: "/pulls", StatusCode: 500}
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.Get(ctx, build.ID)
	if got.Status != StatusFailed || got.Failure == nil || got.Failure.Stage != StagePin || got.Failure.Reason != "pin_pr_failed" {
		t.Fatalf("pin failure = %+v status=%s", got.Failure, got.Status)
	}
	if got.Image.Digest != testImageDigest {
		t.Fatalf("image digest lost on pin failure")
	}
	if got.Pin.State != PinFailed {
		t.Fatalf("pin state = %s", got.Pin.State)
	}
	// Retry re-emits the PR without rebuilding.
	pin.createErr = nil
	dispatchedBefore := len(builder.dispatched)
	updated, failure := svc.RetryPin(ctx, build.ID)
	if failure != nil {
		t.Fatalf("retry pin: %v", failure)
	}
	if updated.Status != StatusSucceeded || updated.Pin.State != PinOpen {
		t.Fatalf("after retry: %+v", updated)
	}
	if len(builder.dispatched) != dispatchedBefore {
		t.Fatalf("retry pin dispatched a build")
	}
	// Second retry is idempotent.
	again, failure := svc.RetryPin(ctx, build.ID)
	if failure != nil || again.Pin.PRNumber != updated.Pin.PRNumber {
		t.Fatalf("idempotent retry changed PR: %v %+v", failure, again)
	}
}

func TestCancelLifecycle(t *testing.T) {
	svc, _, builder, _ := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	canceled, failure := svc.Cancel(ctx, build.ID)
	if failure != nil || canceled.Status != StatusCanceled {
		t.Fatalf("cancel queued: %v %+v", failure, canceled)
	}
	if _, failure := svc.Cancel(ctx, build.ID); failure == nil || failure.Status != http.StatusConflict {
		t.Fatalf("cancel terminal failure = %v", failure)
	}
	// Dispatched build asks GitHub to cancel.
	reader := svc.Reader.(*fakeReader)
	reader.put(testRepo, testCommit, "runtimes/other.yaml", testRecipeYAML("other", testBaseRef))
	build2, f := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: "other"}, RequestedBy{}, "key-2")
	if f != nil {
		t.Fatal(f)
	}
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got2, _ := svc.Get(ctx, build2.ID)
	_, failure = svc.Cancel(ctx, build2.ID)
	if failure != nil {
		t.Fatalf("cancel dispatched: %v", failure)
	}
	if len(builder.cancelCalls) != 1 || builder.cancelCalls[0] != got2.WorkflowRunID {
		t.Fatalf("cancel calls = %v want %d", builder.cancelCalls, got2.WorkflowRunID)
	}
	// Late artifact for a canceled build is ignored.
	builder.setRun(WorkflowRun{ID: got2.WorkflowRunID, Status: "completed", Conclusion: "success"})
	builder.artifacts = []WorkflowArtifact{{ID: 55, Name: ArtifactName}}
	late := successResult(got2)
	builder.artifactZip = makeResultZip(t, late)
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	after, _ := svc.Get(ctx, build2.ID)
	if after.Status != StatusCanceled || after.Pin.State != PinNone {
		t.Fatalf("late artifact mutated canceled build: %+v", after)
	}
}

func TestConcurrencyAndLeaseTakeover(t *testing.T) {
	svc, reader, builder, _ := newTestService(t)
	ctx := context.Background()
	reader.put(testRepo, testCommit, "runtimes/other.yaml", testRecipeYAML("other", testBaseRef))
	createTestBuild(t, svc, "key-1")
	if _, failure := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: "other"}, RequestedBy{}, "key-2"); failure != nil {
		t.Fatal(failure)
	}
	// Concurrency 1: one dispatch per tick.
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(builder.dispatched) != 1 {
		t.Fatalf("concurrency=1 dispatched %d builds", len(builder.dispatched))
	}
	// A second service with the same store cannot double-claim the queued build
	// while the first holds its lease.
	store := svc.Store
	other := NewService(svc.Config, store, svc.Reader, builder, svc.PinProposer, "other-owner")
	other.Now = svc.Now
	claimed, ok, err := store.ClaimQueued(ctx, "test-owner", svc.Now(), time.Minute, 2)
	if err != nil || !ok || claimed.ID == "" {
		t.Fatalf("claim queued: %v %v", ok, err)
	}
	if _, ok, _ := store.ClaimQueued(ctx, "other-owner", svc.Now(), time.Minute, 2); ok {
		t.Fatalf("queued build double-claimed while lease active")
	}
	// After lease expiry another worker may take over.
	advanceClock(svc, 2*time.Minute)
	if got, ok, err := store.ClaimQueued(ctx, "other-owner", svc.Now(), time.Minute, 2); err != nil || !ok || got.ID != claimed.ID {
		t.Fatalf("lease takeover failed: ok=%v id=%s err=%v", ok, got.ID, err)
	}
}

func TestPinProposerCreateUpdateSupersede(t *testing.T) {
	recipe := testRecipeYAML("workbench", testBaseRef)
	pin := newFakePinGitHub("runtimes/workbench.yaml", recipe)
	proposer := &PinProposer{GitHub: pin, Now: func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }}
	builtAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	build := Build{
		ID: "rb_1", Trigger: TriggerRequest,
		Recipe: RecipeRef{Repository: testRepo, Commit: testCommit, Path: "runtimes/workbench.yaml",
			Name: "workbench", Digest: factory.RecipeDigest(recipe)},
		Base:            BaseRef{Image: testHarnessRepo, Digest: testBaseDigest},
		Platforms:       PlatformsRef{Requested: []string{"linux/amd64", "linux/arm64"}},
		Image:           ImageRef{Digest: testImageDigest},
		ImageRepository: "ghcr.io/agentarchdev/agentarch/runtimes/workbench",
		Signature:       SignatureSigned, BuiltAt: &builtAt,
	}
	proposal, perr := proposer.Propose(context.Background(), build)
	if perr != nil {
		t.Fatalf("propose: %v", perr)
	}
	wantBranch := "agentarch/runtime-pin/workbench-" + shortDigest(build.Recipe.Digest) + "-" + shortDigest(testBaseDigest)
	if proposal.Branch != wantBranch || proposal.PRNumber == 0 || proposal.State != PinOpen {
		t.Fatalf("proposal = %+v want branch %s", proposal, wantBranch)
	}
	pr := pin.prs[proposal.PRNumber]
	if !strings.HasPrefix(pr.Title, "runtime(workbench): pin ") {
		t.Fatalf("title = %q", pr.Title)
	}
	if !strings.Contains(pr.Body, "the platform never merges") || !strings.Contains(pr.Body, "rb_1") {
		t.Fatalf("body = %s", pr.Body)
	}
	files := pin.branches[wantBranch]
	pinFile := string(files["runtimes/pins/workbench.yaml"])
	if !strings.Contains(pinFile, "recipe_digest: "+build.Recipe.Digest) || !strings.Contains(pinFile, "image: ghcr.io/agentarchdev/agentarch/runtimes/workbench@"+testImageDigest) {
		t.Fatalf("pin file = %s", pinFile)
	}
	// Idempotent retry returns the same PR and creates no new branch/PR.
	createCallsBefore := 0
	for _, call := range pin.calls {
		if call == "create-pr:"+wantBranch {
			createCallsBefore++
		}
	}
	again, perr := proposer.Propose(context.Background(), build)
	if perr != nil || again.PRNumber != proposal.PRNumber {
		t.Fatalf("idempotent propose: %v %+v", perr, again)
	}
	createCallsAfter := 0
	for _, call := range pin.calls {
		if call == "create-pr:"+wantBranch {
			createCallsAfter++
		}
	}
	if createCallsAfter != createCallsBefore {
		t.Fatalf("idempotent retry created another PR")
	}

	// A newer build supersedes the open PR for the same runtime.
	newRecipe := append(append([]byte(nil), recipe...), []byte("# v2\n")...)
	pin.recipeRaw = newRecipe
	build2 := build
	build2.ID = "rb_2"
	build2.Recipe.Digest = factory.RecipeDigest(newRecipe)
	build2.Image.Digest = "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	proposal2, perr := proposer.Propose(context.Background(), build2)
	if perr != nil {
		t.Fatalf("second propose: %v", perr)
	}
	if len(proposal2.Superseded) != 1 || proposal2.Superseded[0] != proposal.PRNumber {
		t.Fatalf("superseded = %v", proposal2.Superseded)
	}
	if pin.prs[proposal.PRNumber].State != "closed" {
		t.Fatalf("old PR not closed")
	}
	// No write to the default branch, no merge.
	for _, call := range pin.calls {
		if strings.HasPrefix(call, "put:main:") {
			t.Fatalf("proposer wrote default branch: %v", pin.calls)
		}
	}

	// Recipe changed on default branch -> pin_conflict, no PR.
	pin.recipeRaw = testRecipeYAML("workbench", testBaseRef)
	_, perr = proposer.Propose(context.Background(), build2)
	if perr == nil || perr.Reason != "pin_conflict" {
		t.Fatalf("conflict err = %v", perr)
	}
	// Token missing maps to pin_token_missing.
	pin.getFileErr = fmt.Errorf("%w: no secret", ErrAppNotConfigured)
	_, perr = proposer.Propose(context.Background(), build)
	if perr == nil || perr.Reason != "pin_token_missing" {
		t.Fatalf("token err = %v", perr)
	}
	pin.getFileErr = &RecipeReadError{Kind: "fetch_unauthorized", Detail: "denied"}
	_, perr = proposer.Propose(context.Background(), build)
	if perr == nil || perr.Reason != "pin_unauthorized" {
		t.Fatalf("unauthorized err = %v", perr)
	}
}

func TestPinProposerBaseUpdateCombinedDiff(t *testing.T) {
	oldBase := testBaseRef
	newBaseDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	newBase := testHarnessRepo + "@" + newBaseDigest
	oldRecipe := testRecipeYAML("workbench", oldBase)
	proposed, ok := ReplaceRecipeBase(oldRecipe, newBase)
	if !ok {
		t.Fatal("replace base failed")
	}
	pin := newFakePinGitHub("runtimes/workbench.yaml", oldRecipe)
	proposer := &PinProposer{GitHub: pin, Now: func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }}
	build := Build{
		ID: "rb_3", Trigger: TriggerBaseUpdate,
		Recipe: RecipeRef{Repository: testRepo, Commit: testCommit, Path: "runtimes/workbench.yaml",
			Name: "workbench", Digest: factory.RecipeDigest(proposed)},
		RecipeYAML:         string(proposed),
		Base:               BaseRef{Image: testHarnessRepo, Digest: newBaseDigest},
		PreviousBaseDigest: splitDigest(oldBase),
		Platforms:          PlatformsRef{Requested: []string{"linux/amd64", "linux/arm64"}},
		Image:              ImageRef{Digest: testImageDigest},
		ImageRepository:    "ghcr.io/agentarchdev/agentarch/runtimes/workbench",
		Signature:          SignatureUnsigned,
	}
	proposal, perr := proposer.Propose(context.Background(), build)
	if perr != nil {
		t.Fatalf("propose: %v", perr)
	}
	files := pin.branches[proposal.Branch]
	if string(files["runtimes/workbench.yaml"]) != string(proposed) {
		t.Fatalf("recipe file not updated:\n%s", files["runtimes/workbench.yaml"])
	}
	if !strings.Contains(string(files["runtimes/pins/workbench.yaml"]), "base: "+newBase) {
		t.Fatalf("pin base not updated:\n%s", files["runtimes/pins/workbench.yaml"])
	}
	pr := pin.prs[proposal.PRNumber]
	if !strings.HasPrefix(pr.Title, "runtime(workbench): rebuild on harness base ") {
		t.Fatalf("base update title = %q", pr.Title)
	}
}

func TestBaseUpdateSweep(t *testing.T) {
	oldDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oldBase := testHarnessRepo + "@" + oldDigest
	newDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	newBase := testHarnessRepo + "@" + newDigest
	cfg := testConfig()
	cfg.HarnessBase = newBase
	reader := newFakeReader()
	reader.put(testRepo, "main", "runtimes/pinned.yaml", testRecipeYAML("pinned", oldBase))
	reader.put(testRepo, "main", "runtimes/pins/pinned.yaml", []byte("runtime: pinned\n"))
	reader.put(testRepo, "main", "runtimes/draft.yaml", testRecipeYAML("draft", oldBase))
	reader.put(testRepo, "main", "runtimes/current.yaml", testRecipeYAML("current", newBase))
	reader.put(testRepo, "main", "runtimes/pins/current.yaml", []byte("runtime: current\n"))
	builder := newFakeBuilder()
	proposer := &PinProposer{GitHub: newFakePinGitHub("runtimes/pinned.yaml", testRecipeYAML("pinned", oldBase))}
	svc := NewService(cfg, NewMemoryStore(), reader, builder, proposer, "test-owner")
	svc.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()

	// Dry run reports affected without creating builds or advancing state.
	report, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{DryRun: true})
	if failure != nil {
		t.Fatalf("dry run: %v", failure)
	}
	if !report.Changed || len(report.Affected) != 1 || report.Affected[0].Runtime != "pinned" || report.Affected[0].Action != "would_create" {
		t.Fatalf("dry run report = %+v", report)
	}
	skipped := map[string]string{}
	for _, s := range report.Skipped {
		skipped[s.Runtime] = s.Reason
	}
	if skipped["draft"] != "never_pinned" || skipped["current"] != "current_base" {
		t.Fatalf("skipped = %v", skipped)
	}
	state, _ := svc.Store.GetBaseState(ctx)
	if state.CurrentBaseDigest != "" {
		t.Fatalf("dry run advanced base state: %+v", state)
	}
	list, _ := svc.List(ctx, ListFilter{})
	if len(list.Items) != 0 {
		t.Fatalf("dry run created builds: %d", len(list.Items))
	}

	// Real sweep creates one base_update build with proposed recipe content.
	report, failure = svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("sweep: %v", failure)
	}
	if !report.Changed || len(report.Affected) != 1 || report.Affected[0].Action != "created" {
		t.Fatalf("sweep report = %+v", report)
	}
	buildID := report.Affected[0].BuildID
	build, _ := svc.Get(ctx, buildID)
	if build.Trigger != TriggerBaseUpdate || build.PreviousBaseDigest != oldDigest || build.Base.Digest != newDigest {
		t.Fatalf("base update build = %+v", build)
	}
	if !strings.Contains(build.RecipeYAML, "base: "+newBase) {
		t.Fatalf("proposed recipe YAML = %s", build.RecipeYAML)
	}
	if build.Recipe.Digest != factory.RecipeDigest([]byte(build.RecipeYAML)) {
		t.Fatalf("proposed recipe digest mismatch")
	}
	if build.Recipe.Commit != "main" {
		t.Fatalf("recipe commit = %s", build.Recipe.Commit)
	}
	state, _ = svc.Store.GetBaseState(ctx)
	if state.CurrentBaseDigest != newDigest || state.AppliedAt == nil {
		t.Fatalf("base state = %+v", state)
	}

	// Second sweep detects nothing and creates no new build.
	report, failure = svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("second sweep: %v", failure)
	}
	if report.Changed || len(report.Affected) != 0 {
		t.Fatalf("second sweep report = %+v", report)
	}
	list, _ = svc.List(ctx, ListFilter{})
	if len(list.Items) != 1 {
		t.Fatalf("second sweep created builds: %d", len(list.Items))
	}

	// Manual new base_digest mismatch is rejected.
	if _, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{BaseDigest: "sha256:1234"}); failure == nil {
		t.Fatalf("mismatched base_digest accepted")
	}

	// A conflict when the default recipe changes before the pin opens marks
	// pin_conflict and leaves the pin branch untouched.
	reader.put(testRepo, "main", "runtimes/pinned.yaml", append(testRecipeYAML("pinned", oldBase), []byte("# edited\n")...))
	pinGitHub := proposer.GitHub.(*fakePinGitHub)
	pinGitHub.recipeRaw = reader.files[testRepo+"|main|runtimes/pinned.yaml"]
	// Dispatch, then finish the workflow run with a valid result artifact so
	// the proposer runs and detects the conflict.
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	dispatching, _ := svc.Get(ctx, buildID)
	builder.setRun(WorkflowRun{ID: dispatching.WorkflowRunID, Status: "completed", Conclusion: "success"})
	builder.artifacts = []WorkflowArtifact{{ID: 1, Name: ArtifactName}}
	builder.artifactZip = makeResultZip(t, successResult(dispatching))
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	failed, _ := svc.Get(ctx, buildID)
	if failed.Status != StatusFailed || failed.Failure == nil || failed.Failure.Stage != StagePin || failed.Failure.Reason != "pin_conflict" {
		t.Fatalf("conflict build = %s failure=%+v", failed.Status, failed.Failure)
	}
	for _, call := range pinGitHub.calls {
		if strings.HasPrefix(call, "put:") {
			t.Fatalf("conflict wrote pin branch: %v", pinGitHub.calls)
		}
	}
}

func TestDisabledServiceGatesAllOperations(t *testing.T) {
	svc, _, builder, _ := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	svc.Config.Enabled = false

	if _, failure := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: testRuntime}, RequestedBy{}, "key-2"); failure == nil || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("create disabled failure = %v", failure)
	}
	if _, err := svc.Get(ctx, build.ID); !errors.Is(err, ErrDisabled) {
		t.Fatalf("get disabled err = %v, want ErrDisabled", err)
	}
	if _, failure := svc.List(ctx, ListFilter{}); failure == nil || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("list disabled failure = %v", failure)
	}
	if _, failure := svc.Cancel(ctx, build.ID); failure == nil || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("cancel disabled failure = %v", failure)
	}
	if _, failure := svc.RetryPin(ctx, build.ID); failure == nil || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("pin disabled failure = %v", failure)
	}
	if _, failure := svc.PollOnce(ctx, build.ID); failure == nil || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("poll disabled failure = %v", failure)
	}
	if _, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{}); failure == nil || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("base update disabled failure = %v", failure)
	}
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatalf("disabled RunOnce: %v", err)
	}
	if len(builder.dispatched) != 0 {
		t.Fatalf("disabled service dispatched %d builds", len(builder.dispatched))
	}
	stored, err := svc.Store.GetBuild(ctx, build.ID)
	if err != nil || stored.Status != StatusQueued {
		t.Fatalf("disabled service mutated build: %+v err=%v", stored, err)
	}
}

func TestWorkerProcessGatingPinRetryAndDispatch(t *testing.T) {
	svc, _, builder, pin := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	svc.Worker = false
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(builder.dispatched) != 0 {
		t.Fatalf("non-worker service dispatched %d builds", len(builder.dispatched))
	}
	if _, failure := svc.PollOnce(ctx, build.ID); failure == nil || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("non-worker poll failure = %v", failure)
	}

	// A worker process drives the build to a failed pin proposal.
	svc.Worker = true
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, build.ID)
	result := successResult(got)
	pin.createErr = &GitHubError{Method: "POST", Path: "/pulls", StatusCode: 500}
	builder.setRun(WorkflowRun{ID: got.WorkflowRunID, Status: "completed", Conclusion: "success"})
	builder.artifacts = []WorkflowArtifact{{ID: 55, Name: ArtifactName}}
	builder.artifactZip = makeResultZip(t, result)
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.Get(ctx, build.ID)
	if got.Status != StatusFailed || got.Failure == nil || got.Failure.Reason != "pin_pr_failed" {
		t.Fatalf("expected failed pin build, got %s %+v", got.Status, got.Failure)
	}

	// A non-worker API retries the pin by queueing it; it must not call the
	// proposer itself.
	svc.Worker = false
	pin.createErr = nil
	createPRs := func() int {
		count := 0
		for _, call := range pin.calls {
			if strings.HasPrefix(call, "create-pr:") {
				count++
			}
		}
		return count
	}
	before := createPRs()
	queued, failure := svc.RetryPin(ctx, build.ID)
	if failure != nil {
		t.Fatalf("non-worker RetryPin: %v", failure)
	}
	if queued.Status != StatusPinning || queued.Pin.State != PinPending {
		t.Fatalf("non-worker RetryPin state = %+v", queued)
	}
	if createPRs() != before {
		t.Fatalf("non-worker RetryPin invoked the pin proposer")
	}
	advanceClock(svc, time.Second)
	svc.Worker = true
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.Get(ctx, build.ID)
	if got.Status != StatusSucceeded || got.Pin.State != PinOpen {
		t.Fatalf("worker did not finalize queued pin retry: %+v", got)
	}
	if createPRs() != before+1 {
		t.Fatalf("worker pin retry create-pr calls = %d, want %d", createPRs(), before+1)
	}
}

func TestSupersededPinStateRecorded(t *testing.T) {
	svc, reader, builder, pin := newTestService(t)
	ctx := context.Background()
	build1 := createTestBuild(t, svc, "key-1")
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got1, _ := svc.Get(ctx, build1.ID)
	builder.setRun(WorkflowRun{ID: got1.WorkflowRunID, Status: "completed", Conclusion: "success"})
	builder.artifacts = []WorkflowArtifact{{ID: 55, Name: ArtifactName}}
	builder.artifactZip = makeResultZip(t, successResult(got1))
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got1, _ = svc.Get(ctx, build1.ID)
	if got1.Status != StatusSucceeded || got1.Pin.State != PinOpen || got1.Pin.PRNumber == 0 {
		t.Fatalf("first build pin = %+v", got1)
	}
	oldPR := got1.Pin.PRNumber

	recipe2 := append(testRecipeYAML(testRuntime, testBaseRef), []byte("# v2\n")...)
	reader.put(testRepo, testCommit, "runtimes/workbench.yaml", recipe2)
	reader.put(testRepo, "main", "runtimes/workbench.yaml", recipe2)
	pin.recipeRaw = recipe2
	build2, failure := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: testRuntime},
		RequestedBy{Subject: "sub-1", Login: "alice"}, "key-2")
	if failure != nil {
		t.Fatalf("create build2: %v", failure)
	}
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got2, _ := svc.Get(ctx, build2.ID)
	builder.setRun(WorkflowRun{ID: got2.WorkflowRunID, Status: "completed", Conclusion: "success"})
	builder.artifacts = []WorkflowArtifact{{ID: 56, Name: ArtifactName}}
	builder.artifactZip = makeResultZip(t, successResult(got2))
	advanceClock(svc, 15*time.Second)
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got1, _ = svc.Get(ctx, build1.ID)
	got2, _ = svc.Get(ctx, build2.ID)
	if got2.Status != StatusSucceeded || got2.Pin.State != PinOpen || got2.Pin.PRNumber == oldPR {
		t.Fatalf("second build pin = %+v", got2)
	}
	if got1.Pin.State != PinSuperseded || !got1.Pin.Superseded {
		t.Fatalf("old build pin state = %+v, want superseded", got1.Pin)
	}
}

func TestBaseUpdateRetriesTransientSkip(t *testing.T) {
	oldBase := testBaseRef
	newDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	newBase := testHarnessRepo + "@" + newDigest
	cfg := testConfig()
	cfg.HarnessBase = newBase
	reader := newFakeReader()
	recipe := testRecipeYAML("pinned", oldBase)
	reader.put(testRepo, "main", "runtimes/pinned.yaml", recipe)
	reader.put(testRepo, "main", "runtimes/pins/pinned.yaml", []byte("runtime: pinned\n"))
	svc := NewService(cfg, NewMemoryStore(), reader, newFakeBuilder(), &PinProposer{GitHub: newFakePinGitHub("runtimes/pinned.yaml", recipe)}, "test-owner")
	svc.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()
	reader.failReadOnce(testRepo, "main", "runtimes/pinned.yaml")

	report, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("first sweep: %v", failure)
	}
	if len(report.Affected) != 0 || len(report.Skipped) != 1 || report.Skipped[0].Reason != "recipe_fetch_failed" {
		t.Fatalf("first sweep report = %+v", report)
	}
	state, _ := svc.Store.GetBaseState(ctx)
	if state.CurrentBaseDigest != "" {
		t.Fatalf("base advanced despite retryable skip: %+v", state)
	}

	report, failure = svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("retry sweep: %v", failure)
	}
	if len(report.Affected) != 1 || report.Affected[0].Runtime != "pinned" || report.Affected[0].Action != "created" {
		t.Fatalf("retry sweep report = %+v", report)
	}
	state, _ = svc.Store.GetBaseState(ctx)
	if state.CurrentBaseDigest != newDigest {
		t.Fatalf("base state after retry = %+v", state)
	}
}

func TestBaseUpdateRetriesAfterActiveBuild(t *testing.T) {
	oldDigest := testBaseDigest
	oldBase := testBaseRef
	newDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	newBase := testHarnessRepo + "@" + newDigest
	cfg := testConfig()
	cfg.HarnessBase = newBase
	reader := newFakeReader()
	recipe := testRecipeYAML("pinned", oldBase)
	reader.put(testRepo, "main", "runtimes/pinned.yaml", recipe)
	reader.put(testRepo, "main", "runtimes/pins/pinned.yaml", []byte("runtime: pinned\n"))
	svc := NewService(cfg, NewMemoryStore(), reader, newFakeBuilder(), &PinProposer{GitHub: newFakePinGitHub("runtimes/pinned.yaml", recipe)}, "test-owner")
	svc.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()

	prepared := testPreparedBuild("pinned", "active-old-request")
	prepared.Repository = testRepo
	prepared.RecipeCommit = "main"
	prepared.RecipePath = RecipeFileName("pinned")
	prepared.RecipeDigest = factory.RecipeDigest(recipe)
	prepared.RecipeYAML = string(recipe)
	prepared.BaseImage = testHarnessRepo
	prepared.BaseDigest = oldDigest
	prepared.ImageRepository = cfg.ImageRepositoryFor("pinned")
	prepared.Trigger = TriggerRequest
	oldBuild, created, err := svc.Store.CreateBuild(ctx, prepared, "old-build", svc.Now())
	if err != nil || !created {
		t.Fatalf("seed active build: created=%v err=%v", created, err)
	}

	report, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("first sweep: %v", failure)
	}
	if len(report.Affected) != 0 || len(report.Skipped) != 1 || report.Skipped[0].Reason != "active_build" {
		t.Fatalf("first sweep report = %+v", report)
	}
	state, _ := svc.Store.GetBaseState(ctx)
	if state.CurrentBaseDigest != "" {
		t.Fatalf("base advanced while an active build blocked the recipe: %+v", state)
	}

	if _, err := svc.Store.CancelBuild(ctx, oldBuild.ID, svc.Now()); err != nil {
		t.Fatalf("cancel old build: %v", err)
	}
	report, failure = svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("retry sweep: %v", failure)
	}
	if len(report.Affected) != 1 || report.Affected[0].Runtime != "pinned" || report.Affected[0].Action != "created" {
		t.Fatalf("retry sweep report = %+v", report)
	}
	state, _ = svc.Store.GetBaseState(ctx)
	if state.CurrentBaseDigest != newDigest {
		t.Fatalf("base state after active build finished = %+v", state)
	}
}

func TestTimeoutMinutesBounds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int
	}{
		{0, 45},
		{time.Second, 1},
		{30 * time.Minute, 30},
		{45*time.Minute + time.Second, 46},
		{MaxBuildTimeout, 60},
		{90 * time.Minute, 60},
	}
	for _, tc := range cases {
		if got := TimeoutMinutes(tc.in); got != tc.want {
			t.Fatalf("TimeoutMinutes(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if got := DispatchInputs(testBuildForClient(), 999)["timeout_minutes"]; got != "60" {
		t.Fatalf("clamped timeout_minutes = %q, want 60", got)
	}
	if got := DispatchInputs(testBuildForClient(), 0)["timeout_minutes"]; got != "45" {
		t.Fatalf("default timeout_minutes = %q, want 45", got)
	}
}

func TestRegistryAllowedSharedContractMatrix(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registry   string
		repository string
		allowed    []string
		want       bool
	}{
		{"host path accepts descendant", "ghcr.io", "ghcr.io/acme/runtimes/x", []string{"ghcr.io/acme"}, true},
		{"host path rejects other namespace", "ghcr.io", "ghcr.io/other/runtimes/x", []string{"ghcr.io/acme"}, false},
		{"host path rejects acme-evil", "ghcr.io", "ghcr.io/acme-evil/runtimes/x", []string{"ghcr.io/acme"}, false},
		{"host path rejects acme2", "ghcr.io", "ghcr.io/acme2/runtimes/x", []string{"ghcr.io/acme"}, false},
		{"host path rejects host prefix", "ghcr.io", "ghcr.io.evil/acme/runtimes/x", []string{"ghcr.io/acme"}, false},
		{"port host path accepts descendant", "registry.example.com:5000", "registry.example.com:5000/team/runtimes/x", []string{"registry.example.com:5000/team"}, true},
		{"port host path rejects host without port", "registry.example.com:5000", "registry.example.com/team/runtimes/x", []string{"registry.example.com:5000/team"}, false},
		{"port host path rejects other path", "registry.example.com:5000", "registry.example.com:5000/other/runtimes/x", []string{"registry.example.com:5000/team"}, false},
		{"port host path rejects other port", "registry.example.com:5000", "registry.example.com:50000/team/runtimes/x", []string{"registry.example.com:5000/team"}, false},
		{"bare host accepts any path", "ghcr.io", "ghcr.io/anything/x", []string{"ghcr.io"}, true},
		{"bare host with port mismatches host", "registry.example.com:5000", "registry.example.com/team/x", []string{"registry.example.com:5000"}, false},
		{"case insensitive", "GHCR.IO", "GHCR.IO/ACME/X", []string{"ghcr.io/acme"}, true},
		{"docker.io default", "docker.io", "busybox", []string{"docker.io"}, true},
		{"hostless repository fallback under configured registry", "ghcr.io", "team/runtimes/x", []string{"ghcr.io/team"}, true},
		{"port-only first component is not hostless", "ghcr.io", "registry:5000/team/x", []string{"ghcr.io"}, false},
		{"localhost first component is not hostless", "ghcr.io", "localhost/team/x", []string{"ghcr.io"}, false},
		{"empty list fails closed", "ghcr.io", "ghcr.io/acme/x", nil, false},
		{"trailing slash entry trimmed", "ghcr.io", "ghcr.io/acme/x", []string{"ghcr.io/acme/"}, true},
		{"malformed entry does not match", "ghcr.io", "ghcr.io/acme/x", []string{"https://ghcr.io/acme"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RegistryAllowed(tc.registry, tc.repository, tc.allowed); got != tc.want {
				t.Fatalf("RegistryAllowed(%q, %q, %v) = %v, want %v", tc.registry, tc.repository, tc.allowed, got, tc.want)
			}
		})
	}
	cfg := testConfig()
	cfg.Registry = "registry.example.com:5000"
	cfg.ImagePrefix = "team"
	cfg.AllowedRegistries = []string{"registry.example.com:5000/team"}
	if !cfg.ImageRegistryAllowed(cfg.ImageRepositoryFor("workbench")) {
		t.Fatal("ImageRegistryAllowed rejected host/path prefix for derived repository")
	}
	cfg.AllowedRegistries = []string{"registry.example.com/team"}
	if cfg.ImageRegistryAllowed(cfg.ImageRepositoryFor("workbench")) {
		t.Fatal("ImageRegistryAllowed accepted host without port")
	}
}

func TestProviderSemanticsNormalizeAndFailClosed(t *testing.T) {
	if got := (Config{Enabled: false}).Normalize().Provider; got != ProviderNone {
		t.Fatalf("disabled omitted provider = %q, want none", got)
	}
	if got := (Config{Enabled: true}).Normalize().Provider; got != ProviderGitHub {
		t.Fatalf("enabled omitted provider = %q, want github", got)
	}
	if got := (Config{Enabled: true, Provider: ProviderNone}).Normalize(); got.EffectiveEnabled() {
		t.Fatalf("enabled=true provider=none EffectiveEnabled() = true, want false")
	}
	if got := (Config{Enabled: false, Provider: ProviderNone}).Normalize(); got.EffectiveEnabled() || got.Provider != ProviderNone {
		t.Fatalf("disabled provider=none = %+v", got)
	}
}

func TestDisabledServiceGatesProviderNone(t *testing.T) {
	svc, _, builder, pin := newTestService(t)
	ctx := context.Background()
	build := createTestBuild(t, svc, "key-1")
	svc.Config.Enabled = true
	svc.Config.Provider = ProviderNone
	if svc.Enabled() {
		t.Fatal("provider=none service reports Enabled() true")
	}
	if _, failure := svc.Create(ctx, CreateRequest{Commit: testCommit, Runtime: testRuntime}, RequestedBy{}, "key-2"); failure == nil || failure.Status != http.StatusServiceUnavailable || failure.Message != ErrDisabled.Error() {
		t.Fatalf("create provider=none failure = %+v", failure)
	}
	if _, err := svc.Get(ctx, build.ID); !errors.Is(err, ErrDisabled) {
		t.Fatalf("get provider=none err = %v, want ErrDisabled", err)
	}
	if _, failure := svc.List(ctx, ListFilter{}); failure == nil || failure.Status != http.StatusServiceUnavailable || failure.Message != ErrDisabled.Error() {
		t.Fatalf("list provider=none failure = %+v", failure)
	}
	if _, failure := svc.Cancel(ctx, build.ID); failure == nil || failure.Status != http.StatusServiceUnavailable || failure.Message != ErrDisabled.Error() {
		t.Fatalf("cancel provider=none failure = %+v", failure)
	}
	if _, failure := svc.RetryPin(ctx, build.ID); failure == nil || failure.Status != http.StatusServiceUnavailable || failure.Message != ErrDisabled.Error() {
		t.Fatalf("pin provider=none failure = %+v", failure)
	}
	if _, failure := svc.PollOnce(ctx, build.ID); failure == nil || failure.Status != http.StatusServiceUnavailable || failure.Message != ErrDisabled.Error() {
		t.Fatalf("poll provider=none failure = %+v", failure)
	}
	if _, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{}); failure == nil || failure.Status != http.StatusServiceUnavailable || failure.Message != ErrDisabled.Error() {
		t.Fatalf("base update provider=none failure = %+v", failure)
	}
	if err := svc.RunOnce(ctx); err != nil {
		t.Fatalf("provider=none RunOnce: %v", err)
	}
	if len(builder.dispatched) != 0 || len(builder.cancelCalls) != 0 {
		t.Fatalf("provider=none dispatched %d / canceled %d builds", len(builder.dispatched), len(builder.cancelCalls))
	}
	if len(pin.calls) != 0 {
		t.Fatalf("provider=none touched GitHub: %v", pin.calls)
	}
	stored, err := svc.Store.GetBuild(ctx, build.ID)
	if err != nil || stored.Status != StatusQueued {
		t.Fatalf("provider=none mutated build: %+v err=%v", stored, err)
	}
	state, err := svc.Store.GetBaseState(ctx)
	if err != nil || state.CurrentBaseDigest != "" {
		t.Fatalf("provider=none mutated base state: %+v err=%v", state, err)
	}
}

func TestBaseUpdateSweepCustomInternalBaseAndForeignRepo(t *testing.T) {
	oldRepo := "registry.internal.example.com:5000/team/harness-base"
	oldDigest := testBaseDigest
	oldBase := oldRepo + "@" + oldDigest
	newDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	newBase := oldRepo + "@" + newDigest
	cfg := testConfig()
	cfg.HarnessBase = newBase
	reader := newFakeReader()
	recipe := testRecipeYAML("pinned", oldBase)
	reader.put(testRepo, "main", "runtimes/pinned.yaml", recipe)
	reader.put(testRepo, "main", "runtimes/pins/pinned.yaml", []byte("runtime: pinned\n"))
	reader.put(testRepo, "main", "runtimes/foreign.yaml", testRecipeYAML("foreign", "ghcr.io/other/harness-base@"+oldDigest))
	reader.put(testRepo, "main", "runtimes/placeholder.yaml", testRecipeYAML("placeholder", oldRepo+"@sha256:"+strings.Repeat("0", 64)))
	reader.put(testRepo, "main", "runtimes/current.yaml", testRecipeYAML("current", newBase))
	builder := newFakeBuilder()
	svc := NewService(cfg, NewMemoryStore(), reader, builder,
		&PinProposer{GitHub: newFakePinGitHub("runtimes/pinned.yaml", recipe)}, "test-owner")
	svc.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()

	report, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{DryRun: true})
	if failure != nil {
		t.Fatalf("dry run: %v", failure)
	}
	if !report.Changed || len(report.Affected) != 1 || report.Affected[0].Runtime != "pinned" {
		t.Fatalf("dry run report = %+v", report)
	}
	skipped := map[string]string{}
	for _, s := range report.Skipped {
		skipped[s.Runtime] = s.Reason
	}
	if skipped["foreign"] != "base_not_harness" {
		t.Fatalf("foreign recipe skip = %v, want base_not_harness", skipped)
	}
	if skipped["placeholder"] != "placeholder_base" {
		t.Fatalf("placeholder recipe skip = %v, want placeholder_base", skipped)
	}
	if skipped["current"] != "current_base" {
		t.Fatalf("current recipe skip = %v, want current_base", skipped)
	}

	report, failure = svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("sweep: %v", failure)
	}
	if len(report.Affected) != 1 || report.Affected[0].Action != "created" {
		t.Fatalf("sweep report = %+v", report)
	}
	build, err := svc.Get(ctx, report.Affected[0].BuildID)
	if err != nil {
		t.Fatalf("get build: %v", err)
	}
	if build.Base.Image != oldRepo || build.Base.Digest != newDigest {
		t.Fatalf("base update build base = %+v", build.Base)
	}
	if !strings.Contains(build.RecipeYAML, "base: "+newBase) {
		t.Fatalf("proposed recipe YAML = %s", build.RecipeYAML)
	}
}

func TestBaseUpdateSameDigestRepositorySwitchIsOperatorMigration(t *testing.T) {
	oldRepo := testHarnessRepo
	newRepo := "registry.internal.example.com:5000/team/harness-base"
	sameDigest := testBaseDigest
	newBase := newRepo + "@" + sameDigest
	cfg := testConfig()
	cfg.HarnessBase = newBase
	reader := newFakeReader()
	reader.put(testRepo, "main", "runtimes/pinned.yaml", testRecipeYAML("pinned", oldRepo+"@"+sameDigest))
	reader.put(testRepo, "main", "runtimes/pins/pinned.yaml", []byte("runtime: pinned\n"))
	svc := NewService(cfg, NewMemoryStore(), reader, newFakeBuilder(),
		&PinProposer{GitHub: newFakePinGitHub("runtimes/pinned.yaml", testRecipeYAML("pinned", oldRepo+"@"+sameDigest))}, "test-owner")
	svc.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()
	// The previous sweep already recorded this digest under the old repository.
	owner := svc.Owner + ":base-sweep"
	if claimed, err := svc.Store.ClaimBaseSweep(ctx, owner, svc.Now(), time.Minute); err != nil || !claimed {
		t.Fatalf("claim seed sweep: claimed=%v err=%v", claimed, err)
	}
	if err := svc.Store.CompleteBaseSweep(ctx, owner, svc.Now(), BaseState{
		CurrentBaseDigest: sameDigest, LastSeenDigest: sameDigest,
	}); err != nil {
		t.Fatalf("seed base state: %v", err)
	}
	report, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("same-digest switch sweep: %v", failure)
	}
	if report.Changed || len(report.Affected) != 0 {
		t.Fatalf("same-digest repository switch triggered sweep: %+v", report)
	}
	list, _ := svc.List(ctx, ListFilter{})
	if len(list.Items) != 0 {
		t.Fatalf("same-digest repository switch created builds: %d", len(list.Items))
	}
}

func TestBaseUpdateRetryIdempotent(t *testing.T) {
	oldBase := testHarnessRepo + "@" + testBaseDigest
	newDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	newBase := testHarnessRepo + "@" + newDigest
	cfg := testConfig()
	cfg.HarnessBase = newBase
	reader := newFakeReader()
	recipe := testRecipeYAML("pinned", oldBase)
	reader.put(testRepo, "main", "runtimes/pinned.yaml", recipe)
	reader.put(testRepo, "main", "runtimes/pins/pinned.yaml", []byte("runtime: pinned\n"))
	svc := NewService(cfg, NewMemoryStore(), reader, newFakeBuilder(), &PinProposer{GitHub: newFakePinGitHub("runtimes/pinned.yaml", recipe)}, "test-owner")
	svc.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()
	report1, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil || len(report1.Affected) != 1 {
		t.Fatalf("first sweep: %v %+v", failure, report1)
	}
	// Reset base state to force a second sweep over the same recipes and
	// verify the duplicate content returns the existing build.
	sweepOwner := svc.Owner + ":base-sweep"
	if claimed, _ := svc.Store.ClaimBaseSweep(ctx, sweepOwner, svc.Now(), time.Minute); !claimed {
		t.Fatal("could not claim base sweep for reset")
	}
	if err := svc.Store.CompleteBaseSweep(ctx, sweepOwner, svc.Now(), BaseState{}); err != nil {
		t.Fatal(err)
	}
	report2, failure := svc.BaseUpdate(ctx, BaseUpdateRequest{})
	if failure != nil {
		t.Fatalf("second sweep: %v", failure)
	}
	if len(report2.Affected) != 1 || report2.Affected[0].Action != "existing" || report2.Affected[0].BuildID != report1.Affected[0].BuildID {
		t.Fatalf("retry sweep = %+v", report2)
	}
}
