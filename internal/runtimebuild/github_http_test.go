package runtimebuild

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTokens struct {
	mu        sync.Mutex
	platform  string
	config    string
	platformN int
	configN   int
	configErr error
}

func (f *fakeTokens) PlatformToken(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.platformN++
	return f.platform, nil
}

func (f *fakeTokens) ConfigToken(_ context.Context, repository string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.configErr != nil {
		return "", f.configErr
	}
	f.configN++
	if f.config == "" {
		return "config-token-for-" + repository, nil
	}
	return f.config, nil
}

func testBuildForClient() Build {
	return Build{
		ID:              "rb_11111111-1111-4111-8111-111111111111",
		Recipe:          RecipeRef{Repository: "agentarchdev/agentarch-config", Commit: testCommit, Path: "runtimes/workbench.yaml", Name: "workbench", Digest: testRecipeDigest},
		Base:            BaseRef{Image: testHarnessRepo, Digest: testBaseDigest},
		Platforms:       PlatformsRef{Requested: []string{"linux/amd64", "linux/arm64"}},
		ImageRepository: "ghcr.io/agentarchdev/agentarch/runtimes/workbench",
		RecipeYAML:      "name: workbench\nbase: " + testBaseRef + "\nsetup:\n  - echo hello\n",
	}
}

func TestActionsClientDispatchAndQueries(t *testing.T) {
	build := testBuildForClient()
	var (
		mu       sync.Mutex
		requests []string
		dispatch map[string]any
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer platform-token" {
			t.Errorf("Authorization = %q, want platform token", got)
		}
		if r.Header.Get("X-GitHub-Api-Version") != githubAPIVersion {
			t.Errorf("API version = %q", r.Header.Get("X-GitHub-Api-Version"))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/agentarchdev/agentarch/actions/workflows/runtime-build.yml/dispatches":
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &dispatch); err != nil {
				t.Errorf("decode dispatch: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 42, "status": "queued", "html_url": "https://github.com/agentarchdev/agentarch/actions/runs/42",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch/actions/workflows/runtime-build.yml/runs":
			if r.URL.Query().Get("event") != "workflow_dispatch" || r.URL.Query().Get("per_page") != "100" {
				t.Errorf("runs query = %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []map[string]any{
				{"id": 1, "display_title": RunTitle("rb_other")},
				{"id": 42, "display_title": RunTitle(build.ID), "status": "in_progress"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch/actions/runs/42":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "status": "completed", "conclusion": "success"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch/actions/runs/42/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []map[string]any{{"id": 7, "name": "build", "status": "completed", "conclusion": "success"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch/actions/runs/42/artifacts":
			_ = json.NewEncoder(w).Encode(map[string]any{"artifacts": []map[string]any{
				{"id": 9, "name": ArtifactName, "size_in_bytes": 10, "expired": false, "archive_download_url": "https://api.github.com/repos/agentarchdev/agentarch/actions/artifacts/9/zip"},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/agentarchdev/agentarch/actions/runs/42/cancel":
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	tokens := &fakeTokens{platform: "platform-token"}
	client := NewActionsClient(api.URL, api.Client(), tokens, "agentarchdev/agentarch", "runtime-build.yml", "main")
	client.BuildTimeout = MaxBuildTimeout
	ctx := context.Background()

	run, err := client.Dispatch(ctx, build)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if run.ID != 42 || run.HTMLURL == "" {
		t.Fatalf("dispatch run = %+v", run)
	}
	if dispatch["ref"] != "main" || dispatch["return_run_details"] != true {
		t.Fatalf("dispatch payload = %+v", dispatch)
	}
	inputs, _ := dispatch["inputs"].(map[string]any)
	if len(inputs) != 9 {
		t.Fatalf("inputs = %d, want exactly 9: %+v", len(inputs), inputs)
	}
	if inputs["timeout_minutes"] != "60" {
		t.Fatalf("timeout_minutes = %v, want 60 from the bounded platform timeout", inputs["timeout_minutes"])
	}
	wantInputs := DispatchInputs(build, TimeoutMinutes(client.BuildTimeout))
	for key, want := range wantInputs {
		if inputs[key] != want {
			t.Fatalf("input %s = %v, want %v", key, inputs[key], want)
		}
	}
	for _, forbidden := range []string{"token", "secret", "password"} {
		for key := range inputs {
			if strings.Contains(strings.ToLower(key), forbidden) {
				t.Fatalf("dispatch input %q looks credential-like", key)
			}
		}
	}

	found, ok, err := client.FindRun(ctx, build.ID)
	if err != nil || !ok || found.ID != 42 {
		t.Fatalf("FindRun = %+v, %v, %v", found, ok, err)
	}
	if _, ok, err := client.FindRun(ctx, "rb_absent"); err != nil || ok {
		t.Fatalf("FindRun absent = %v, %v", ok, err)
	}
	got, err := client.GetRun(ctx, 42)
	if err != nil || got.Conclusion != "success" {
		t.Fatalf("GetRun = %+v, %v", got, err)
	}
	jobs, err := client.ListJobs(ctx, 42)
	if err != nil || len(jobs) != 1 || jobs[0].ID != 7 {
		t.Fatalf("ListJobs = %+v, %v", jobs, err)
	}
	artifacts, err := client.ListArtifacts(ctx, 42)
	if err != nil || len(artifacts) != 1 || artifacts[0].Name != ArtifactName {
		t.Fatalf("ListArtifacts = %+v, %v", artifacts, err)
	}
	if err := client.CancelRun(ctx, 42); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	if tokens.platformN != len(requests) {
		t.Fatalf("platform token calls = %d, want one per request (%d)", tokens.platformN, len(requests))
	}
	if tokens.configN != 0 {
		t.Fatalf("actions client minted %d config tokens, want 0", tokens.configN)
	}
}

func TestActionsClientDownloadsDropAuthOnRedirect(t *testing.T) {
	var storageAuth, apiAuth string
	var storage *httptest.Server
	storage = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/artifact.zip":
			_, _ = w.Write([]byte("zip-bytes"))
		case "/job.log":
			_, _ = w.Write([]byte("log line"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer storage.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiAuth = r.Header.Get("Authorization")
		switch {
		case strings.HasSuffix(r.URL.Path, "/artifacts/9/zip"):
			http.Redirect(w, r, storage.URL+"/artifact.zip", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/jobs/7/logs"):
			http.Redirect(w, r, storage.URL+"/job.log", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	tokens := &fakeTokens{platform: "platform-token"}
	client := NewActionsClient(api.URL, api.Client(), tokens, "agentarchdev/agentarch", "runtime-build.yml", "main")
	ctx := context.Background()
	artifact, err := client.DownloadArtifact(ctx, WorkflowArtifact{
		ID: 9, ArchiveDownloadURL: api.URL + "/repos/agentarchdev/agentarch/actions/artifacts/9/zip",
	}, 1024)
	if err != nil {
		t.Fatalf("DownloadArtifact: %v", err)
	}
	if string(artifact) != "zip-bytes" {
		t.Fatalf("artifact = %q", artifact)
	}
	if apiAuth != "Bearer platform-token" {
		t.Fatalf("API request auth = %q", apiAuth)
	}
	if storageAuth != "" {
		t.Fatalf("storage request leaked Authorization %q", storageAuth)
	}
	logText, err := client.GetJobLog(ctx, 7, 1024)
	if err != nil {
		t.Fatalf("GetJobLog: %v", err)
	}
	if logText != "log line" {
		t.Fatalf("log = %q", logText)
	}
	if storageAuth != "" {
		t.Fatalf("log download leaked Authorization %q", storageAuth)
	}
}

func TestActionsClientRetriesTransientErrorsAndRefusesRedirects(t *testing.T) {
	var calls int
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		switch r.URL.Path {
		case "/repos/agentarchdev/agentarch/actions/runs/1":
			if call == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"id":1,"status":"queued"}`))
		case "/repos/agentarchdev/agentarch/actions/runs/2":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/repos/agentarchdev/agentarch/actions/runs/3":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("token platform-token rejected"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	tokens := &fakeTokens{platform: "platform-token"}
	client := NewActionsClient(api.URL, api.Client(), tokens, "agentarchdev/agentarch", "runtime-build.yml", "main")
	client.RetryBase = 1
	client.Sleep = func(context.Context, time.Duration) error { return nil }
	if _, err := client.GetRun(context.Background(), 1); err != nil {
		t.Fatalf("transient retry GetRun: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if _, err := client.GetRun(context.Background(), 2); err == nil {
		t.Fatalf("redirect was not refused")
	}
	_, err := client.GetRun(context.Background(), 3)
	if err == nil {
		t.Fatalf("401 did not fail")
	}
	if strings.Contains(err.Error(), "platform-token") {
		t.Fatalf("error leaked token: %v", err)
	}
	reason, _ := ClassifyDispatchError(err)
	if reason != "dispatch_unauthorized" {
		t.Fatalf("401 reason = %q", reason)
	}
	reason, _ = ClassifyDispatchError(&GitHubError{Method: "POST", Path: "/dispatches", StatusCode: http.StatusNotFound})
	if reason != "workflow_not_found" {
		t.Fatalf("404 reason = %q", reason)
	}
	reason, _ = ClassifyDispatchError(fmt.Errorf("%w: missing", ErrAppNotConfigured))
	if reason != "app_not_configured" {
		t.Fatalf("app reason = %q", reason)
	}
	reason, _ = ClassifyDispatchError(&GitHubError{Method: "POST", Path: "/dispatches", StatusCode: http.StatusBadGateway})
	if reason != "workflow_dispatch_failed" {
		t.Fatalf("generic reason = %q", reason)
	}
}

func TestConfigClientRecipeReadAndErrors(t *testing.T) {
	recipe := "name: workbench\nbase: " + testBaseRef + "\nsetup:\n  - echo hello\n"
	var paths []string
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer config-token" {
			t.Errorf("Authorization = %q, want config token", got)
		}
		switch {
		case r.URL.Path == "/repos/agentarchdev/agentarch-config/contents/runtimes/workbench.yaml":
			ref := r.URL.Query().Get("ref")
			if ref == "missing-commit" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if ref == "missing-recipe" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if ref == "denied" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "workbench.yaml", "type": "file", "path": "runtimes/workbench.yaml",
				"sha": "blob-sha", "encoding": "base64", "size": len(recipe),
				"content": base64.StdEncoding.EncodeToString([]byte(recipe)),
			})
		case strings.HasPrefix(r.URL.Path, "/repos/agentarchdev/agentarch-config/commits/"):
			sha := strings.TrimPrefix(r.URL.Path, "/repos/agentarchdev/agentarch-config/commits/")
			if sha == "missing-commit" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"sha":"` + sha + `"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	client := NewConfigClient(api.URL, api.Client(), &fakeTokens{config: "config-token"})
	ctx := context.Background()
	raw, err := client.ReadRecipe(ctx, "agentarchdev/agentarch-config", testCommit, "runtimes/workbench.yaml")
	if err != nil {
		t.Fatalf("ReadRecipe: %v", err)
	}
	if string(raw) != recipe {
		t.Fatalf("recipe bytes mismatch")
	}
	if len(paths) == 0 || !strings.Contains(paths[0], "/contents/runtimes/workbench.yaml?ref="+testCommit) {
		t.Fatalf("request path = %v", paths)
	}
	var readErr *RecipeReadError
	if _, err := client.ReadRecipe(ctx, "agentarchdev/agentarch-config", "missing-commit", "runtimes/workbench.yaml"); !errors.As(err, &readErr) || readErr.Kind != "commit_not_found" {
		t.Fatalf("missing commit error = %#v", err)
	}
	if _, err := client.ReadRecipe(ctx, "agentarchdev/agentarch-config", "missing-recipe", "runtimes/workbench.yaml"); !errors.As(err, &readErr) || readErr.Kind != "recipe_not_found" {
		t.Fatalf("missing recipe error = %#v", err)
	}
	if _, err := client.ReadRecipe(ctx, "agentarchdev/agentarch-config", "denied", "runtimes/workbench.yaml"); !errors.As(err, &readErr) || readErr.Kind != "fetch_unauthorized" {
		t.Fatalf("denied error = %#v", err)
	}
}

func TestConfigClientPinGitHubCalls(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	var lastBody map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls[r.Method+" "+r.URL.Path]++
		if len(body) > 0 {
			_ = json.Unmarshal(body, &lastBody)
		}
		mu.Unlock()
		if strings.Contains(r.URL.Path, "/merge") || strings.Contains(r.URL.Path, "/review") || strings.Contains(r.URL.Path, "/approve") {
			t.Errorf("forbidden merge/review call: %s %s", r.Method, r.URL.Path)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch-config":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch-config/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"head-sha"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch-config/git/ref/heads/agentarch/runtime-pin/workbench":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch-config/contents/runtimes/pins/workbench.yaml":
			_, _ = w.Write([]byte(`{"type":"file","sha":"pin-sha","encoding":"base64","content":"` + base64.StdEncoding.EncodeToString([]byte("old")) + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch-config/contents/runtimes":
			_, _ = w.Write([]byte(`[{"name":"workbench.yaml","path":"runtimes/workbench.yaml","type":"file"},{"name":"pins","path":"runtimes/pins","type":"dir"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/agentarchdev/agentarch-config/git/refs":
			_, _ = w.Write([]byte(`{"ref":"refs/heads/x"}`))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/repos/agentarchdev/agentarch-config/contents/"):
			_, _ = w.Write([]byte(`{"content":{"sha":"new-sha"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/agentarchdev/agentarch-config/pulls":
			_, _ = w.Write([]byte(`[{"number":5,"title":"runtime(workbench): pin abc","html_url":"https://github.com/x/y/pull/5","state":"open","head":{"ref":"agentarch/runtime-pin/workbench"},"base":{"ref":"main"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/agentarchdev/agentarch-config/pulls":
			_, _ = w.Write([]byte(`{"number":6,"html_url":"https://github.com/x/y/pull/6","title":"t","state":"open","draft":false,"head":{"ref":"agentarch/runtime-pin/workbench"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/agentarchdev/agentarch-config/pulls/5":
			_, _ = w.Write([]byte(`{"number":5,"html_url":"https://github.com/x/y/pull/5"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/agentarchdev/agentarch-config/issues/5/labels":
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	tokens := &fakeTokens{config: "config-token"}
	client := NewConfigClient(api.URL, api.Client(), tokens)
	ctx := context.Background()
	repo := "agentarchdev/agentarch-config"

	branch, sha, err := client.DefaultBranchHead(ctx, repo)
	if err != nil || branch != "main" || sha != "head-sha" {
		t.Fatalf("DefaultBranchHead = %q %q %v", branch, sha, err)
	}
	if sha, found, err := client.BranchHeadInfo(ctx, repo, "agentarch/runtime-pin/workbench"); err != nil || found {
		t.Fatalf("BranchHeadInfo missing = %q %v %v", sha, found, err)
	}
	file, found, err := client.GetFile(ctx, repo, "main", "runtimes/pins/workbench.yaml")
	if err != nil || !found || file.SHA != "pin-sha" || string(file.Content) != "old" {
		t.Fatalf("GetFile = %+v %v %v", file, found, err)
	}
	if exists, err := client.PathExists(ctx, repo, "main", "runtimes/pins/workbench.yaml"); err != nil || !exists {
		t.Fatalf("PathExists = %v %v", exists, err)
	}
	names, err := client.ListRecipes(ctx, repo, "head-sha")
	if err != nil || len(names) != 1 || names[0] != "workbench" {
		t.Fatalf("ListRecipes = %v %v", names, err)
	}
	if err := client.CreateBranch(ctx, repo, "agentarch/runtime-pin/workbench", "head-sha"); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	if lastBody["ref"] != "refs/heads/agentarch/runtime-pin/workbench" || lastBody["sha"] != "head-sha" {
		t.Fatalf("CreateBranch body = %+v", lastBody)
	}
	if err := client.PutFile(ctx, repo, "agentarch/runtime-pin/workbench", "runtimes/pins/workbench.yaml", "msg", []byte("new"), "pin-sha"); err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if lastBody["branch"] != "agentarch/runtime-pin/workbench" || lastBody["sha"] != "pin-sha" || lastBody["message"] != "msg" {
		t.Fatalf("PutFile body = %+v", lastBody)
	}
	if decoded, _ := base64.StdEncoding.DecodeString(lastBody["content"].(string)); string(decoded) != "new" {
		t.Fatalf("PutFile content = %q", decoded)
	}
	prs, err := client.ListOpenPRs(ctx, repo)
	if err != nil || len(prs) != 1 || prs[0].Number != 5 {
		t.Fatalf("ListOpenPRs = %+v %v", prs, err)
	}
	created, err := client.CreatePR(ctx, repo, "title", "body", "agentarch/runtime-pin/workbench", "main")
	if err != nil || created.Number != 6 {
		t.Fatalf("CreatePR = %+v %v", created, err)
	}
	if lastBody["draft"] != false {
		t.Fatalf("CreatePR draft = %v, want false", lastBody["draft"])
	}
	if _, err := client.UpdatePR(ctx, repo, 5, "new title", "new body"); err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	if lastBody["title"] != "new title" || lastBody["body"] != "new body" {
		t.Fatalf("UpdatePR body = %+v", lastBody)
	}
	if err := client.ClosePR(ctx, repo, 5); err != nil {
		t.Fatalf("ClosePR: %v", err)
	}
	if lastBody["state"] != "closed" {
		t.Fatalf("ClosePR body = %+v", lastBody)
	}
	if err := client.AddLabel(ctx, repo, 5, "runtime-pin"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	labels, _ := lastBody["labels"].([]any)
	if len(labels) != 1 || labels[0] != "runtime-pin" {
		t.Fatalf("AddLabel body = %+v", lastBody)
	}
	if tokens.configN == 0 || tokens.platformN != 0 {
		t.Fatalf("token calls config=%d platform=%d", tokens.configN, tokens.platformN)
	}
}

func TestAppCredentialsValidationAndPermissions(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	creds := AppCredentials{
		AppID: "123", PrivateKey: string(pemBytes),
		PlatformInstallationID: "456", ConfigInstallationID: "789",
	}
	if err := ValidateAppCredentials(creds, "Secret ns/agentarch-builder"); err != nil {
		t.Fatalf("valid creds rejected: %v", err)
	}
	bad := creds
	bad.PrivateKey = "not a key"
	if err := ValidateAppCredentials(bad, "Secret ns/agentarch-builder"); !errors.Is(err, ErrAppNotConfigured) {
		t.Fatalf("bad key error = %v", err)
	}
	if strings.Contains(ValidateAppCredentials(bad, "Secret ns/agentarch-builder").Error(), "not a key") {
		t.Fatalf("credential error echoed the value")
	}
	bad = creds
	bad.AppID = "abc"
	if err := ValidateAppCredentials(bad, "Secret ns/agentarch-builder"); !errors.Is(err, ErrAppNotConfigured) {
		t.Fatalf("bad app id error = %v", err)
	}
	if got := PlatformPermissions(); got["actions"] != "write" || len(got) != 2 {
		t.Fatalf("PlatformPermissions = %v", got)
	}
	if got := ConfigPermissions(); got["contents"] != "write" || got["pull_requests"] != "write" || len(got) != 3 {
		t.Fatalf("ConfigPermissions = %v", got)
	}
}
