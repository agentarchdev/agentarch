package lessonpublish

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	yaml "go.yaml.in/yaml/v3"

	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/lessonapp"
)

const (
	testRepo       = lessonapp.ConfigRepository
	testWorkspace  = "agentarch"
	testBaseBranch = "main"
	testBaseSHA    = "1111111111111111111111111111111111111111"
)

var testNow = time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)

type recordedRequest struct {
	Method string
	Path   string
	Query  string
	Body   []byte
}

type fakePR struct {
	Number  int
	HTMLURL string
	Title   string
	Body    string
	State   string
	Draft   bool
	Merged  bool
	HeadRef string
	BaseRef string
}

type fakeGitHub struct {
	mu           sync.Mutex
	server       *httptest.Server
	files        map[string][]byte
	fileSHAs     map[string]string
	openPRs      []fakePR
	nextPR       int
	requests     []recordedRequest
	tokenCalls   int
	defaultError int
	onRequest    func(method, path string)
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{
		files:    make(map[string][]byte),
		fileSHAs: make(map[string]string),
		nextPR:   1,
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeGitHub) putBaseFile(path string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = append([]byte(nil), content...)
	f.fileSHAs[path] = fmt.Sprintf("sha-%d", len(f.files))
}

func (f *fakeGitHub) addOpenPR(pr fakePR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pr.State == "" {
		pr.State = "open"
	}
	if pr.HTMLURL == "" {
		pr.HTMLURL = fmt.Sprintf("https://github.com/%s/pull/%d", testRepo, pr.Number)
	}
	f.openPRs = append(f.openPRs, pr)
	if pr.Number >= f.nextPR {
		f.nextPR = pr.Number + 1
	}
}

func (f *fakeGitHub) publisher() *Publisher {
	return &Publisher{
		Client: NewWithEndpoint(f.server.URL, TokenSourceFunc(func(context.Context) (string, error) {
			f.mu.Lock()
			f.tokenCalls++
			f.mu.Unlock()
			return "test-token", nil
		}), f.server.Client()),
		Now: func() time.Time { return testNow },
		Dismissed: func(context.Context, string) (bool, error) {
			return false, nil
		},
	}
}

func (f *fakeGitHub) prsSnapshot() []fakePR {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePR(nil), f.openPRs...)
}

func (f *fakeGitHub) snapshotRequests() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func (f *fakeGitHub) writes() []recordedRequest {
	var out []recordedRequest
	for _, request := range f.snapshotRequests() {
		if request.Method != http.MethodGet {
			out = append(out, request)
		}
	}
	return out
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body []byte
	if r.Body != nil {
		buf := make([]byte, 0)
		tmp := make([]byte, 4096)
		for {
			n, err := r.Body.Read(tmp)
			if n > 0 {
				buf = append(buf, tmp[:n]...)
			}
			if err != nil {
				break
			}
		}
		body = buf
	}
	f.requests = append(f.requests, recordedRequest{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: body,
	})
	if f.onRequest != nil {
		f.onRequest(r.Method, r.URL.Path)
	}
	prefix := "/repos/" + testRepo
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case rest == "" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"default_branch": testBaseBranch})
	case rest == "/git/ref/heads/"+testBaseBranch && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"object": map[string]any{"sha": testBaseSHA}})
	case rest == "/pulls" && r.Method == http.MethodGet:
		prs := make([]map[string]any, 0, len(f.openPRs))
		for _, pr := range f.openPRs {
			if !strings.EqualFold(pr.State, "open") {
				continue
			}
			prs = append(prs, prJSON(pr))
		}
		writeJSON(w, http.StatusOK, prs)
	case rest == "/pulls" && r.Method == http.MethodPost:
		f.createPR(w, body)
	case strings.HasPrefix(rest, "/pulls/") && r.Method == http.MethodPatch:
		f.patchPR(w, strings.TrimPrefix(rest, "/pulls/"), body)
	case rest == "/git/refs" && r.Method == http.MethodPost:
		var request struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		}
		if err := json.Unmarshal(body, &request); err != nil || !strings.HasPrefix(request.Ref, "refs/heads/") ||
			request.SHA != testBaseSHA {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "bad ref"})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"ref": request.Ref})
	case strings.HasPrefix(rest, "/contents/"):
		f.serveContents(w, r, strings.TrimPrefix(rest, "/contents/"), body)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
	}
}

func (f *fakeGitHub) serveContents(w http.ResponseWriter, r *http.Request, rawPath string, body []byte) {
	decodedPath, err := url.PathUnescape(rawPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	switch r.Method {
	case http.MethodGet:
		ref := r.URL.Query().Get("ref")
		if ref == "" || ref == testBaseBranch {
			if content, ok := f.files[decodedPath]; ok {
				writeJSON(w, http.StatusOK, map[string]any{
					"name": pathBase(decodedPath), "path": decodedPath, "type": "file",
					"sha": f.fileSHAs[decodedPath], "size": len(content),
					"encoding": "base64", "content": base64.StdEncoding.EncodeToString(content),
				})
				return
			}
			prefix := strings.TrimSuffix(decodedPath, "/") + "/"
			var entries []map[string]any
			for path, content := range f.files {
				if strings.HasPrefix(path, prefix) && !strings.Contains(strings.TrimPrefix(path, prefix), "/") {
					entries = append(entries, map[string]any{
						"name": pathBase(path), "path": path, "type": "file",
						"sha": f.fileSHAs[path], "size": len(content),
					})
				}
			}
			if len(entries) == 0 {
				writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
				return
			}
			writeJSON(w, http.StatusOK, entries)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
	case http.MethodPut:
		var request struct {
			Message string `json:"message"`
			Content string `json:"content"`
			Branch  string `json:"branch"`
			SHA     string `json:"sha"`
		}
		if err := json.Unmarshal(body, &request); err != nil || request.Branch == "" ||
			request.Branch == testBaseBranch {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "bad file request"})
			return
		}
		if _, err := base64.StdEncoding.DecodeString(request.Content); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "bad base64"})
			return
		}
		// Base files remain untouched; the test inspects the request instead.
		writeJSON(w, http.StatusCreated, map[string]any{
			"content": map[string]any{"path": decodedPath, "sha": "new-sha"},
		})
	default:
		writeJSON(w, http.StatusNotFound, nil)
	}
}

func (f *fakeGitHub) createPR(w http.ResponseWriter, body []byte) {
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	if request["draft"] != true {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "must be draft"})
		return
	}
	if _, hasLabels := request["labels"]; hasLabels {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "no label permission"})
		return
	}
	head, _ := request["head"].(string)
	base, _ := request["base"].(string)
	title, _ := request["title"].(string)
	prBody, _ := request["body"].(string)
	pr := fakePR{
		Number: f.nextPR, Title: title, Body: prBody, State: "open", Draft: true,
		HeadRef: head, BaseRef: base,
		HTMLURL: fmt.Sprintf("https://github.com/%s/pull/%d", testRepo, f.nextPR),
	}
	f.nextPR++
	f.openPRs = append(f.openPRs, pr)
	writeJSON(w, http.StatusCreated, prJSON(pr))
}

func (f *fakeGitHub) patchPR(w http.ResponseWriter, number string, body []byte) {
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	if len(request) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, nil)
		return
	}
	for key := range request {
		if key != "state" && key != "body" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "unexpected field " + key})
			return
		}
	}
	if request["state"] != nil && request["state"] != "closed" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "only close allowed"})
		return
	}
	for i := range f.openPRs {
		if fmt.Sprintf("%d", f.openPRs[i].Number) != number {
			continue
		}
		if state, ok := request["state"].(string); ok {
			f.openPRs[i].State = state
		}
		if newBody, ok := request["body"].(string); ok {
			f.openPRs[i].Body = newBody
		}
		writeJSON(w, http.StatusOK, prJSON(f.openPRs[i]))
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
}

func prJSON(pr fakePR) map[string]any {
	out := map[string]any{
		"number": pr.Number, "html_url": pr.HTMLURL, "title": pr.Title,
		"body": pr.Body, "state": pr.State, "draft": pr.Draft, "merged": pr.Merged,
	}
	out["head"] = map[string]any{"ref": pr.HeadRef}
	out["base"] = map[string]any{"ref": pr.BaseRef}
	return out
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if value != nil {
		_ = json.NewEncoder(w).Encode(value)
	}
}

func testInput() Input {
	rejectionID := "R-0123456789ABCDEF0123456789ABCDEF"
	return Input{
		RejectionID:    rejectionID,
		Workspace:      testWorkspace,
		Role:           "writer",
		Trigger:        lesson.TriggerPRChangesRequested,
		AppliesTo:      lesson.AppliesTo{Stages: []string{"development"}, Paths: []string{"internal/**"}},
		Text:           "Add an unknown key case when extending strict YAML decoding for lesson files.",
		ExpiresInDays:  90,
		EvidenceDigest: "sha256:evidence-digest",
		Model:          "deepseek-flash",
		KeyAlias:       "lesson-" + rejectionID,
		RunID:          "run-123",
		ClaimID:        "claim-1",
		CardURL:        "https://github.com/agentarchdev/agentarch/issues/1",
		PullRequest:    "https://github.com/agentarchdev/agentarch/pull/123",
		ReviewID:       "456",
		ReviewURL:      "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456",
		DeliveryID:     "delivery-1",
		Reviewer:       "alice",
		ReviewedAt:     testNow.Add(-time.Hour),
		Reason:         "The loader test only covers the happy path; add the unknown-key case.",
		Now:            testNow,
	}
}

func lessonYAML(t *testing.T, item lesson.Lesson) []byte {
	t.Helper()
	raw, err := marshalLessonForTest(item)
	if err != nil {
		t.Fatalf("marshal existing lesson: %v", err)
	}
	return raw
}

func marshalLessonForTest(item lesson.Lesson) ([]byte, error) {
	return yaml.Marshal(&item)
}

func seedSquad(t *testing.T, f *fakeGitHub) {
	t.Helper()
	f.putBaseFile(testWorkspace+"/squad.yaml", []byte(`leader: coder
members:
  - role: writer
    agent: coder
  - role: reviewer
    agent: reviewer
stages:
  - column: development
  - column: review
`))
}

func testExistingLesson(id, role, trigger, text string, stages []string, expires time.Time) lesson.Lesson {
	return lesson.Lesson{
		ID:        id,
		Workspace: testWorkspace,
		Role:      role,
		Trigger:   trigger,
		AppliesTo: lesson.AppliesTo{Stages: stages, Paths: []string{"internal/**"}},
		Sources: []lesson.Source{{
			RunID: "old-run", ReviewID: "111",
			ReviewURL:  "https://github.com/agentarchdev/agentarch/pull/100#pullrequestreview-111",
			ReviewedBy: "bob", ReviewedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		}},
		Text:      text,
		CreatedAt: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC),
		ExpiresAt: expires,
		Author:    lesson.AuthorLessonTurn,
	}
}
