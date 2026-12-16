package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v3"
)

// DefaultGitHubRepository is the repository the acceptance pull requests name.
const DefaultGitHubRepository = "agentarchdev/agentarch"

// DefaultConfigRepository is the repository the lesson publisher writes.
const DefaultConfigRepository = "agentarchdev/agentarch-config"

const defaultConfigBranch = "main"

type mintRecord struct {
	InstallationID string            `json:"installation_id"`
	Repositories   []string          `json:"repositories"`
	Permissions    map[string]string `json:"permissions"`
	Token          string            `json:"token,omitempty"`
}

type requestRecord struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Query  string `json:"query,omitempty"`
}

type pullFixture struct {
	Number   int          `json:"number"`
	Title    string       `json:"title,omitempty"`
	Body     string       `json:"body,omitempty"`
	State    string       `json:"state,omitempty"`
	Merged   bool         `json:"merged,omitempty"`
	MergedAt *string      `json:"merged_at,omitempty"`
	HTMLURL  string       `json:"html_url,omitempty"`
	User     actorFixture `json:"user,omitempty"`
	Head     struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	Reviews        []reviewFixture        `json:"reviews,omitempty"`
	ReviewComments []reviewCommentFixture `json:"review_comments,omitempty"`
	IssueComments  []issueCommentFixture  `json:"issue_comments,omitempty"`
	Files          []fileFixture          `json:"files,omitempty"`
}

type actorFixture struct {
	Login string `json:"login"`
	Type  string `json:"type,omitempty"`
	ID    int64  `json:"id,omitempty"`
}

type reviewFixture struct {
	ID          int64        `json:"id"`
	State       string       `json:"state"`
	Body        string       `json:"body,omitempty"`
	HTMLURL     string       `json:"html_url,omitempty"`
	CommitID    string       `json:"commit_id,omitempty"`
	SubmittedAt string       `json:"submitted_at,omitempty"`
	User        actorFixture `json:"user"`
}

type reviewCommentFixture struct {
	ID                  int64        `json:"id"`
	Body                string       `json:"body"`
	HTMLURL             string       `json:"html_url,omitempty"`
	Path                string       `json:"path,omitempty"`
	CommitID            string       `json:"commit_id,omitempty"`
	PullRequestReviewID int64        `json:"pull_request_review_id,omitempty"`
	InReplyToID         int64        `json:"in_reply_to_id,omitempty"`
	CreatedAt           string       `json:"created_at,omitempty"`
	User                actorFixture `json:"user"`
}

type issueCommentFixture struct {
	ID        int64        `json:"id"`
	Body      string       `json:"body"`
	HTMLURL   string       `json:"html_url,omitempty"`
	CreatedAt string       `json:"created_at,omitempty"`
	UpdatedAt string       `json:"updated_at,omitempty"`
	User      actorFixture `json:"user"`
}

type fileFixture struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Changes   int    `json:"changes"`
	Patch     string `json:"patch,omitempty"`
}

type issueFixture struct {
	Number   int                   `json:"number"`
	Comments []issueCommentFixture `json:"comments,omitempty"`
}

type configPull struct {
	Number  int    `json:"number"`
	Title   string `json:"title,omitempty"`
	Body    string `json:"body,omitempty"`
	State   string `json:"state,omitempty"`
	Draft   bool   `json:"draft"`
	Merged  bool   `json:"merged,omitempty"`
	HTMLURL string `json:"html_url,omitempty"`
	Head    struct {
		Ref string `json:"ref"`
		SHA string `json:"sha,omitempty"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type branchState struct {
	Files map[string][]byte
}

// githubState is the deterministic REST surface the real control-plane clients
// call during acceptance: installation token minting, read-only pull request
// metadata for prread, and the configuration repository for lessonpublish.
type githubState struct {
	tokenMints []mintRecord
	requests   []requestRecord
	forbidden  []requestRecord

	pulls  map[int]*pullFixture
	issues map[int]*issueFixture

	defaultBranch string
	refs          map[string]string
	files         map[string][]byte
	branches      map[string]*branchState
	configPRs     []*configPull
	nextToken     int
	nextPRNumber  int
}

func newGitHubState() *githubState {
	return &githubState{
		pulls:         map[int]*pullFixture{},
		issues:        map[int]*issueFixture{},
		defaultBranch: defaultConfigBranch,
		refs:          map[string]string{defaultConfigBranch: strings.Repeat("1", 40)},
		files:         map[string][]byte{},
		branches:      map[string]*branchState{},
		nextPRNumber:  1,
	}
}

func (g *githubState) reset() {
	*g = *newGitHubState()
}

// snapshot returns a deep copy of the GitHub state so callers may encode or
// inspect it after the state lock is released. The live fixtures are mutated
// by concurrent REST handlers (for example closing or editing a config pull),
// so returning live pointers would race with JSON encoding.
func (g *githubState) snapshot() map[string]any {
	pulls := map[string]any{}
	for number, pull := range g.pulls {
		copied := *pull
		if pull.MergedAt != nil {
			mergedAt := *pull.MergedAt
			copied.MergedAt = &mergedAt
		}
		copied.Reviews = append([]reviewFixture(nil), pull.Reviews...)
		copied.ReviewComments = append([]reviewCommentFixture(nil), pull.ReviewComments...)
		copied.IssueComments = append([]issueCommentFixture(nil), pull.IssueComments...)
		copied.Files = append([]fileFixture(nil), pull.Files...)
		pulls[strconv.Itoa(number)] = &copied
	}
	issues := map[string]any{}
	for number, issue := range g.issues {
		copied := *issue
		copied.Comments = append([]issueCommentFixture(nil), issue.Comments...)
		issues[strconv.Itoa(number)] = &copied
	}
	refs := map[string]string{}
	for name, sha := range g.refs {
		refs[name] = sha
	}
	files := map[string]string{}
	for path, content := range g.files {
		files[path] = string(content)
	}
	branches := map[string]any{}
	for name, branch := range g.branches {
		files := map[string]string{}
		for path, content := range branch.Files {
			files[path] = string(content)
		}
		branches[name] = map[string]any{"files": files}
	}
	mints := make([]mintRecord, 0, len(g.tokenMints))
	for _, mint := range g.tokenMints {
		copied := mint
		copied.Repositories = append([]string(nil), mint.Repositories...)
		if mint.Permissions != nil {
			copied.Permissions = make(map[string]string, len(mint.Permissions))
			for permission, value := range mint.Permissions {
				copied.Permissions[permission] = value
			}
		}
		mints = append(mints, copied)
	}
	configPRs := make([]*configPull, 0, len(g.configPRs))
	for _, pull := range g.configPRs {
		copied := *pull
		configPRs = append(configPRs, &copied)
	}
	return map[string]any{
		"token_mints": mints,
		"requests":    append([]requestRecord(nil), g.requests...),
		"forbidden":   append([]requestRecord(nil), g.forbidden...),
		"pulls":       pulls,
		"issues":      issues,
		"config_repo": map[string]any{
			"repository":     DefaultConfigRepository,
			"default_branch": g.defaultBranch,
			"refs":           refs,
			"files":          files,
			"branches":       branches,
			"pulls":          configPRs,
		},
	}
}

func (s *state) githubSnapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.github.snapshot()
}

func (s *state) resetGitHub() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.github.reset()
}

func (g *githubState) recordRequest(r *http.Request) {
	g.requests = append(g.requests, requestRecord{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
	})
}

func (g *githubState) recordForbidden(r *http.Request) {
	g.forbidden = append(g.forbidden, requestRecord{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
	})
}

func writeJSONResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func blobSHA(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// serveGitHub handles the REST endpoints and the seed/reset helpers. It is
// registered ahead of the graphql route by the handler.
func serveGitHub(st *state, w http.ResponseWriter, r *http.Request) {
	st.mu.Lock()
	st.github.recordRequest(r)
	st.mu.Unlock()

	if strings.HasPrefix(r.URL.Path, "/app/installations/") {
		serveInstallationToken(st, w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/repos/") {
		// Unknown paths are not GitHub traffic the clients should send; record
		// them as forbidden writes only when they mutate state.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			st.mu.Lock()
			st.github.recordForbidden(r)
			st.mu.Unlock()
		}
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/repos/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	owner, name := parts[0], parts[1]
	repository := owner + "/" + name
	segments := parts[2:]
	if repository == DefaultConfigRepository {
		serveConfigRepository(st, w, r, segments)
		return
	}
	if repository == DefaultGitHubRepository || strings.EqualFold(repository, DefaultGitHubRepository) {
		servePullRequestReadAPI(st, w, r, segments)
		return
	}
	// Fixture repositories may be seeded for additional tests; treat them with
	// the same read-only PR surface, while disallowing writes.
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		servePullRequestReadAPI(st, w, r, segments)
		return
	}
	st.mu.Lock()
	st.github.recordForbidden(r)
	st.mu.Unlock()
	writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "read-only stub repository"})
}

func serveInstallationToken(st *state, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "method not allowed"})
		return
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		writeJSONResponse(w, http.StatusUnauthorized, map[string]string{"message": "missing bearer jwt"})
		return
	}
	jwt := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if len(strings.Split(jwt, ".")) != 3 {
		writeJSONResponse(w, http.StatusUnauthorized, map[string]string{"message": "invalid jwt"})
		return
	}
	var body struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid token body"})
		return
	}
	if len(body.Repositories) == 0 {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "repositories is required"})
		return
	}
	pathParts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	installationID := ""
	if len(pathParts) >= 4 && pathParts[0] == "app" && pathParts[1] == "installations" {
		installationID = pathParts[2]
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.github.nextToken++
	token := fmt.Sprintf("ghs_stub_%d", st.github.nextToken)
	st.github.tokenMints = append(st.github.tokenMints, mintRecord{
		InstallationID: installationID,
		Repositories:   append([]string(nil), body.Repositories...),
		Permissions:    body.Permissions,
		Token:          token,
	})
	writeJSONResponse(w, http.StatusCreated, map[string]any{
		"token":      token,
		"expires_at": nowRFC3339(),
	})
}

func servePullRequestReadAPI(st *state, w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 0 {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	commentPost := r.Method == http.MethodPost && len(segments) == 3 &&
		segments[0] == "issues" && segments[2] == "comments"
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !commentPost {
		st.mu.Lock()
		st.github.recordForbidden(r)
		st.mu.Unlock()
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "pull request reads are read-only"})
		return
	}
	switch segments[0] {
	case "pulls":
		if len(segments) == 1 {
			servePullList(st, w, r)
			return
		}
		servePullRead(st, w, r, segments[1:])
	case "issues":
		serveIssueComments(st, w, r, segments[1:])
	default:
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
	}
}

func servePullList(st *state, w http.ResponseWriter, r *http.Request) {
	stateFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("state")))
	if stateFilter == "" {
		stateFilter = "open"
	}
	headFilter := strings.TrimSpace(r.URL.Query().Get("head"))
	headBranch := ""
	if headFilter != "" {
		if _, branch, ok := strings.Cut(headFilter, ":"); ok {
			headBranch = branch
		} else {
			headBranch = headFilter
		}
	}
	st.mu.Lock()
	numbers := make([]int, 0, len(st.github.pulls))
	for number := range st.github.pulls {
		numbers = append(numbers, number)
	}
	sort.Ints(numbers)
	items := make([]map[string]any, 0, len(numbers))
	for _, number := range numbers {
		pull := st.github.pulls[number]
		if pull == nil {
			continue
		}
		state := strings.ToLower(strings.TrimSpace(pull.State))
		if state == "" {
			state = "open"
		}
		if stateFilter != "all" && state != stateFilter {
			continue
		}
		if headBranch != "" && pull.Head.Ref != headBranch {
			continue
		}
		items = append(items, pullJSON(pull))
	}
	st.mu.Unlock()
	writePaginatedJSON(w, r, items)
}

func servePullRead(st *state, w http.ResponseWriter, r *http.Request, rest []string) {
	if len(rest) == 0 {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	number, err := strconv.Atoi(rest[0])
	if err != nil || number <= 0 {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	st.mu.Lock()
	pull := st.github.pulls[number]
	if pull == nil {
		st.mu.Unlock()
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	switch {
	case len(rest) == 1:
		out := pullJSON(pull)
		st.mu.Unlock()
		writeJSONResponse(w, http.StatusOK, out)
	case len(rest) == 2 && rest[1] == "reviews":
		items := make([]map[string]any, 0, len(pull.Reviews))
		for _, review := range pull.Reviews {
			items = append(items, map[string]any{
				"id": review.ID, "state": review.State, "body": review.Body,
				"html_url": review.HTMLURL, "commit_id": review.CommitID,
				"submitted_at": review.SubmittedAt, "user": review.User,
			})
		}
		st.mu.Unlock()
		writePaginatedJSON(w, r, items)
	case len(rest) == 2 && rest[1] == "comments":
		items := make([]map[string]any, 0, len(pull.ReviewComments))
		for _, comment := range pull.ReviewComments {
			items = append(items, reviewCommentJSON(comment))
		}
		st.mu.Unlock()
		writePaginatedJSON(w, r, items)
	case len(rest) == 2 && rest[1] == "files":
		items := make([]map[string]any, 0, len(pull.Files))
		for _, file := range pull.Files {
			items = append(items, map[string]any{
				"filename": file.Filename, "status": file.Status,
				"additions": file.Additions, "deletions": file.Deletions,
				"changes": file.Changes, "patch": file.Patch,
			})
		}
		st.mu.Unlock()
		writePaginatedJSON(w, r, items)
	case len(rest) == 4 && rest[1] == "reviews" && rest[3] == "comments":
		reviewID, err := strconv.ParseInt(rest[2], 10, 64)
		if err != nil {
			st.mu.Unlock()
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid review id"})
			return
		}
		items := make([]map[string]any, 0)
		for _, comment := range pull.ReviewComments {
			if comment.PullRequestReviewID == reviewID {
				items = append(items, reviewCommentJSON(comment))
			}
		}
		st.mu.Unlock()
		writePaginatedJSON(w, r, items)
	default:
		st.mu.Unlock()
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
	}
}

func pullJSON(pull *pullFixture) map[string]any {
	state := pull.State
	if state == "" {
		state = "open"
	}
	htmlURL := pull.HTMLURL
	if htmlURL == "" {
		htmlURL = fmt.Sprintf("https://github.com/%s/pull/%d", DefaultGitHubRepository, pull.Number)
	}
	baseRepo := pull.Base.Repo.FullName
	if baseRepo == "" {
		baseRepo = DefaultGitHubRepository
	}
	headRepo := pull.Head.Repo.FullName
	if headRepo == "" {
		headRepo = baseRepo
	}
	return map[string]any{
		"number": pull.Number, "title": pull.Title, "body": pull.Body,
		"state": state, "merged": pull.Merged, "merged_at": pull.MergedAt,
		"html_url": htmlURL, "user": pull.User,
		"head": map[string]any{
			"ref": pull.Head.Ref, "sha": pull.Head.SHA,
			"repo": map[string]any{"full_name": headRepo},
		},
		"base": map[string]any{
			"ref": pull.Base.Ref, "sha": pull.Base.SHA,
			"repo": map[string]any{"full_name": baseRepo},
		},
	}
}

func reviewCommentJSON(comment reviewCommentFixture) map[string]any {
	return map[string]any{
		"id": comment.ID, "body": comment.Body, "html_url": comment.HTMLURL,
		"path": comment.Path, "commit_id": comment.CommitID,
		"pull_request_review_id": comment.PullRequestReviewID,
		"in_reply_to_id":         comment.InReplyToID,
		"created_at":             comment.CreatedAt, "user": comment.User,
	}
}

func issueCommentJSON(comment issueCommentFixture) map[string]any {
	return map[string]any{
		"id": comment.ID, "body": comment.Body, "html_url": comment.HTMLURL,
		"created_at": comment.CreatedAt, "updated_at": comment.UpdatedAt,
		"user": comment.User,
	}
}

func serveIssueComments(st *state, w http.ResponseWriter, r *http.Request, rest []string) {
	if len(rest) != 2 || rest[1] != "comments" {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	number, err := strconv.Atoi(rest[0])
	if err != nil || number <= 0 {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid comment body"})
			return
		}
		if strings.TrimSpace(body.Body) == "" {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "body is required"})
			return
		}
		st.mu.Lock()
		if issue := st.github.issues[number]; issue != nil {
			comment := issueCommentFixture{
				ID: int64(len(issue.Comments) + 1), Body: body.Body,
				CreatedAt: nowRFC3339(), UpdatedAt: nowRFC3339(),
				User: actorFixture{Login: "agentarch-bot", Type: "Bot"},
			}
			issue.Comments = append(issue.Comments, comment)
			st.mu.Unlock()
			writeJSONResponse(w, http.StatusCreated, issueCommentJSON(comment))
			return
		}
		if pull := st.github.pulls[number]; pull != nil {
			comment := issueCommentFixture{
				ID: int64(len(pull.IssueComments) + 1), Body: body.Body,
				HTMLURL:   fmt.Sprintf("https://github.com/%s/pull/%d#issuecomment-%d", DefaultGitHubRepository, number, len(pull.IssueComments)+1),
				CreatedAt: nowRFC3339(), UpdatedAt: nowRFC3339(),
				User: actorFixture{Login: "agentarch-bot", Type: "Bot"},
			}
			pull.IssueComments = append(pull.IssueComments, comment)
			st.mu.Unlock()
			writeJSONResponse(w, http.StatusCreated, issueCommentJSON(comment))
			return
		}
		st.mu.Unlock()
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	st.mu.Lock()
	if issue := st.github.issues[number]; issue != nil {
		items := make([]map[string]any, 0, len(issue.Comments))
		for _, comment := range issue.Comments {
			items = append(items, issueCommentJSON(comment))
		}
		st.mu.Unlock()
		writePaginatedJSON(w, r, items)
		return
	}
	if pull := st.github.pulls[number]; pull != nil {
		items := make([]map[string]any, 0, len(pull.IssueComments))
		for _, comment := range pull.IssueComments {
			items = append(items, issueCommentJSON(comment))
		}
		st.mu.Unlock()
		writePaginatedJSON(w, r, items)
		return
	}
	st.mu.Unlock()
	writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
}

// writePaginatedJSON implements the per_page/page contract both clients use,
// including the same-origin Link header for a next page.
func writePaginatedJSON(w http.ResponseWriter, r *http.Request, items []map[string]any) {
	perPage := 100
	if raw := r.URL.Query().Get("per_page"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 100 {
			perPage = parsed
		}
	}
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			page = parsed
		}
	}
	start := (page - 1) * perPage
	if start >= len(items) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]map[string]any{})
		return
	}
	end := start + perPage
	if end > len(items) {
		end = len(items)
	}
	if end < len(items) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base := scheme + "://" + r.Host + r.URL.Path
		query := url.Values{}
		for key, values := range r.URL.Query() {
			for _, value := range values {
				query.Add(key, value)
			}
		}
		query.Set("per_page", strconv.Itoa(perPage))
		query.Set("page", strconv.Itoa(page+1))
		w.Header().Set("Link", fmt.Sprintf("<%s?%s>; rel=\"next\"", base, query.Encode()))
	}
	writeJSONResponse(w, http.StatusOK, items[start:end])
}

func serveConfigRepository(st *state, w http.ResponseWriter, r *http.Request, segments []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	g := st.github
	switch {
	case len(segments) == 0 && r.Method == http.MethodGet:
		writeJSONResponse(w, http.StatusOK, map[string]any{"default_branch": g.defaultBranch})
	case len(segments) == 0 && r.Method != http.MethodGet:
		g.recordForbidden(r)
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "read-only repository metadata"})
	case len(segments) >= 3 && segments[0] == "git" && segments[1] == "ref" && segments[2] == "heads":
		serveConfigRef(g, w, r, strings.Join(segments[3:], "/"))
	case len(segments) == 2 && segments[0] == "git" && segments[1] == "refs" && r.Method == http.MethodPost:
		serveConfigCreateRef(g, w, r)
	case len(segments) == 2 && segments[0] == "git" && segments[1] == "refs":
		g.recordForbidden(r)
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "unsupported ref operation"})
	case len(segments) >= 2 && segments[0] == "contents":
		serveConfigContents(g, w, r, strings.Join(segments[1:], "/"))
	case len(segments) >= 1 && segments[0] == "pulls":
		serveConfigPulls(g, w, r, segments[1:])
	default:
		if r.Method != http.MethodGet {
			g.recordForbidden(r)
		}
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
	}
}

func serveConfigRef(g *githubState, w http.ResponseWriter, r *http.Request, branch string) {
	if r.Method != http.MethodGet {
		g.recordForbidden(r)
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "read-only refs"})
		return
	}
	sha, ok := g.refs[branch]
	if !ok {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"ref":    "refs/heads/" + branch,
		"object": map[string]any{"sha": sha},
	})
}

func serveConfigCreateRef(g *githubState, w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid ref body"})
		return
	}
	if !strings.HasPrefix(body.Ref, "refs/heads/") || strings.TrimSpace(strings.TrimPrefix(body.Ref, "refs/heads/")) == "" {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "ref must name a branch"})
		return
	}
	branch := strings.TrimPrefix(body.Ref, "refs/heads/")
	if branch == g.defaultBranch || strings.Contains(branch, "..") || strings.HasPrefix(branch, "/") ||
		strings.HasSuffix(branch, "/") || strings.ContainsAny(branch, " \t\r\n\\") {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "invalid branch name"})
		return
	}
	if _, exists := g.refs[branch]; exists {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "reference already exists"})
		return
	}
	if body.SHA == "" || !knownConfigSHA(g, body.SHA) {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "base sha does not exist"})
		return
	}
	g.refs[branch] = body.SHA
	g.branches[branch] = &branchState{Files: map[string][]byte{}}
	writeJSONResponse(w, http.StatusCreated, map[string]any{"ref": body.Ref, "object": map[string]any{"sha": body.SHA}})
}

func knownConfigSHA(g *githubState, sha string) bool {
	for _, candidate := range g.refs {
		if candidate == sha {
			return true
		}
	}
	return false
}

func validateRepoPath(path string) error {
	if path == "" || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") ||
		strings.Contains(path, "//") || strings.Contains(path, "..") || strings.ContainsAny(path, "\x00\\") {
		return fmt.Errorf("invalid repository path %q", path)
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid repository path %q", path)
		}
	}
	return nil
}

func readConfigFile(g *githubState, ref, path string) ([]byte, bool) {
	if ref == "" || ref == g.defaultBranch {
		content, ok := g.files[path]
		return content, ok
	}
	branch, ok := g.branches[ref]
	if !ok {
		return nil, false
	}
	if content, ok := branch.Files[path]; ok {
		return content, true
	}
	content, ok := g.files[path]
	return content, ok
}

func serveConfigContents(g *githubState, w http.ResponseWriter, r *http.Request, rawPath string) {
	path := strings.Trim(strings.TrimSpace(rawPath), "/")
	if err := validateRepoPath(path); err != nil {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
		return
	}
	ref := r.URL.Query().Get("ref")
	switch r.Method {
	case http.MethodGet:
		if ref != "" && ref != g.defaultBranch {
			if _, ok := g.branches[ref]; !ok {
				writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "ref not found"})
				return
			}
		}
		if content, ok := readConfigFile(g, ref, path); ok {
			writeJSONResponse(w, http.StatusOK, map[string]any{
				"name": pathBase(path), "path": path, "type": "file",
				"sha": blobSHA(content), "size": len(content),
				"encoding": "base64", "content": base64.StdEncoding.EncodeToString(content),
			})
			return
		}
		// Directory listing: files directly under path on the selected ref,
		// deduplicated so a branch-only file wins over the base copy.
		prefix := path + "/"
		seen := map[string][]byte{}
		if ref == "" || ref == g.defaultBranch {
			for candidate, content := range g.files {
				if strings.HasPrefix(candidate, prefix) && !strings.Contains(strings.TrimPrefix(candidate, prefix), "/") {
					seen[candidate] = content
				}
			}
		} else if branch, ok := g.branches[ref]; ok {
			for candidate, content := range g.files {
				if strings.HasPrefix(candidate, prefix) && !strings.Contains(strings.TrimPrefix(candidate, prefix), "/") {
					seen[candidate] = content
				}
			}
			for candidate, content := range branch.Files {
				if strings.HasPrefix(candidate, prefix) && !strings.Contains(strings.TrimPrefix(candidate, prefix), "/") {
					seen[candidate] = content
				}
			}
		}
		if len(seen) == 0 {
			writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
			return
		}
		paths := make([]string, 0, len(seen))
		for candidate := range seen {
			paths = append(paths, candidate)
		}
		sort.Strings(paths)
		entries := make([]map[string]any, 0, len(paths))
		for _, candidate := range paths {
			content := seen[candidate]
			entries = append(entries, map[string]any{
				"name": pathBase(candidate), "path": candidate, "type": "file",
				"sha": blobSHA(content), "size": len(content),
			})
		}
		writeJSONResponse(w, http.StatusOK, entries)
	case http.MethodPut:
		var body struct {
			Message string `json:"message"`
			Content string `json:"content"`
			Branch  string `json:"branch"`
			SHA     string `json:"sha"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&body); err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid file body"})
			return
		}
		branchName := strings.TrimSpace(body.Branch)
		if strings.TrimSpace(body.Message) == "" || branchName == "" {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "message and branch are required"})
			return
		}
		if branchName == g.defaultBranch {
			g.recordForbidden(r)
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "direct writes to the default branch are refused"})
			return
		}
		branch, ok := g.branches[branchName]
		if !ok {
			writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "branch not found"})
			return
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body.Content, "\n", ""))
		if err != nil {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "content is not valid base64"})
			return
		}
		if len(decoded) == 0 || len(decoded) > 128*1024 {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "file content is empty or too large"})
			return
		}
		if strings.HasSuffix(strings.ToLower(path), ".yaml") || strings.HasSuffix(strings.ToLower(path), ".yml") {
			var parsed any
			if err := yaml.Unmarshal(decoded, &parsed); err != nil {
				writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "file content is not valid YAML"})
				return
			}
		}
		existing, existsOnBranch := branch.Files[path]
		if !existsOnBranch {
			existing, existsOnBranch = g.files[path]
		}
		providedSHA := strings.TrimSpace(body.SHA)
		if existsOnBranch {
			if providedSHA == "" || providedSHA != blobSHA(existing) {
				writeJSONResponse(w, http.StatusConflict, map[string]string{"message": "sha does not match the current file"})
				return
			}
		} else if providedSHA != "" {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "sha must be empty for a new file"})
			return
		}
		branch.Files[path] = append([]byte(nil), decoded...)
		writeJSONResponse(w, http.StatusCreated, map[string]any{
			"content": map[string]any{"path": path, "sha": blobSHA(decoded)},
		})
	default:
		g.recordForbidden(r)
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "unsupported contents method"})
	}
}

func pathBase(p string) string {
	p = strings.TrimRight(p, "/")
	if index := strings.LastIndex(p, "/"); index >= 0 {
		return p[index+1:]
	}
	return p
}

func serveConfigPulls(g *githubState, w http.ResponseWriter, r *http.Request, rest []string) {
	if len(rest) == 0 {
		switch r.Method {
		case http.MethodGet:
			stateFilter := strings.TrimSpace(r.URL.Query().Get("state"))
			open := make([]map[string]any, 0, len(g.configPRs))
			for _, pr := range g.configPRs {
				state := pr.State
				if state == "" {
					state = "open"
				}
				if stateFilter == "open" && state != "open" {
					continue
				}
				open = append(open, configPullJSON(pr))
			}
			writePaginatedJSON(w, r, open)
		case http.MethodPost:
			serveConfigCreatePull(g, w, r)
		default:
			g.recordForbidden(r)
			writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "unsupported pulls method"})
		}
		return
	}
	number, err := strconv.Atoi(rest[0])
	if err != nil || number <= 0 {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	if len(rest) > 1 {
		// ready/merge/review/pages and other mutation-looking paths are not
		// part of the publisher's vocabulary. Record them so acceptance can
		// prove the publisher never reached for them.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			g.recordForbidden(r)
		}
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	var target *configPull
	for _, pr := range g.configPRs {
		if pr.Number == number {
			target = pr
			break
		}
	}
	if target == nil {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSONResponse(w, http.StatusOK, configPullJSON(target))
	case http.MethodPatch:
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&raw); err != nil || len(raw) == 0 {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid pull patch"})
			return
		}
		for key := range raw {
			if key != "state" && key != "body" {
				g.recordForbidden(r)
				writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "unexpected field " + key})
				return
			}
		}
		if stateRaw, ok := raw["state"]; ok {
			var state string
			if err := json.Unmarshal(stateRaw, &state); err != nil || state != "closed" {
				g.recordForbidden(r)
				writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "only closing a draft is supported"})
				return
			}
			target.State = state
		}
		if bodyRaw, ok := raw["body"]; ok {
			var prBody string
			if err := json.Unmarshal(bodyRaw, &prBody); err != nil {
				writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid body"})
				return
			}
			target.Body = prBody
		}
		writeJSONResponse(w, http.StatusOK, configPullJSON(target))
	default:
		g.recordForbidden(r)
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "unsupported pull method"})
	}
}

func serveConfigCreatePull(g *githubState, w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&raw); err != nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid pull body"})
		return
	}
	allowed := map[string]bool{"title": true, "body": true, "head": true, "base": true, "draft": true}
	for key := range raw {
		if !allowed[key] {
			g.recordForbidden(r)
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "unexpected field " + key})
			return
		}
	}
	var body struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Draft bool   `json:"draft"`
	}
	if err := json.Unmarshal(mustJSON(raw), &body); err != nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid pull body"})
		return
	}
	if !body.Draft {
		g.recordForbidden(r)
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "pull requests must be drafts"})
		return
	}
	if strings.TrimSpace(body.Title) == "" || strings.TrimSpace(body.Body) == "" {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "title and body are required"})
		return
	}
	if body.Head == g.defaultBranch || strings.TrimSpace(body.Head) == "" {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "head must be a non-default branch"})
		return
	}
	if _, ok := g.branches[body.Head]; !ok {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "head branch does not exist"})
		return
	}
	if body.Base != g.defaultBranch {
		writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "base must be the default branch"})
		return
	}
	for _, pr := range g.configPRs {
		state := pr.State
		if state == "" {
			state = "open"
		}
		if state == "open" && pr.Head.Ref == body.Head {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "a pull request already exists for this branch"})
			return
		}
	}
	if g.nextPRNumber < 1 {
		g.nextPRNumber = 1
	}
	for _, pr := range g.configPRs {
		if pr.Number >= g.nextPRNumber {
			g.nextPRNumber = pr.Number + 1
		}
	}
	pr := &configPull{
		Number: g.nextPRNumber, Title: body.Title, Body: body.Body,
		State: "open", Draft: true,
		HTMLURL: fmt.Sprintf("https://github.com/%s/pull/%d", DefaultConfigRepository, g.nextPRNumber),
	}
	pr.Head.Ref = body.Head
	pr.Head.SHA = g.refs[body.Head]
	pr.Base.Ref = body.Base
	g.nextPRNumber++
	g.configPRs = append(g.configPRs, pr)
	writeJSONResponse(w, http.StatusCreated, configPullJSON(pr))
}

func mustJSON(raw map[string]json.RawMessage) []byte {
	encoded, _ := json.Marshal(raw)
	return encoded
}

func configPullJSON(pr *configPull) map[string]any {
	state := pr.State
	if state == "" {
		state = "open"
	}
	htmlURL := pr.HTMLURL
	if htmlURL == "" {
		htmlURL = fmt.Sprintf("https://github.com/%s/pull/%d", DefaultConfigRepository, pr.Number)
	}
	return map[string]any{
		"number": pr.Number, "title": pr.Title, "body": pr.Body,
		"state": state, "draft": pr.Draft, "merged": pr.Merged,
		"merged_at": nil, "html_url": htmlURL,
		"head": map[string]any{"ref": pr.Head.Ref, "sha": pr.Head.SHA},
		"base": map[string]any{"ref": pr.Base.Ref},
	}
}

type seedRequest struct {
	Pulls         []pullFixture     `json:"pulls,omitempty"`
	Issues        []issueFixture    `json:"issues,omitempty"`
	ConfigFiles   map[string]string `json:"config_files,omitempty"`
	OpenConfigPRs []struct {
		Number int    `json:"number"`
		Title  string `json:"title,omitempty"`
		Body   string `json:"body,omitempty"`
		Branch string `json:"branch"`
		Base   string `json:"base,omitempty"`
	} `json:"open_config_prs,omitempty"`
}

// serveSeed installs deterministic fixtures in one call. Acceptance uses it
// instead of reaching into process memory, so the stub stays a black box.
func serveSeed(st *state, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]string{"message": "method not allowed"})
		return
	}
	var seed seedRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	if err := decoder.Decode(&seed); err != nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"message": "invalid seed"})
		return
	}
	// Validate config files before mutating state so a bad seed is atomic.
	for path, content := range seed.ConfigFiles {
		if err := validateRepoPath(path); err != nil {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
			return
		}
		if strings.HasSuffix(strings.ToLower(path), ".yaml") || strings.HasSuffix(strings.ToLower(path), ".yml") {
			var parsed any
			if err := yaml.Unmarshal([]byte(content), &parsed); err != nil {
				writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "invalid YAML in " + path})
				return
			}
		}
	}
	// Validate every fixture before mutating state so a bad seed is atomic.
	seenPulls := map[int]bool{}
	for _, pull := range seed.Pulls {
		if pull.Number <= 0 || seenPulls[pull.Number] {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "pull fixtures need unique positive numbers"})
			return
		}
		seenPulls[pull.Number] = true
	}
	seenIssues := map[int]bool{}
	for _, issue := range seed.Issues {
		if issue.Number <= 0 || seenIssues[issue.Number] {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "issue fixtures need unique positive numbers"})
			return
		}
		seenIssues[issue.Number] = true
	}
	seenConfigPRs := map[int]bool{}
	seenConfigBranches := map[string]bool{}
	for _, seeded := range seed.OpenConfigPRs {
		if seeded.Number <= 0 || seenConfigPRs[seeded.Number] {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "open config pull fixtures need unique positive numbers"})
			return
		}
		seenConfigPRs[seeded.Number] = true
		if seeded.Branch == "" || seeded.Branch == defaultConfigBranch || seeded.Branch != strings.TrimSpace(seeded.Branch) || strings.ContainsAny(seeded.Branch, " \t\r\n\\") || strings.Contains(seeded.Branch, "..") {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "open config pull fixtures need a non-default branch"})
			return
		}
		if seenConfigBranches[seeded.Branch] {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "open config pull fixtures need unique branches"})
			return
		}
		seenConfigBranches[seeded.Branch] = true
		if seeded.Base != "" && seeded.Base != defaultConfigBranch {
			writeJSONResponse(w, http.StatusUnprocessableEntity, map[string]string{"message": "open config pull fixtures must target the default branch"})
			return
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	g := st.github
	g.pulls = map[int]*pullFixture{}
	g.issues = map[int]*issueFixture{}
	for index := range seed.Pulls {
		pull := seed.Pulls[index]
		copied := pull
		g.pulls[copied.Number] = &copied
	}
	for index := range seed.Issues {
		issue := seed.Issues[index]
		copied := issue
		g.issues[copied.Number] = &copied
	}
	g.files = map[string][]byte{}
	for path, content := range seed.ConfigFiles {
		g.files[path] = []byte(content)
	}
	g.refs = map[string]string{g.defaultBranch: strings.Repeat("1", 40)}
	g.branches = map[string]*branchState{}
	g.configPRs = nil
	g.nextPRNumber = 1
	for index := range seed.OpenConfigPRs {
		seeded := seed.OpenConfigPRs[index]
		headSHA := strings.Repeat("2", 40)
		g.refs[seeded.Branch] = headSHA
		g.branches[seeded.Branch] = &branchState{Files: map[string][]byte{}}
		base := seeded.Base
		if base == "" {
			base = g.defaultBranch
		}
		pr := &configPull{
			Number: seeded.Number, Title: seeded.Title, Body: seeded.Body,
			State: "open", Draft: true,
			HTMLURL: fmt.Sprintf("https://github.com/%s/pull/%d", DefaultConfigRepository, seeded.Number),
		}
		if pr.Title == "" {
			pr.Title = "Seeded lesson candidate"
		}
		pr.Head.Ref = seeded.Branch
		pr.Head.SHA = headSHA
		pr.Base.Ref = base
		g.configPRs = append(g.configPRs, pr)
		if seeded.Number >= g.nextPRNumber {
			g.nextPRNumber = seeded.Number + 1
		}
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"pulls": len(g.pulls), "issues": len(g.issues),
		"config_files": len(g.files), "config_pulls": len(g.configPRs),
	})
}
