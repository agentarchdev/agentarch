package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/lessonpublish"
	"github.com/agentarchdev/agentarch/internal/prread"
)

func newRESTTestServer(t *testing.T) (*httptest.Server, *state) {
	t.Helper()
	st := newState(7, itemNodeID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := httptest.NewServer(newHandler(logger, st))
	t.Cleanup(server.Close)
	return server, st
}

func postJSON(t *testing.T, url string, value any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal seed: %v", err)
	}
	resp, err := http.Post(url, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("post %s: %v", url, err)
	}
	return resp
}

func seedStub(t *testing.T, server *httptest.Server, seed map[string]any) {
	t.Helper()
	resp := postJSON(t, server.URL+"/_seed", seed)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("/_seed HTTP = %d: %s", resp.StatusCode, raw)
	}
}

func testRSAKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestGitHubTokenMintAndPullReadRoundTrip(t *testing.T) {
	server, st := newRESTTestServer(t)
	seedStub(t, server, map[string]any{
		"pulls": []map[string]any{{
			"number": 12, "title": "Fix the loader", "body": "Implements https://github.com/agentarchdev/agentarch/issues/1 for AgentArch run `run-abc`.",
			"state": "open", "head": map[string]any{"ref": "agentarch/run-abc", "sha": "head123"},
			"base": map[string]any{"ref": "main", "sha": "base123", "repo": map[string]any{"full_name": "agentarchdev/agentarch"}},
			"reviews": []map[string]any{{
				"id": 77, "state": "CHANGES_REQUESTED", "body": "Add the error case.",
				"commit_id": "head123", "submitted_at": "2026-10-01T10:00:00Z",
				"html_url": "https://github.com/agentarchdev/agentarch/pull/12#pullrequestreview-77",
				"user":     map[string]any{"login": "alice", "type": "User"},
			}},
			"review_comments": []map[string]any{{
				"id": 101, "body": "This branch drops the error.",
				"html_url": "https://github.com/agentarchdev/agentarch/pull/12#discussion_r101",
				"path":     "internal/loader.go", "commit_id": "head123",
				"pull_request_review_id": 77, "created_at": "2026-10-01T10:01:00Z",
				"user": map[string]any{"login": "alice", "type": "User"},
			}},
			"issue_comments": []map[string]any{{
				"id": 201, "body": "I will pick this up later.",
				"created_at": "2026-10-01T11:00:00Z",
				"user":       map[string]any{"login": "bob", "type": "User"},
			}},
			"files": []map[string]any{{
				"filename": "internal/loader.go", "status": "modified",
				"additions": 4, "deletions": 1, "changes": 5,
				"patch": "@@ -1 +1 @@\n-old\n+new\n+another",
			}},
		}},
		"issues": []map[string]any{{
			"number": 1,
			"comments": []map[string]any{{
				"id": 301, "body": "Card comment with a reason.",
				"created_at": "2026-10-01T12:00:00Z",
				"user":       map[string]any{"login": "carol", "type": "User"},
			}},
		}},
	})

	ctx := context.Background()
	tokens := githubapp.New(server.URL, server.Client())
	token, expires, err := tokens.ScopedToken(ctx, githubapp.Credentials{
		AppID: "1234", InstallationID: "5678", PrivateKey: testRSAKeyPEM(t),
	}, githubapp.Scope{
		Repositories: []string{"agentarch"},
		Permissions:  map[string]string{"pull_requests": "read", "issues": "read", "metadata": "read"},
	})
	if err != nil {
		t.Fatalf("ScopedToken() error: %v", err)
	}
	if token == "" || expires.IsZero() {
		t.Fatalf("ScopedToken() = (%q, %v), want a token and expiry", token, expires)
	}
	snapshot := st.githubSnapshot()
	mints, _ := snapshot["token_mints"].([]mintRecord)
	if len(mints) != 1 || mints[0].InstallationID != "5678" ||
		len(mints[0].Repositories) != 1 || mints[0].Repositories[0] != "agentarch" {
		t.Fatalf("token mints = %+v, want one scoped mint", mints)
	}

	client := prread.NewWithEndpoint(server.URL, prread.TokenSourceFunc(func(context.Context, string, string) (string, error) {
		return token, nil
	}), server.Client())
	client.PerPage = 1
	client.MaxPages = 10
	pull, err := client.PullRequest(ctx, "ws", "agentarchdev/agentarch", 12)
	if err != nil {
		t.Fatalf("PullRequest() error: %v", err)
	}
	if pull.Number != 12 || pull.Head.SHA != "head123" || pull.Base.Repo.FullName != "agentarchdev/agentarch" {
		t.Fatalf("PullRequest() = %+v", pull)
	}
	reviews, err := client.Reviews(ctx, "ws", "agentarchdev/agentarch", 12)
	if err != nil || len(reviews) != 1 || reviews[0].ID != 77 {
		t.Fatalf("Reviews() = (%+v, %v), want review 77", reviews, err)
	}
	comments, err := client.ReviewComments(ctx, "ws", "agentarchdev/agentarch", 12, 77)
	if err != nil || len(comments) != 1 || comments[0].ID != 101 {
		t.Fatalf("ReviewComments() = (%+v, %v), want comment 101", comments, err)
	}
	allComments, err := client.PullRequestReviewComments(ctx, "ws", "agentarchdev/agentarch", 12)
	if err != nil || len(allComments) != 1 {
		t.Fatalf("PullRequestReviewComments() = (%+v, %v)", allComments, err)
	}
	issueComments, err := client.IssueComments(ctx, "ws", "agentarchdev/agentarch", 12)
	if err != nil || len(issueComments) != 1 || issueComments[0].ID != 201 {
		t.Fatalf("IssueComments(pull) = (%+v, %v)", issueComments, err)
	}
	cardComments, err := client.IssueComments(ctx, "ws", "agentarchdev/agentarch", 1)
	if err != nil || len(cardComments) != 1 || cardComments[0].ID != 301 {
		t.Fatalf("IssueComments(card) = (%+v, %v)", cardComments, err)
	}
	summary, _, err := client.DiffSummary(ctx, "ws", "agentarchdev/agentarch", 12)
	if err != nil || !strings.Contains(summary, "internal/loader.go") {
		t.Fatalf("DiffSummary() = (%q, %v)", summary, err)
	}
}

func TestGitHubPullCommentPostAndReadBack(t *testing.T) {
	server, st := newRESTTestServer(t)
	seedStub(t, server, map[string]any{
		"pulls": []map[string]any{{
			"number": 15, "state": "open",
			"head": map[string]any{"ref": "agentarch/run-comment", "sha": "h"},
			"base": map[string]any{"ref": "main", "sha": "b", "repo": map[string]any{"full_name": "agentarchdev/agentarch"}},
		}},
	})
	body, _ := json.Marshal(map[string]string{
		"body": "Auto-fix started.\n\n<!-- pr-fix:agentarchdev/agentarch#15#head -->",
	})
	request, err := http.NewRequest(http.MethodPost,
		server.URL+"/repos/agentarchdev/agentarch/issues/15/comments", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build POST: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("POST comment: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("POST comment HTTP = %d, want 201", response.StatusCode)
	}
	read, err := server.Client().Get(server.URL + "/repos/agentarchdev/agentarch/issues/15/comments")
	if err != nil {
		t.Fatalf("GET comments: %v", err)
	}
	defer read.Body.Close()
	raw, _ := io.ReadAll(read.Body)
	if read.StatusCode != http.StatusOK || !strings.Contains(string(raw), "pr-fix:agentarchdev/agentarch#15#head") {
		t.Fatalf("GET comments = %d %s", read.StatusCode, raw)
	}
	snapshot := st.githubSnapshot()
	forbidden, _ := snapshot["forbidden"].([]requestRecord)
	if len(forbidden) != 0 {
		t.Fatalf("forbidden requests = %+v, want none for a pull comment", forbidden)
	}
}

func TestGitHubPaginationLinkKeepsTheSameOrigin(t *testing.T) {
	server, _ := newRESTTestServer(t)
	comments := make([]map[string]any, 0, 3)
	for i := 1; i <= 3; i++ {
		comments = append(comments, map[string]any{
			"id": i, "body": "comment", "created_at": "2026-10-01T10:00:00Z",
			"user": map[string]any{"login": "alice", "type": "User"},
		})
	}
	seedStub(t, server, map[string]any{
		"pulls": []map[string]any{{
			"number": 1, "state": "open",
			"head":           map[string]any{"ref": "agentarch/run-one", "sha": "h"},
			"base":           map[string]any{"ref": "main", "sha": "b", "repo": map[string]any{"full_name": "agentarchdev/agentarch"}},
			"issue_comments": comments,
		}},
	})
	client := prread.NewWithEndpoint(server.URL, prread.TokenSourceFunc(func(context.Context, string, string) (string, error) {
		return "token", nil
	}), server.Client())
	client.PerPage = 1
	client.MaxPages = 5
	got, err := client.IssueComments(context.Background(), "ws", "agentarchdev/agentarch", 1)
	if err != nil || len(got) != 3 {
		t.Fatalf("IssueComments() = (%d, %v), want 3 across pages", len(got), err)
	}
}

func TestLessonPublisherRoundTripAgainstTheConfigStub(t *testing.T) {
	server, st := newRESTTestServer(t)
	seedStub(t, server, map[string]any{
		"config_files": map[string]string{
			"ws-acceptance/squad.yaml": "leader: lead\nmembers:\n  - role: writer\n    agent: coder\nstages:\n  - column: In Progress\n",
		},
	})
	publisher := &lessonpublish.Publisher{
		Client: lessonpublish.NewWithEndpoint(server.URL, lessonpublish.TokenSourceFunc(func(context.Context) (string, error) {
			return "test-token", nil
		}), server.Client()),
		Now: func() time.Time { return time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC) },
		Dismissed: func(context.Context, string) (bool, error) {
			return false, nil
		},
	}
	input := lessonpublish.Input{
		RejectionID:    "R-0123456789ABCDEF0123456789ABCDEF",
		Workspace:      "ws-acceptance",
		Role:           "writer",
		Trigger:        lesson.TriggerPRChangesRequested,
		AppliesTo:      lesson.AppliesTo{Stages: []string{"In Progress"}, Paths: []string{"internal/**"}},
		Text:           "Prefer the exact stage lesson.",
		ExpiresInDays:  90,
		EvidenceDigest: "sha256:abc",
		Model:          "deepseek-flash",
		KeyAlias:       "lesson-R-1",
		RunID:          "run-1",
		PullRequest:    "https://github.com/agentarchdev/agentarch/pull/12",
		ReviewID:       "77",
		ReviewURL:      "https://github.com/agentarchdev/agentarch/pull/12#pullrequestreview-77",
		Reviewer:       "alice",
		ReviewedAt:     time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC),
		Reason:         "Add the error case.",
	}
	result, err := publisher.Publish(context.Background(), input)
	if err != nil {
		t.Fatalf("Publish() error: %v", err)
	}
	if result.Status != lessonpublish.StatusPublished || result.PRNumber <= 0 {
		t.Fatalf("Publish() = %+v, want a published draft", result)
	}
	again, err := publisher.Publish(context.Background(), input)
	if err != nil {
		t.Fatalf("Publish() replay error: %v", err)
	}
	if again.Status != lessonpublish.StatusAlreadyOpen || again.PRNumber != result.PRNumber {
		t.Fatalf("second Publish() = %+v, want already_open at #%d", again, result.PRNumber)
	}
	snapshot := st.githubSnapshot()
	forbidden, _ := snapshot["forbidden"].([]requestRecord)
	if len(forbidden) != 0 {
		t.Fatalf("publisher made forbidden calls: %+v", forbidden)
	}
	config, _ := snapshot["config_repo"].(map[string]any)
	prs, _ := config["pulls"].([]*configPull)
	if len(prs) != 1 || !prs[0].Draft || prs[0].Head.Ref != result.Branch {
		t.Fatalf("config pulls = %+v, want one draft on %s", prs, result.Branch)
	}
	if !strings.Contains(prs[0].Body, "Add the error case.") ||
		!strings.Contains(prs[0].Body, "https://github.com/agentarchdev/agentarch/pull/12#pullrequestreview-77") {
		t.Fatalf("PR body missing provenance: %s", prs[0].Body)
	}
	retired, err := publisher.Retire(context.Background(), lessonpublish.RetireInput{
		RejectionID: input.RejectionID, PRNumber: result.PRNumber,
	})
	if err != nil || retired.Status != lessonpublish.RetireStatusRetired {
		t.Fatalf("Retire() = (%+v, %v), want retired", retired, err)
	}
	if prs[0].State == "closed" {
		t.Fatalf("pre-retire snapshot mutated after Retire(): %+v", prs[0])
	}
	afterSnapshot := st.githubSnapshot()
	afterConfig, _ := afterSnapshot["config_repo"].(map[string]any)
	afterPRs, _ := afterConfig["pulls"].([]*configPull)
	if len(afterPRs) != 1 || !strings.Contains(afterPRs[0].Body, lessonpublish.WithdrawnMessage) || afterPRs[0].State != "closed" {
		t.Fatalf("retired PR = %+v, want closed with the withdrawn note", afterPRs)
	}
}

func TestConfigStubValidatesWritesAndRecordsForbiddenCalls(t *testing.T) {
	server, st := newRESTTestServer(t)
	seedStub(t, server, map[string]any{
		"config_files": map[string]string{"ws-acceptance/squad.yaml": "leader: lead\n"},
	})
	ctx := context.Background()
	client := lessonpublish.NewWithEndpoint(server.URL, lessonpublish.TokenSourceFunc(func(context.Context) (string, error) {
		return "token", nil
	}), server.Client())
	_, head, err := client.GetDefaultBranchHead(ctx, DefaultConfigRepository)
	if err != nil {
		t.Fatalf("GetDefaultBranchHead() error: %v", err)
	}
	if err := client.CreateBranch(ctx, DefaultConfigRepository, "agentarch/lesson-test", head); err != nil {
		t.Fatalf("CreateBranch() error: %v", err)
	}
	// Invalid YAML is refused and writes nothing.
	err = client.PutFile(ctx, DefaultConfigRepository, "agentarch/lesson-test", "ws-acceptance/lessons/bad.yaml", "bad", []byte("id: [unterminated"), "")
	if err == nil {
		t.Fatal("PutFile(invalid YAML) = nil error, want refusal")
	}
	// Direct writes to the default branch are refused and recorded.
	direct := map[string]any{
		"ref": "refs/heads/main", "sha": head,
	}
	resp := postJSON(t, server.URL+"/_state", direct)
	resp.Body.Close()
	// Send a direct default-branch write through the real client helper.
	req, _ := http.NewRequest(http.MethodPut, server.URL+"/repos/agentarchdev/agentarch-config/contents/ws-acceptance/x.yaml",
		strings.NewReader(`{"message":"x","content":"eA==","branch":"main"}`))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	writeResp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("direct write: %v", err)
	}
	writeResp.Body.Close()
	if writeResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("direct default-branch write HTTP = %d, want 422", writeResp.StatusCode)
	}
	// A non-draft PR create is refused and recorded as forbidden.
	req, _ = http.NewRequest(http.MethodPost, server.URL+"/repos/agentarchdev/agentarch-config/pulls",
		strings.NewReader(`{"title":"t","body":"b","head":"agentarch/lesson-test","base":"main","draft":false}`))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	createResp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("non-draft create: %v", err)
	}
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("non-draft PR create HTTP = %d, want 422", createResp.StatusCode)
	}
	snapshot := st.githubSnapshot()
	forbidden, _ := snapshot["forbidden"].([]requestRecord)
	if len(forbidden) < 2 {
		t.Fatalf("forbidden calls = %+v, want the default-branch write and non-draft create recorded", forbidden)
	}
	config, _ := snapshot["config_repo"].(map[string]any)
	branches, _ := config["branches"].(map[string]any)
	branch, _ := branches["agentarch/lesson-test"].(map[string]any)
	files, _ := branch["files"].(map[string]string)
	if len(files) != 0 {
		t.Fatalf("invalid write stored files: %+v", files)
	}
}

func TestStateSnapshotIsSafeDuringConcurrentMutations(t *testing.T) {
	server, _ := newRESTTestServer(t)
	open := make([]map[string]any, 0, 12)
	for i := 1; i <= 12; i++ {
		open = append(open, map[string]any{
			"number": i, "title": "lesson candidate",
			"body": strings.Repeat("b", 2048), "branch": fmt.Sprintf("agentarch/lesson-%d", i),
		})
	}
	seedStub(t, server, map[string]any{
		"config_files":    map[string]string{"ws-acceptance/squad.yaml": "leader: lead\n"},
		"open_config_prs": open,
	})

	const readers, writers, iterations = 4, 4, 40
	errs := make(chan error, readers+writers)
	var wg sync.WaitGroup
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				resp, err := server.Client().Get(server.URL + "/_state")
				if err != nil {
					errs <- fmt.Errorf("GET /_state: %w", err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("GET /_state HTTP = %d", resp.StatusCode)
					return
				}
			}
		}()
	}
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				payload, _ := json.Marshal(map[string]any{
					"body": strings.Repeat(fmt.Sprint(id), 1024) + fmt.Sprint(i),
				})
				req, err := http.NewRequest(http.MethodPatch,
					server.URL+"/repos/agentarchdev/agentarch-config/pulls/1", bytes.NewReader(payload))
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set("Authorization", "Bearer token")
				req.Header.Set("Content-Type", "application/json")
				resp, err := server.Client().Do(req)
				if err != nil {
					errs <- fmt.Errorf("PATCH pull: %w", err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("PATCH pull HTTP = %d", resp.StatusCode)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestResetClearsGitHubState(t *testing.T) {
	server, st := newRESTTestServer(t)
	seedStub(t, server, map[string]any{
		"config_files": map[string]string{"ws/squad.yaml": "leader: lead\n"},
		"pulls":        []map[string]any{{"number": 1, "state": "open"}},
	})
	reset, err := http.Post(server.URL+"/_reset", "application/json", nil)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	reset.Body.Close()
	snapshot := st.githubSnapshot()
	config, _ := snapshot["config_repo"].(map[string]any)
	files, _ := config["files"].(map[string]string)
	pulls, _ := snapshot["pulls"].(map[string]any)
	if len(files) != 0 || len(pulls) != 0 {
		t.Fatalf("after reset config files=%v pulls=%v, want empty", files, pulls)
	}
}

func TestBoardStubPullListFiltersHeadAndEmitsHeadRepository(t *testing.T) {
	server, _ := newRESTTestServer(t)
	seedStub(t, server, map[string]any{
		"pulls": []map[string]any{
			{
				"number": 12, "state": "open",
				"head": map[string]any{"ref": "agentarch/run-abc", "sha": "head123"},
				"base": map[string]any{"ref": "main", "sha": "base123", "repo": map[string]any{"full_name": "agentarchdev/agentarch"}},
			},
			{
				"number": 13, "state": "closed",
				"head": map[string]any{"ref": "agentarch/run-abc", "sha": "head123"},
				"base": map[string]any{"ref": "main", "sha": "base123", "repo": map[string]any{"full_name": "agentarchdev/agentarch"}},
			},
			{
				"number": 14, "state": "open",
				"head": map[string]any{"ref": "agentarch/run-abc", "sha": "forkhead", "repo": map[string]any{"full_name": "fork/agentarch"}},
				"base": map[string]any{"ref": "main", "sha": "base123", "repo": map[string]any{"full_name": "agentarchdev/agentarch"}},
			},
			{
				"number": 15, "state": "open",
				"head": map[string]any{"ref": "agentarch/run-other", "sha": "other"},
				"base": map[string]any{"ref": "main", "sha": "base123", "repo": map[string]any{"full_name": "agentarchdev/agentarch"}},
			},
		},
	})
	response, err := server.Client().Get(server.URL + "/repos/agentarchdev/agentarch/pulls?state=open&head=agentarchdev:agentarch/run-abc&per_page=100")
	if err != nil {
		t.Fatalf("GET pulls: %v", err)
	}
	defer response.Body.Close()
	var pulls []map[string]any
	if err := json.NewDecoder(response.Body).Decode(&pulls); err != nil {
		t.Fatalf("decode pulls: %v", err)
	}
	if response.StatusCode != http.StatusOK || len(pulls) != 2 {
		t.Fatalf("GET pulls = %d %+v, want open same-branch PRs 12 and 14", response.StatusCode, pulls)
	}
	for _, pull := range pulls {
		number := int(pull["number"].(float64))
		head := pull["head"].(map[string]any)
		repo := head["repo"].(map[string]any)["full_name"]
		switch number {
		case 12:
			if repo != "agentarchdev/agentarch" {
				t.Fatalf("PR 12 head repo = %#v, want base repository default", repo)
			}
		case 14:
			if repo != "fork/agentarch" {
				t.Fatalf("PR 14 head repo = %#v, want the fixture fork", repo)
			}
		default:
			t.Fatalf("unexpected pull %d in filtered list", number)
		}
	}

	client := prread.NewWithEndpoint(server.URL, prread.TokenSourceFunc(func(context.Context, string, string) (string, error) {
		return "stub-token", nil
	}), server.Client())
	pull, found, err := client.PullRequestByHead(context.Background(), "ws", "agentarchdev/agentarch", "agentarch/run-abc", "head123")
	if err != nil || !found {
		t.Fatalf("PullRequestByHead = found %v err %v, want PR 12", found, err)
	}
	if pull.Number != 12 || pull.Head.Repo.FullName != "agentarchdev/agentarch" ||
		pull.Base.Repo.FullName != "agentarchdev/agentarch" {
		t.Fatalf("PullRequestByHead = %+v, want PR 12 with head repo defaulted", pull)
	}
	if _, found, err := client.PullRequestByHead(context.Background(), "ws", "agentarchdev/agentarch", "agentarch/run-abc", "forkhead"); err != nil || found {
		t.Fatalf("PullRequestByHead fork = found %v err %v, want fork ignored", found, err)
	}
}
