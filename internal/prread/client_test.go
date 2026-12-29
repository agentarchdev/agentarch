package prread

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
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

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/gitcred"
)

type recordingTokenSource struct {
	mu         sync.Mutex
	token      string
	err        error
	workspaces []string
	repos      []string
}

func (r *recordingTokenSource) Token(_ context.Context, workspace, repository string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workspaces = append(r.workspaces, workspace)
	r.repos = append(r.repos, repository)
	if r.err != nil {
		return "", r.err
	}
	return r.token, nil
}

func TestClientReadsPullRequestMetadataAndSendsBearerToken(t *testing.T) {
	var gotAuth, gotAccept, gotVersion, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotVersion = r.Header.Get("X-GitHub-Api-Version")
		gotPath = r.URL.Path
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":123,"title":"t","body":"b","state":"closed","html_url":"https://github.com/agentarchdev/agentarch/pull/123","merged":false,"merged_at":null,"user":{"login":"alice","type":"User"},"head":{"ref":"agentarch/run-x","sha":"abc"},"base":{"ref":"main","sha":"def","repo":{"full_name":"agentarchdev/agentarch"}}}`)
	}))
	defer server.Close()

	tokens := &recordingTokenSource{token: "read-token"}
	client := NewWithEndpoint(server.URL, tokens, server.Client())
	pr, err := client.PullRequest(context.Background(), "ws-a", "agentarchdev/agentarch", 123)
	if err != nil {
		t.Fatalf("PullRequest() unexpected error: %v", err)
	}
	if pr.Number != 123 || pr.Head.Ref != "agentarch/run-x" || pr.Base.Repo.FullName != "agentarchdev/agentarch" {
		t.Fatalf("PullRequest() = %+v", pr)
	}
	if gotAuth != "Bearer read-token" || !strings.Contains(gotAccept, "application/vnd.github+json") ||
		gotVersion != apiVersion || gotPath != "/repos/agentarchdev/agentarch/pulls/123" {
		t.Fatalf("request = auth %q accept %q version %q path %q", gotAuth, gotAccept, gotVersion, gotPath)
	}
	if len(tokens.workspaces) != 1 || tokens.workspaces[0] != "ws-a" ||
		len(tokens.repos) != 1 || tokens.repos[0] != "agentarchdev/agentarch" {
		t.Fatalf("token calls = %v / %v, want one for ws-a/agentarchdev/agentarch", tokens.workspaces, tokens.repos)
	}
}

func TestClientReadsReviewsCommentsAndPullRequestComments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/9/reviews":
			_, _ = io.WriteString(w, `[{"id":456,"state":"CHANGES_REQUESTED","body":"fix it","html_url":"https://example.invalid/456","commit_id":"abc","user":{"login":"alice","type":"User"}}]`)
		case "/repos/o/r/pulls/9/reviews/456/comments":
			_, _ = io.WriteString(w, `[{"id":11,"body":"inline reason","html_url":"https://example.invalid/11","path":"src/a.go","pull_request_review_id":456,"user":{"login":"alice","type":"User"}}]`)
		case "/repos/o/r/issues/9/comments":
			_, _ = io.WriteString(w, `[{"id":22,"body":"please fix","html_url":"https://example.invalid/22","user":{"login":"alice","type":"User"}}]`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "read-token"}, server.Client())
	ctx := context.Background()
	reviews, err := client.Reviews(ctx, "ws", "o/r", 9)
	if err != nil || len(reviews) != 1 || reviews[0].ID != 456 || reviews[0].State != "CHANGES_REQUESTED" {
		t.Fatalf("Reviews() = %+v, %v", reviews, err)
	}
	reviewComments, err := client.ReviewComments(ctx, "ws", "o/r", 9, 456)
	if err != nil || len(reviewComments) != 1 || reviewComments[0].PullRequestReviewID != 456 {
		t.Fatalf("ReviewComments() = %+v, %v", reviewComments, err)
	}
	issueComments, err := client.IssueComments(ctx, "ws", "o/r", 9)
	if err != nil || len(issueComments) != 1 || issueComments[0].Body != "please fix" {
		t.Fatalf("IssueComments() = %+v, %v", issueComments, err)
	}
	if _, err := client.ReviewComments(ctx, "ws", "o/r", 9, 0); err == nil {
		t.Fatal("ReviewComments accepted a zero review id")
	}
}

func TestClientPaginatesFilesAndBuildsRedactedSummary(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.URL.Path != "/repos/o/r/pulls/9/files" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "1":
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?per_page=100&page=2>; rel="next", <%s%s?per_page=100&page=2>; rel="last"`, "http://"+r.Host, r.URL.Path, "http://"+r.Host, r.URL.Path))
			_, _ = io.WriteString(w, `[{"filename":"src/a.go","status":"modified","additions":1,"deletions":0,"patch":"@@ -0,0 +1 @@\n+ghp_abcdefghijklmnopqrstuvwxyz0123456789\n"}]`)
		case "2":
			_, _ = io.WriteString(w, `[{"filename":".github/workflows/ci.yml","status":"modified","additions":2,"deletions":1,"patch":"+secret workflow"},{"filename":"go.sum","status":"modified","additions":1,"deletions":1,"patch":"+dep"}]`)
		default:
			t.Errorf("unexpected page %q", r.URL.Query().Get("page"))
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "read-token"}, server.Client())
	summary, digest, err := client.DiffSummary(context.Background(), "ws", "o/r", 9)
	if err != nil {
		t.Fatalf("DiffSummary() unexpected error: %v", err)
	}
	if len(paths) != 2 || !strings.Contains(paths[1], "page=2") {
		t.Fatalf("requested pages = %v, want two pages", paths)
	}
	for _, want := range []string{"src/a.go", "[redacted]", ".github/workflows/ci.yml", "content omitted", "go.sum", "lockfile body omitted"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "ghp_abcdef") || strings.Contains(summary, "secret workflow") || strings.Contains(summary, "+dep") {
		t.Fatalf("summary leaked content:\n%s", summary)
	}
	if digest != Digest(summary) {
		t.Fatalf("digest = %q, want digest of summary", digest)
	}
}

func TestClientStopsAtAFullPageWithoutLink(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"filename":"a.go"},{"filename":"b.go"}]`)
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "t"}, server.Client())
	client.PerPage = 2
	files, err := client.Files(context.Background(), "ws", "o/r", 1)
	if err != nil || len(files) != 2 || calls != 1 {
		t.Fatalf("Files() = %+v, %v calls=%d, want 2 files over 1 call", files, err, calls)
	}
}

func TestClientBoundsResponseSizePagesAndItems(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/repos/o/r/pulls/1/files" {
			if r.URL.Query().Get("per_page") == "100" || r.Header.Get("X-Oversize") != "" {
				_, _ = io.WriteString(w, `[{"filename":"a.go","patch":"`+strings.Repeat("x", 4096)+`"}]`)
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s?per_page=1&page=2>; rel="next"`, r.URL.Path))
			_, _ = io.WriteString(w, `[{"filename":"a.go"}]`)
			return
		}
		_, _ = io.WriteString(w, `[{"filename":"a.go"}]`)
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "t"}, server.Client())
	client.MaxResponseBytes = 1024
	if _, err := client.Files(context.Background(), "ws", "o/r", 1); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Files() with oversized response = %v, want a size bound error", err)
	}
	// Page/item bounds: a server that always returns a full page eventually
	// hits the configured page cap.
	client = NewWithEndpoint(server.URL, &recordingTokenSource{token: "t"}, server.Client())
	client.PerPage = 1
	client.MaxPages = 2
	client.MaxItems = 100
	if _, err := client.Files(context.Background(), "ws", "o/r", 1); err == nil || !strings.Contains(err.Error(), "pages") {
		t.Fatalf("Files() with endless pages = %v, want a page bound error", err)
	}
	client = NewWithEndpoint(server.URL, &recordingTokenSource{token: "t"}, server.Client())
	client.PerPage = 1
	client.MaxPages = 10
	client.MaxItems = 1
	if _, err := client.Files(context.Background(), "ws", "o/r", 1); err == nil || !strings.Contains(err.Error(), "items") {
		t.Fatalf("Files() with too many items = %v, want an item bound error", err)
	}
}

func TestClientRejectsHTTPErrorsWithoutLeakingBodyOrToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "upstream echoed ghp_abcdefghijklmnopqrstuvwxyz0123456789")
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "secret-token-value"}, server.Client())
	_, err := client.PullRequest(context.Background(), "ws", "o/r", 1)
	if err == nil {
		t.Fatal("PullRequest() accepted a 403")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("error = %v, want *APIError 403", err)
	}
	if strings.Contains(err.Error(), "ghp_abcdef") || strings.Contains(err.Error(), "secret-token-value") {
		t.Fatalf("error leaked response/token data: %v", err)
	}
}

func TestClientBoundsRequestTimeAndPaginationHost(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer slow.Close()
	client := NewWithEndpoint(slow.URL, &recordingTokenSource{token: "t"}, slow.Client())
	client.Timeout = 20 * time.Millisecond
	if _, err := client.PullRequest(context.Background(), "ws", "o/r", 1); err == nil {
		t.Fatal("PullRequest() did not honor the request timeout")
	}

	// A pagination Link to another host must not receive the bearer token.
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", `<http://example.invalid/steal?page=2>; rel="next"`)
		_, _ = io.WriteString(w, `[{"filename":"a.go"}]`)
	}))
	defer foreign.Close()
	client = NewWithEndpoint(foreign.URL, &recordingTokenSource{token: "t"}, foreign.Client())
	client.PerPage = 1
	_, err := client.Files(context.Background(), "ws", "o/r", 1)
	if err == nil || !strings.Contains(err.Error(), "left the configured GitHub host") {
		t.Fatalf("Files() off-host Link = %v, want refusal", err)
	}
}

func TestClientRefusesRedirectsAndDoesNotForwardBearerToken(t *testing.T) {
	var targetCalls int
	var gotAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls++
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":123}`)
	}))
	defer target.Close()

	redirector := func(location func(r *http.Request) string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, location(r), http.StatusFound)
		}))
	}
	sameHostDifferentPort := redirector(func(*http.Request) string { return target.URL + "/steal" })
	defer sameHostDifferentPort.Close()
	crossHost := redirector(func(*http.Request) string {
		return strings.Replace(target.URL, "127.0.0.1", "localhost", 1) + "/steal"
	})
	defer crossHost.Close()

	for _, tc := range []struct {
		name   string
		source string
	}{
		{name: "same host different port", source: sameHostDifferentPort.URL},
		{name: "cross host", source: crossHost.URL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetCalls = 0
			gotAuth = ""
			client := NewWithEndpoint(tc.source, &recordingTokenSource{token: "read-token"}, http.DefaultClient)
			_, err := client.PullRequest(context.Background(), "ws", "o/r", 1)
			if err == nil {
				t.Fatal("PullRequest() followed a redirect, want refusal")
			}
			if !errors.Is(err, ErrRedirect) {
				t.Fatalf("PullRequest() error = %v, want ErrRedirect", err)
			}
			if targetCalls != 0 || gotAuth != "" {
				t.Fatalf("redirect target called=%d auth=%q, want no request or token", targetCalls, gotAuth)
			}
		})
	}
}

func TestClientValidatesInputsAndTokenFailure(t *testing.T) {
	client := New(nil)
	if _, err := client.PullRequest(context.Background(), "ws", "o/r", 1); err == nil {
		t.Fatal("PullRequest() accepted a nil token source")
	}
	client = NewWithEndpoint("http://example.invalid", &recordingTokenSource{token: "t"}, http.DefaultClient)
	if _, err := client.PullRequest(context.Background(), "ws", "not-a-repo", 1); err == nil {
		t.Fatal("PullRequest() accepted a malformed repository")
	}
	if _, err := client.PullRequest(context.Background(), "ws", "o/r", 0); err == nil {
		t.Fatal("PullRequest() accepted a zero number")
	}
	if _, err := client.PullRequest(context.Background(), " ", "o/r", 1); err == nil {
		t.Fatal("PullRequest() accepted an empty workspace")
	}
	client = NewWithEndpoint("http://example.invalid", &recordingTokenSource{err: errors.New("no token")}, http.DefaultClient)
	if _, err := client.PullRequest(context.Background(), "ws", "o/r", 1); err == nil {
		t.Fatal("PullRequest() ignored token failure")
	}
}

func TestReadOnlyPermissionsAreExact(t *testing.T) {
	scope, err := ScopeFor("agentarchdev/agentarch")
	if err != nil {
		t.Fatalf("ScopeFor() unexpected error: %v", err)
	}
	if len(scope.Repositories) != 1 || scope.Repositories[0] != "agentarch" {
		t.Fatalf("scope repositories = %v, want one repo name", scope.Repositories)
	}
	want := map[string]string{"pull_requests": "read", "issues": "read", "contents": "read", "metadata": "read"}
	if len(scope.Permissions) != len(want) {
		t.Fatalf("permissions = %v, want exactly %v", scope.Permissions, want)
	}
	for key, value := range want {
		if scope.Permissions[key] != value {
			t.Fatalf("permissions[%q] = %q, want %q", key, scope.Permissions[key], value)
		}
	}
	scope.Permissions["contents"] = "write"
	if ReadOnlyPermissions()["contents"] != "read" {
		t.Fatal("mutating a scope changed ReadOnlyPermissions()")
	}
}

type stubCredentialProvider struct {
	creds gitcred.Credentials
	err   error
}

func (s stubCredentialProvider) Credentials(context.Context, string) (gitcred.Credentials, error) {
	return s.creds, s.err
}

func testPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return string(pem.EncodeToMemory(block))
}

func TestAppTokenSourceMintsReadOnlyTokenForOneRepository(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"token":"installation-token","expires_at":"2026-12-13T16:00:00Z"}`)
	}))
	defer server.Close()
	source := AppTokenSource{
		Credentials: stubCredentialProvider{creds: gitcred.Credentials{
			AppID: "1234", InstallationID: "5678", PrivateKey: testPrivateKeyPEM(t),
		}},
		Tokens: githubapp.New(server.URL, server.Client()),
	}
	token, err := source.Token(context.Background(), "ws-a", "agentarchdev/agentarch")
	if err != nil {
		t.Fatalf("Token() unexpected error: %v", err)
	}
	if token != "installation-token" {
		t.Fatalf("token = %q, want installation-token", token)
	}
	if gotPath != "/app/installations/5678/access_tokens" || !strings.HasPrefix(gotAuth, "Bearer ") {
		t.Fatalf("token request path=%q auth=%q", gotPath, gotAuth)
	}
	var scope githubapp.Scope
	if err := json.Unmarshal([]byte(gotBody), &scope); err != nil {
		t.Fatalf("decode token request body: %v (body %q)", err, gotBody)
	}
	if len(scope.Repositories) != 1 || scope.Repositories[0] != "agentarch" {
		t.Fatalf("scope repositories = %v, want only agentarch", scope.Repositories)
	}
	want := map[string]string{"pull_requests": "read", "issues": "read", "contents": "read", "metadata": "read"}
	if len(scope.Permissions) != len(want) {
		t.Fatalf("scope permissions = %v, want exactly %v", scope.Permissions, want)
	}
	for key, value := range want {
		if scope.Permissions[key] != value {
			t.Fatalf("scope permissions[%q] = %q, want %q", key, scope.Permissions[key], value)
		}
	}
}

func TestAppTokenSourceRequiresConfiguredCredentials(t *testing.T) {
	if _, err := (AppTokenSource{}).Token(context.Background(), "ws", "o/r"); !errors.Is(err, gitcred.ErrNotConfigured) {
		t.Fatalf("Token() with no source = %v, want ErrNotConfigured", err)
	}
	source := AppTokenSource{
		Credentials: stubCredentialProvider{err: fmt.Errorf("%w: missing", gitcred.ErrNotConfigured)},
		Tokens:      githubapp.New("http://example.invalid", http.DefaultClient),
	}
	if _, err := source.Token(context.Background(), "ws", "o/r"); !errors.Is(err, gitcred.ErrNotConfigured) {
		t.Fatalf("Token() with missing secret = %v, want ErrNotConfigured", err)
	}
	source = AppTokenSource{Credentials: stubCredentialProvider{}, Tokens: githubapp.New("http://example.invalid", http.DefaultClient)}
	if _, err := source.Token(context.Background(), "ws", "bad"); err == nil {
		t.Fatal("Token() accepted a malformed repository")
	}
}

func TestClientReadsPullRequestWideReviewComments(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.URL.Path != "/repos/o/r/pulls/9/comments" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "1":
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?per_page=100&page=2>; rel="next"`, "http://"+r.Host, r.URL.Path))
			_, _ = io.WriteString(w, `[{"id":11,"body":"old review comment","pull_request_review_id":100,"created_at":"2026-12-13T15:50:00Z","user":{"login":"alice","type":"User"}}]`)
		case "2":
			_, _ = io.WriteString(w, `[{"id":22,"body":"newer review comment","pull_request_review_id":200,"created_at":"2026-12-13T16:10:00Z","user":{"login":"bob","type":"User"}}]`)
		default:
			t.Errorf("unexpected page %q", r.URL.Query().Get("page"))
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "read-token"}, server.Client())
	comments, err := client.PullRequestReviewComments(context.Background(), "ws", "o/r", 9)
	if err != nil {
		t.Fatalf("PullRequestReviewComments() unexpected error: %v", err)
	}
	if len(paths) != 2 || !strings.Contains(paths[1], "page=2") {
		t.Fatalf("requested pages = %v, want two pages", paths)
	}
	if len(comments) != 2 || comments[0].ID != 11 || comments[0].PullRequestReviewID != 100 ||
		comments[1].ID != 22 || comments[1].Body != "newer review comment" {
		t.Fatalf("PullRequestReviewComments() = %+v", comments)
	}
}

func TestPullRequestByHeadSelectsTheOpenSameRepositoryHead(t *testing.T) {
	var gotPath, gotState, gotHead string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotState = r.URL.Query().Get("state")
		gotHead = r.URL.Query().Get("head")
		_, _ = io.WriteString(w, `[
			{"number":1,"state":"closed","head":{"ref":"agentarch/run-run-1","sha":"abc","repo":{"full_name":"o/r"}},"base":{"repo":{"full_name":"o/r"}}},
			{"number":2,"state":"open","head":{"ref":"agentarch/run-run-1","sha":"abc","repo":{"full_name":"fork/r"}},"base":{"repo":{"full_name":"o/r"}}},
			{"number":3,"state":"open","head":{"ref":"other","sha":"abc","repo":{"full_name":"o/r"}},"base":{"repo":{"full_name":"o/r"}}},
			{"number":4,"state":"open","head":{"ref":"agentarch/run-run-1","sha":"def","repo":{"full_name":"o/r"}},"base":{"repo":{"full_name":"o/r"}}},
			{"number":5,"state":"open","head":{"ref":"agentarch/run-run-1","sha":"abc","repo":{"full_name":"o/r"}},"base":{"repo":{"full_name":"o/r"}}}
		]`)
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "read-token"}, server.Client())
	pull, found, err := client.PullRequestByHead(context.Background(), "ws", "o/r", "agentarch/run-run-1", "abc")
	if err != nil || !found {
		t.Fatalf("PullRequestByHead() found=%v err=%v", found, err)
	}
	if pull.Number != 5 {
		t.Fatalf("pull number = %d, want 5 (open, same repo, matching branch and sha)", pull.Number)
	}
	if gotPath != "/repos/o/r/pulls" || gotState != "open" || gotHead != "o:agentarch/run-run-1" {
		t.Fatalf("request path=%q state=%q head=%q", gotPath, gotState, gotHead)
	}
}

func TestPullRequestByHeadCommitFallbackAndForkRejection(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, `[{"number":9,"state":"open","head":{"ref":"agentarch/run-run-1","sha":"`+strings.Repeat("a", 40)+`","repo":{"full_name":"fork/r"}},"base":{"repo":{"full_name":"o/r"}}}]`)
	}))
	defer server.Close()
	client := NewWithEndpoint(server.URL, &recordingTokenSource{token: "read-token"}, server.Client())
	pull, found, err := client.PullRequestByHead(context.Background(), "ws", "o/r", "", strings.Repeat("a", 40))
	if err != nil || found || pull.Number != 0 {
		t.Fatalf("fork-only lookup = %+v found=%v err=%v, want not found", pull, found, err)
	}
	if gotPath != "/repos/o/r/commits/"+strings.Repeat("a", 40)+"/pulls" {
		t.Fatalf("commit fallback path = %q", gotPath)
	}
}

func TestPullRequestByHeadValidatesInputs(t *testing.T) {
	client := NewWithEndpoint("http://example.invalid", &recordingTokenSource{token: "read-token"}, http.DefaultClient)
	for name, tc := range map[string]struct{ repository, branch, sha string }{
		"no branch or sha": {"o/r", "", ""},
		"bad branch":       {"o/r", "agentarch/run-x?y", strings.Repeat("a", 40)},
		"bad sha":          {"o/r", "", "abc/def"},
		"bad repository":   {"not-a-repo", "agentarch/run-x", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := client.PullRequestByHead(context.Background(), "ws", tc.repository, tc.branch, tc.sha); err == nil {
				t.Fatal("PullRequestByHead() accepted invalid input")
			}
		})
	}
}

func TestCommitHeadResolvesRefThroughBoundedGET(t *testing.T) {
	var gotPath, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sha":"ABCDEF0123456789"}`)
	}))
	defer server.Close()
	tokens := &recordingTokenSource{token: "read-token"}
	client := NewWithEndpoint(server.URL, tokens, server.Client())
	sha, err := client.CommitHead(context.Background(), "ws-a", "owner/repo", "main")
	if err != nil {
		t.Fatalf("CommitHead() unexpected error: %v", err)
	}
	if sha != "abcdef0123456789" {
		t.Fatalf("sha = %q, want lower-case head", sha)
	}
	if gotPath != "/repos/owner/repo/commits/main" || gotAuth != "Bearer read-token" {
		t.Fatalf("request = path %q auth %q", gotPath, gotAuth)
	}
	if len(tokens.repos) != 1 || tokens.repos[0] != "owner/repo" {
		t.Fatalf("token repositories = %v", tokens.repos)
	}
	if _, err := client.CommitHead(context.Background(), "ws-a", "not-a-repo", "main"); err == nil {
		t.Fatal("CommitHead() accepted malformed repository")
	}
}
