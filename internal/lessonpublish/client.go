// Package lessonpublish publishes one validated lesson candidate to the
// configuration repository as a draft pull request, and closes that draft if
// the review is dismissed.
//
// The package has no merge, ready, approve or delete path. Its token is scoped
// to agentarch-config with contents, pull_requests and metadata only.
package lessonpublish

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

const (
	// DefaultBaseURL is GitHub's REST API base.
	DefaultBaseURL = "https://api.github.com"
	// DefaultTimeout bounds one request.
	DefaultTimeout = 15 * time.Second
	// DefaultMaxResponseBytes bounds one response body.
	DefaultMaxResponseBytes int64 = 2 << 20
	// DefaultMaxTotalResponseBytes bounds all pages of one list operation.
	DefaultMaxTotalResponseBytes int64 = 8 << 20
	// DefaultMaxPages bounds pagination for one list operation.
	DefaultMaxPages = 5
	// DefaultPerPage is the page size requested from GitHub.
	DefaultPerPage = 100
	// DefaultMaxItems bounds the number of list entries one operation returns.
	DefaultMaxItems = 1000
	// apiVersion matches the GitHub REST version the token source pins.
	apiVersion = "2026-03-10"
)

// TokenSource mints the configuration-repository token. lessonapp.TokenSource
// is the production implementation; it takes no repository argument, so the
// client cannot ask for a token outside the configuration repository.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// TokenSourceFunc adapts a function to TokenSource.
type TokenSourceFunc func(ctx context.Context) (string, error)

// Token implements TokenSource.
func (f TokenSourceFunc) Token(ctx context.Context) (string, error) {
	if f == nil {
		return "", errors.New("lessonpublish: token source is not configured")
	}
	return f(ctx)
}

// ErrNotFound reports a 404 from GitHub.
var ErrNotFound = errors.New("lessonpublish: not found")

// ErrRedirect reports that GitHub answered with a redirect. The token is
// scoped to one origin, so the client refuses to forward it.
var ErrRedirect = errors.New("lessonpublish: redirect refused")

// APIError reports a non-2xx GitHub response. It carries the method, path and
// status only, never the request body, Authorization header or a response body
// that could echo a credential.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("lessonpublish: %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
}

// Unwrap maps 404 to ErrNotFound so callers can distinguish a missing lesson
// directory or file from a transport or permission failure.
func (e *APIError) Unwrap() error {
	if e.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	return nil
}

// Client is a bounded GitHub REST client for the configuration repository.
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
	Tokens     TokenSource
	// Timeout bounds one request when no shorter caller deadline applies.
	Timeout time.Duration
	// MaxResponseBytes bounds one response body.
	MaxResponseBytes int64
	// MaxTotalResponseBytes bounds all pages of one list operation.
	MaxTotalResponseBytes int64
	MaxPages              int
	PerPage               int
	MaxItems              int
}

// New returns a client for GitHub's public API base.
func New(tokens TokenSource) *Client {
	return &Client{Tokens: tokens}
}

// NewWithEndpoint returns a client for a GitHub Enterprise or stub endpoint.
func NewWithEndpoint(endpoint string, tokens TokenSource, httpClient *http.Client) *Client {
	return &Client{BaseURL: endpoint, Tokens: tokens, HTTPClient: httpClient}
}

func (c *Client) baseURL() string {
	if c == nil {
		return DefaultBaseURL
	}
	base := strings.TrimSpace(c.BaseURL)
	if base == "" {
		return DefaultBaseURL
	}
	return strings.TrimRight(base, "/")
}

func (c *Client) timeout() time.Duration {
	if c != nil && c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *Client) maxResponseBytes() int64 {
	if c != nil && c.MaxResponseBytes > 0 {
		return c.MaxResponseBytes
	}
	return DefaultMaxResponseBytes
}

func (c *Client) maxTotalBytes() int64 {
	if c != nil && c.MaxTotalResponseBytes > 0 {
		return c.MaxTotalResponseBytes
	}
	return DefaultMaxTotalResponseBytes
}

func (c *Client) maxPages() int {
	if c != nil && c.MaxPages > 0 {
		return c.MaxPages
	}
	return DefaultMaxPages
}

func (c *Client) perPage() int {
	if c != nil && c.PerPage > 0 {
		if c.PerPage > 100 {
			return 100
		}
		return c.PerPage
	}
	return DefaultPerPage
}

func (c *Client) maxItems() int {
	if c != nil && c.MaxItems > 0 {
		return c.MaxItems
	}
	return DefaultMaxItems
}

func (c *Client) httpClient() *http.Client {
	var base *http.Client
	if c != nil && c.HTTPClient != nil {
		base = c.HTTPClient
	} else {
		base = &http.Client{Timeout: c.timeout()}
	}
	clone := *base
	clone.CheckRedirect = func(_ *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("%w: too many redirects", ErrRedirect)
		}
		return ErrRedirect
	}
	return &clone
}

func (c *Client) token(ctx context.Context) (string, error) {
	if c == nil || c.Tokens == nil {
		return "", errors.New("lessonpublish: token source is not configured")
	}
	token, err := c.Tokens.Token(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(token) == "" {
		return "", errors.New("lessonpublish: token source returned an empty token")
	}
	return token, nil
}

// splitRepository separates owner/name and rejects malformed or unsafe values.
func splitRepository(repository string) (owner, name string, ok bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	owner, name = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if owner == "" || name == "" || strings.ContainsAny(owner+name, "?# \t\r\n") {
		return "", "", false
	}
	for _, part := range []string{owner, name} {
		if part == "." || part == ".." || strings.Contains(part, "/") || strings.Contains(part, `\`) {
			return "", "", false
		}
	}
	return owner, name, true
}

func repoPath(repository string) (string, error) {
	owner, name, ok := splitRepository(repository)
	if !ok {
		return "", fmt.Errorf("lessonpublish: repository %q is not owner/name", repository)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

func escapePath(value string) string {
	parts := strings.Split(value, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func (c *Client) do(
	ctx context.Context, method, repository, endpointPath string, body []byte,
) ([]byte, http.Header, error) {
	token, err := c.token(ctx)
	if err != nil {
		return nil, nil, err
	}
	base, err := repoPath(repository)
	if err != nil {
		return nil, nil, err
	}
	requestURL := c.baseURL() + base + endpointPath
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, requestURL, reader)
	if err != nil {
		return nil, nil, fmt.Errorf("lessonpublish: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("lessonpublish: %s %s: %w", method, requestPath(requestURL), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, nil, &APIError{
			Method: method, Path: requestPath(requestURL), StatusCode: resp.StatusCode,
		}
	}
	limit := c.maxResponseBytes()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("lessonpublish: read response from %s: %w", requestPath(requestURL), err)
	}
	if int64(len(raw)) > limit {
		return nil, nil, fmt.Errorf("lessonpublish: response from %s exceeds %d bytes", requestPath(requestURL), limit)
	}
	return raw, resp.Header, nil
}

func requestPath(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "invalid-url"
	}
	return parsed.Path
}

func refQuery(ref string) string {
	if strings.TrimSpace(ref) == "" {
		return ""
	}
	return "?ref=" + url.QueryEscape(ref)
}

// RemoteFile is one file in the configuration repository.
type RemoteFile struct {
	Name    string
	Path    string
	SHA     string
	Size    int
	Content []byte
}

type contentsEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Type     string `json:"type"`
	SHA      string `json:"sha"`
	Size     int    `json:"size"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
}

// GetDefaultBranchHead reads the repository's default branch and its head SHA.
func (c *Client) GetDefaultBranchHead(ctx context.Context, repository string) (string, string, error) {
	raw, _, err := c.do(ctx, http.MethodGet, repository, "", nil)
	if err != nil {
		return "", "", err
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(raw, &repo); err != nil {
		return "", "", fmt.Errorf("lessonpublish: decode repository: %w", err)
	}
	branch := strings.TrimSpace(repo.DefaultBranch)
	if branch == "" {
		return "", "", errors.New("lessonpublish: repository has no default branch")
	}
	raw, _, err = c.do(ctx, http.MethodGet, repository,
		"/git/ref/heads/"+escapePath(branch), nil)
	if err != nil {
		return "", "", err
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(raw, &ref); err != nil {
		return "", "", fmt.Errorf("lessonpublish: decode branch head: %w", err)
	}
	sha := strings.TrimSpace(ref.Object.SHA)
	if sha == "" {
		return "", "", fmt.Errorf("lessonpublish: branch %q has no head sha", branch)
	}
	return branch, sha, nil
}

// ListLessonFiles lists the YAML files under <workspace>/lessons on ref. A
// missing lessons directory is an empty list, not an error.
func (c *Client) ListLessonFiles(
	ctx context.Context, repository, ref, workspace string,
) ([]RemoteFile, error) {
	if workspace != lesson.SharedWorkspace {
		if err := ValidateWorkspace(workspace); err != nil {
			return nil, err
		}
	}
	dir := lessonDir(workspace)
	endpoint := "/contents/" + escapePath(dir) + refQuery(ref)
	raw, _, err := c.do(ctx, http.MethodGet, repository, endpoint, nil)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var entries []contentsEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("lessonpublish: decode lesson directory: %w", err)
	}
	if len(entries) > c.maxItems() {
		return nil, fmt.Errorf("lessonpublish: lesson directory has more than %d entries", c.maxItems())
	}
	files := make([]RemoteFile, 0, len(entries))
	for _, entry := range entries {
		if entry.Type != "" && entry.Type != "file" {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(entry.Name), ".yaml") {
			continue
		}
		filePath := strings.TrimSpace(entry.Path)
		if filePath == "" {
			filePath = dir + "/" + entry.Name
		}
		files = append(files, RemoteFile{
			Name: entry.Name, Path: filePath, SHA: entry.SHA, Size: entry.Size,
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// ReadFile reads one file from the configuration repository at ref.
func (c *Client) ReadFile(ctx context.Context, repository, ref, filePath string) (RemoteFile, error) {
	if err := ValidateRepoPath(filePath); err != nil {
		return RemoteFile{}, err
	}
	endpoint := "/contents/" + escapePath(filePath) + refQuery(ref)
	raw, _, err := c.do(ctx, http.MethodGet, repository, endpoint, nil)
	if err != nil {
		return RemoteFile{}, err
	}
	var entry contentsEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return RemoteFile{}, fmt.Errorf("lessonpublish: decode %s: %w", filePath, err)
	}
	if entry.Type != "" && entry.Type != "file" {
		return RemoteFile{}, fmt.Errorf("lessonpublish: %s is not a file", filePath)
	}
	if !strings.EqualFold(entry.Encoding, "base64") {
		return RemoteFile{}, fmt.Errorf("lessonpublish: %s is not base64 encoded", filePath)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(entry.Content, "\n", ""))
	if err != nil {
		return RemoteFile{}, fmt.Errorf("lessonpublish: decode %s content: %w", filePath, err)
	}
	pathValue := strings.TrimSpace(entry.Path)
	if pathValue == "" {
		pathValue = filePath
	}
	return RemoteFile{
		Name: entry.Name, Path: pathValue, SHA: entry.SHA, Size: len(decoded), Content: decoded,
	}, nil
}

// CreateBranch creates refs/heads/<branch> at sha.
func (c *Client) CreateBranch(ctx context.Context, repository, branch, sha string) error {
	if err := ValidateBranch(branch); err != nil {
		return err
	}
	if strings.TrimSpace(sha) == "" {
		return errors.New("lessonpublish: branch base sha is required")
	}
	body, err := json.Marshal(struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}{Ref: "refs/heads/" + branch, SHA: sha})
	if err != nil {
		return fmt.Errorf("lessonpublish: encode branch: %w", err)
	}
	_, _, err = c.do(ctx, http.MethodPost, repository, "/git/refs", body)
	return err
}

// PutFile creates or updates one file on branch. sha is empty for a new file
// and the existing blob sha for the single reaffirmation edit.
func (c *Client) PutFile(
	ctx context.Context, repository, branch, filePath, message string, content []byte, sha string,
) error {
	if err := ValidateRepoPath(filePath); err != nil {
		return err
	}
	if err := ValidateBranch(branch); err != nil {
		return err
	}
	if strings.TrimSpace(message) == "" {
		message = "lesson: publish candidate"
	}
	payload := struct {
		Message string `json:"message"`
		Content string `json:"content"`
		Branch  string `json:"branch"`
		SHA     string `json:"sha,omitempty"`
	}{
		Message: message,
		Content: base64.StdEncoding.EncodeToString(content),
		Branch:  branch,
		SHA:     strings.TrimSpace(sha),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("lessonpublish: encode file: %w", err)
	}
	_, _, err = c.do(ctx, http.MethodPut, repository, "/contents/"+escapePath(filePath), body)
	return err
}

// PullRequest is the pull-request metadata the publisher and retirement need.
type PullRequest struct {
	Number   int     `json:"number"`
	HTMLURL  string  `json:"html_url"`
	Body     string  `json:"body"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	Merged   bool    `json:"merged"`
	MergedAt *string `json:"merged_at"`
	Head     struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// ListOpenPRs lists open pull requests, bounded by pages, items and bytes.
func (c *Client) ListOpenPRs(ctx context.Context, repository string) ([]PullRequest, error) {
	base, err := repoPath(repository)
	if err != nil {
		return nil, err
	}
	// base includes /repos/<owner>/<name>; do() prepends it, so build a
	// relative endpoint for the first page and resolve next links against the
	// absolute URL.
	initial := c.baseURL() + base + "/pulls?state=open&per_page=" +
		strconv.Itoa(c.perPage()) + "&page=1"
	current := initial
	var (
		prs        []PullRequest
		totalBytes int64
		baseURL, _ = url.Parse(c.baseURL())
	)
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	for page := 1; page <= c.maxPages(); page++ {
		raw, header, err := c.doURL(ctx, http.MethodGet, token, current, nil)
		if err != nil {
			return nil, err
		}
		totalBytes += int64(len(raw))
		if totalBytes > c.maxTotalBytes() {
			return nil, fmt.Errorf("lessonpublish: response pages exceed %d bytes", c.maxTotalBytes())
		}
		var batch []PullRequest
		if err := json.Unmarshal(raw, &batch); err != nil {
			return nil, fmt.Errorf("lessonpublish: decode open pull requests: %w", err)
		}
		prs = append(prs, batch...)
		if len(prs) > c.maxItems() {
			return nil, fmt.Errorf("lessonpublish: response has more than %d items", c.maxItems())
		}
		next := nextLink(header.Get("Link"), current)
		if next == "" {
			return prs, nil
		}
		if err := sameOrigin(baseURL, next); err != nil {
			return nil, err
		}
		current = next
	}
	return nil, fmt.Errorf("lessonpublish: pagination exceeded %d pages", c.maxPages())
}

// doURL is the absolute-URL form used for paginated list requests.
func (c *Client) doURL(
	ctx context.Context, method, token, requestURL string, body []byte,
) ([]byte, http.Header, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, requestURL, reader)
	if err != nil {
		return nil, nil, fmt.Errorf("lessonpublish: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("lessonpublish: %s %s: %w", method, requestPath(requestURL), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, nil, &APIError{
			Method: method, Path: requestPath(requestURL), StatusCode: resp.StatusCode,
		}
	}
	limit := c.maxResponseBytes()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("lessonpublish: read response from %s: %w", requestPath(requestURL), err)
	}
	if int64(len(raw)) > limit {
		return nil, nil, fmt.Errorf("lessonpublish: response from %s exceeds %d bytes", requestPath(requestURL), limit)
	}
	return raw, resp.Header, nil
}

func nextLink(header, current string) string {
	if strings.TrimSpace(header) == "" {
		return ""
	}
	for _, part := range strings.Split(header, ",") {
		section := strings.TrimSpace(part)
		if !strings.Contains(section, `rel="next"`) && !strings.Contains(section, "rel=next") &&
			!strings.Contains(section, `rel='next'`) {
			continue
		}
		start := strings.IndexByte(section, '<')
		end := strings.IndexByte(section, '>')
		if start < 0 || end <= start+1 {
			continue
		}
		link := strings.TrimSpace(section[start+1 : end])
		base, err := url.Parse(current)
		if err != nil {
			return ""
		}
		parsed, err := url.Parse(link)
		if err != nil {
			return ""
		}
		return base.ResolveReference(parsed).String()
	}
	return ""
}

func sameOrigin(base *url.URL, target string) error {
	parsed, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("lessonpublish: invalid pagination link: %w", err)
	}
	if base == nil || !strings.EqualFold(parsed.Scheme, base.Scheme) ||
		!strings.EqualFold(parsed.Host, base.Host) {
		return errors.New("lessonpublish: pagination link left the configured GitHub host")
	}
	return nil
}

// CreateDraftPRInput is the single draft PR create request.
type CreateDraftPRInput struct {
	Title string
	Body  string
	Head  string
	Base  string
}

// CreateDraftPR opens one draft pull request. It never asks for a ready PR,
// a review, a label, an approval or a merge.
func (c *Client) CreateDraftPR(
	ctx context.Context, repository string, input CreateDraftPRInput,
) (PullRequest, error) {
	if strings.TrimSpace(input.Title) == "" {
		return PullRequest{}, errors.New("lessonpublish: pull request title is required")
	}
	if strings.TrimSpace(input.Head) == "" || strings.TrimSpace(input.Base) == "" {
		return PullRequest{}, errors.New("lessonpublish: pull request head and base are required")
	}
	if err := ValidateBranch(input.Head); err != nil {
		return PullRequest{}, err
	}
	body, err := json.Marshal(struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Draft bool   `json:"draft"`
	}{
		Title: input.Title, Body: input.Body, Head: input.Head, Base: input.Base, Draft: true,
	})
	if err != nil {
		return PullRequest{}, fmt.Errorf("lessonpublish: encode pull request: %w", err)
	}
	raw, _, err := c.do(ctx, http.MethodPost, repository, "/pulls", body)
	if err != nil {
		return PullRequest{}, err
	}
	var pr PullRequest
	if err := json.Unmarshal(raw, &pr); err != nil {
		return PullRequest{}, fmt.Errorf("lessonpublish: decode pull request: %w", err)
	}
	if pr.Number <= 0 {
		return PullRequest{}, errors.New("lessonpublish: created pull request has no number")
	}
	return pr, nil
}

// CloseDraftPR closes one draft pull request and records the withdrawal note
// in its body. It sends only state=closed and body; it never marks a PR ready,
// approves, merges or deletes anything.
func (c *Client) CloseDraftPR(
	ctx context.Context, repository string, number int, body string,
) error {
	if number <= 0 {
		return fmt.Errorf("lessonpublish: pull request number %d must be positive", number)
	}
	payload := struct {
		State string `json:"state"`
		Body  string `json:"body,omitempty"`
	}{State: "closed", Body: body}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("lessonpublish: encode close request: %w", err)
	}
	_, _, err = c.do(ctx, http.MethodPatch, repository,
		"/pulls/"+strconv.Itoa(number), raw)
	return err
}
