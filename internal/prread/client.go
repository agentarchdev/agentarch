// Package prread reads the public GitHub metadata a rejected pull request
// needs for its lesson evidence.
//
// It is read-only: the client only issues GET requests, and its App token is
// narrowed to one repository with pull_requests: read, issues: read and
// metadata: read. Responses are size- and time-bounded, and pagination stops
// after a fixed number of pages and items.
package prread

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/gitcred"
)

const (
	// DefaultBaseURL is GitHub's REST API base.
	DefaultBaseURL = "https://api.github.com"
	// DefaultTimeout bounds one request (and the operation context).
	DefaultTimeout = 15 * time.Second
	// DefaultMaxResponseBytes bounds one response body.
	DefaultMaxResponseBytes int64 = 2 << 20
	// DefaultMaxTotalResponseBytes bounds all pages of one list operation.
	DefaultMaxTotalResponseBytes int64 = 8 << 20
	// DefaultMaxPages bounds pagination for one list operation.
	DefaultMaxPages = 10
	// DefaultPerPage is the page size requested from GitHub.
	DefaultPerPage = 100
	// DefaultMaxItems bounds the number of list entries one operation returns.
	DefaultMaxItems = 1000
	// apiVersion matches the GitHub REST version the adapter and token source pin.
	apiVersion = "2026-03-10"
)

// ReadOnlyPermissions is the complete token grant prread asks for. It is a
// function returning a fresh map so a caller cannot mutate the package's copy.
func ReadOnlyPermissions() map[string]string {
	return map[string]string{
		"pull_requests": "read",
		"issues":        "read",
		"contents":      "read",
		"metadata":      "read",
	}
}

// ScopeFor returns the narrow installation-token scope for one repository.
func ScopeFor(repository string) (githubapp.Scope, error) {
	_, name, ok := splitRepository(repository)
	if !ok {
		return githubapp.Scope{}, fmt.Errorf("prread: repository %q is not owner/name", repository)
	}
	return githubapp.Scope{
		Repositories: []string{name},
		Permissions:  ReadOnlyPermissions(),
	}, nil
}

// TokenSource mints a read token for one workspace's repository. Tests supply
// a fake; production uses AppTokenSource.
type TokenSource interface {
	Token(ctx context.Context, workspace, repository string) (string, error)
}

// TokenSourceFunc adapts a function to TokenSource.
type TokenSourceFunc func(ctx context.Context, workspace, repository string) (string, error)

// Token implements TokenSource.
func (f TokenSourceFunc) Token(ctx context.Context, workspace, repository string) (string, error) {
	if f == nil {
		return "", errors.New("prread: token source is not configured")
	}
	return f(ctx, workspace, repository)
}

// AppTokenSource mints a short-lived installation token from the workspace's
// existing coding App Secret (agentarch-git-<workspace>) narrowed to one
// repository and the read-only permissions.
type AppTokenSource struct {
	Credentials gitcred.CredentialProvider
	Tokens      *githubapp.Source
}

var _ TokenSource = AppTokenSource{}

// Token implements TokenSource.
func (s AppTokenSource) Token(ctx context.Context, workspace, repository string) (string, error) {
	if s.Credentials == nil || s.Tokens == nil {
		return "", fmt.Errorf("%w: the PR read credential source is not configured", gitcred.ErrNotConfigured)
	}
	scope, err := ScopeFor(repository)
	if err != nil {
		return "", err
	}
	creds, err := s.Credentials.Credentials(ctx, workspace)
	if err != nil {
		return "", err
	}
	token, _, err := s.Tokens.ScopedToken(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.InstallationID,
		PrivateKey:     creds.PrivateKey,
	}, scope)
	if err != nil {
		return "", fmt.Errorf("prread: mint read token for workspace %q: %w", workspace, err)
	}
	return token, nil
}

// User is a GitHub account in a REST response.
type User struct {
	Login string `json:"login"`
	Type  string `json:"type,omitempty"`
	ID    int64  `json:"id,omitempty"`
}

// PullRequest is the pull-request metadata the evidence bundle reads.
type PullRequest struct {
	Number         int     `json:"number"`
	Title          string  `json:"title"`
	Body           string  `json:"body"`
	State          string  `json:"state"`
	HTMLURL        string  `json:"html_url"`
	Merged         bool    `json:"merged"`
	MergedAt       *string `json:"merged_at"`
	Mergeable      *bool   `json:"mergeable"`
	MergeableState string  `json:"mergeable_state"`
	User           User    `json:"user"`
	Head           struct {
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
}

// Review is one pull-request review.
type Review struct {
	ID          int64  `json:"id"`
	State       string `json:"state"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	CommitID    string `json:"commit_id"`
	SubmittedAt string `json:"submitted_at"`
	User        User   `json:"user"`
}

// ReviewComment is one inline review comment.
type ReviewComment struct {
	ID                  int64  `json:"id"`
	Body                string `json:"body"`
	HTMLURL             string `json:"html_url"`
	Path                string `json:"path,omitempty"`
	CommitID            string `json:"commit_id,omitempty"`
	PullRequestReviewID int64  `json:"pull_request_review_id,omitempty"`
	InReplyToID         int64  `json:"in_reply_to_id,omitempty"`
	CreatedAt           string `json:"created_at,omitempty"`
	User                User   `json:"user"`
}

// IssueComment is one issue/pull-request conversation comment.
type IssueComment struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	HTMLURL   string `json:"html_url"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	User      User   `json:"user"`
}

// APIError reports a GitHub REST response that was not 2xx. It never carries a
// response body (which could echo a token) or an Authorization header.
type APIError struct {
	StatusCode int
	Path       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("prread: GET %s: HTTP %d", e.Path, e.StatusCode)
}

// Client is a bounded read-only GitHub REST client.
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

// New returns a client with the default API endpoint and bounds.
func New(tokens TokenSource) *Client {
	return &Client{Tokens: tokens}
}

// NewClient is an alias for New.
func NewClient(tokens TokenSource) *Client { return New(tokens) }

// NewWithEndpoint returns a client for a GitHub Enterprise/stub endpoint.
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

// ErrRedirect reports that GitHub answered with a redirect. The read token is
// scoped to one repository and origin, so the client never follows a redirect
// (which could change host or port and forward the Authorization header).
var ErrRedirect = errors.New("prread: redirect refused")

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

func (c *Client) token(ctx context.Context, workspace, repository string) (string, error) {
	if c == nil || c.Tokens == nil {
		return "", errors.New("prread: token source is not configured")
	}
	if strings.TrimSpace(workspace) == "" {
		return "", errors.New("prread: workspace is required")
	}
	if _, _, ok := splitRepository(repository); !ok {
		return "", fmt.Errorf("prread: repository %q is not owner/name", repository)
	}
	token, err := c.Tokens.Token(ctx, workspace, repository)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(token) == "" {
		return "", errors.New("prread: token source returned an empty token")
	}
	return token, nil
}

func repoPath(repository string, number int) (string, error) {
	owner, name, ok := splitRepository(repository)
	if !ok {
		return "", fmt.Errorf("prread: repository %q is not owner/name", repository)
	}
	if number <= 0 {
		return "", fmt.Errorf("prread: pull request number %d must be positive", number)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/pulls/" + strconv.Itoa(number), nil
}

func splitRepository(repository string) (owner, name string, ok bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	owner, name = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if owner == "" || name == "" || strings.ContainsAny(owner+name, "?# \t\r\n") {
		return "", "", false
	}
	return owner, name, true
}

func (c *Client) doGET(ctx context.Context, token, requestURL string) ([]byte, http.Header, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("prread: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("prread: GET %s: %w", requestPath(requestURL), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Drain a small amount so the connection can be reused, but never
		// include a response body in the error: it could echo credentials.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, nil, &APIError{StatusCode: resp.StatusCode, Path: requestPath(requestURL)}
	}
	limit := c.maxResponseBytes()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("prread: read response from %s: %w", requestPath(requestURL), err)
	}
	if int64(len(raw)) > limit {
		return nil, nil, fmt.Errorf("prread: response from %s exceeds %d bytes", requestPath(requestURL), limit)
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

func (c *Client) getJSON(ctx context.Context, token, requestURL string, out any) error {
	raw, _, err := c.doGET(ctx, token, requestURL)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("prread: decode response from %s: %w", requestPath(requestURL), err)
	}
	return nil
}

func (c *Client) paginate(ctx context.Context, token, initialURL string, out func([]byte) (int, error)) error {
	current := initialURL
	var totalItems int
	var totalBytes int64
	base, _ := url.Parse(c.baseURL())
	for page := 1; page <= c.maxPages(); page++ {
		raw, header, err := c.doGET(ctx, token, current)
		if err != nil {
			return err
		}
		totalBytes += int64(len(raw))
		if totalBytes > c.maxTotalBytes() {
			return fmt.Errorf("prread: response pages exceed %d bytes", c.maxTotalBytes())
		}
		count, err := out(raw)
		if err != nil {
			return err
		}
		totalItems += count
		if totalItems > c.maxItems() {
			return fmt.Errorf("prread: response has more than %d items", c.maxItems())
		}
		next := nextLink(header.Get("Link"), current)
		if next == "" {
			return nil
		}
		if err := sameOrigin(base, next); err != nil {
			return err
		}
		current = next
	}
	return fmt.Errorf("prread: pagination exceeded %d pages", c.maxPages())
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
		return fmt.Errorf("prread: invalid pagination link: %w", err)
	}
	if base == nil || !strings.EqualFold(parsed.Scheme, base.Scheme) ||
		!strings.EqualFold(parsed.Host, base.Host) {
		return errors.New("prread: pagination link left the configured GitHub host")
	}
	return nil
}

func initialListURL(endpoint string, perPage int) string {
	separator := "?"
	if strings.Contains(endpoint, "?") {
		separator = "&"
	}
	return endpoint + separator + "per_page=" + strconv.Itoa(perPage) + "&page=1"
}

func (c *Client) listJSON(ctx context.Context, token, endpoint string, decode func([]byte) (int, error)) error {
	return c.paginate(ctx, token, initialListURL(endpoint, c.perPage()), decode)
}

// PullRequest fetches one pull request.
// CommitHead resolves a repository ref to its current head commit SHA.
func (c *Client) CommitHead(ctx context.Context, workspace, repository, ref string) (string, error) {
	owner, name, ok := splitRepository(repository)
	if !ok {
		return "", fmt.Errorf("prread: repository %q is not owner/name", repository)
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("prread: ref is required")
	}
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return "", err
	}
	requestURL := c.baseURL() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/commits/" + url.PathEscape(ref)
	var out struct {
		SHA string `json:"sha"`
	}
	if err := c.getJSON(ctx, token, requestURL, &out); err != nil {
		return "", err
	}
	sha := strings.ToLower(strings.TrimSpace(out.SHA))
	if sha == "" {
		return "", errors.New("prread: commit response has no sha")
	}
	return sha, nil
}

func (c *Client) PullRequest(ctx context.Context, workspace, repository string, number int) (PullRequest, error) {
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return PullRequest{}, err
	}
	p, err := repoPath(repository, number)
	if err != nil {
		return PullRequest{}, err
	}
	var out PullRequest
	if err := c.getJSON(ctx, token, c.baseURL()+p, &out); err != nil {
		return PullRequest{}, err
	}
	return out, nil
}

// GetPullRequest is an alias for PullRequest.
func (c *Client) GetPullRequest(ctx context.Context, workspace, repository string, number int) (PullRequest, error) {
	return c.PullRequest(ctx, workspace, repository, number)
}

// PullRequestByHead resolves the one open pull request in repository whose
// head is branch and, when headSHA is set, whose head commit equals headSHA.
// It is the read-only fallback used when a check_run payload carries neither
// check_run.pull_requests nor check_suite.pull_requests. Only a same-repository
// head is returned: a fork pull request is never a linked run pull request, so
// it is treated as not found. When branch is empty and headSHA is set, the
// commit's associated pull requests endpoint is read instead.
func (c *Client) PullRequestByHead(
	ctx context.Context, workspace, repository, branch, headSHA string,
) (PullRequest, bool, error) {
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return PullRequest{}, false, err
	}
	owner, name, ok := splitRepository(repository)
	if !ok {
		return PullRequest{}, false, fmt.Errorf("prread: repository %q is not owner/name", repository)
	}
	branch = strings.TrimSpace(branch)
	headSHA = strings.TrimSpace(headSHA)
	if branch == "" && headSHA == "" {
		return PullRequest{}, false, errors.New("prread: a head branch or head commit is required")
	}
	base := c.baseURL() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
	var endpoint string
	switch {
	case branch != "":
		if strings.ContainsAny(branch, "?# \t\r\n") {
			return PullRequest{}, false, fmt.Errorf("prread: branch %q is not a valid pull request head", branch)
		}
		query := url.Values{}
		query.Set("state", "open")
		query.Set("head", owner+":"+branch)
		endpoint = base + "/pulls?" + query.Encode()
	case headSHA != "":
		if strings.ContainsAny(headSHA, "/?# \t\r\n") {
			return PullRequest{}, false, fmt.Errorf("prread: head commit %q is not a valid commit id", headSHA)
		}
		endpoint = base + "/commits/" + url.PathEscape(headSHA) + "/pulls"
	}
	var out []PullRequest
	err = c.listJSON(ctx, token, endpoint, func(raw []byte) (int, error) {
		var page []PullRequest
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, fmt.Errorf("prread: decode pull requests: %w", err)
		}
		out = append(out, page...)
		return len(page), nil
	})
	if err != nil {
		return PullRequest{}, false, err
	}
	for _, pull := range out {
		if strings.ToLower(strings.TrimSpace(pull.State)) != "open" {
			continue
		}
		if branch != "" && strings.TrimSpace(pull.Head.Ref) != branch {
			continue
		}
		if headSHA != "" && !strings.EqualFold(strings.TrimSpace(pull.Head.SHA), headSHA) {
			continue
		}
		if headRepo := strings.TrimSpace(pull.Head.Repo.FullName); headRepo != "" &&
			!strings.EqualFold(headRepo, repository) {
			continue
		}
		if baseRepo := strings.TrimSpace(pull.Base.Repo.FullName); baseRepo != "" &&
			!strings.EqualFold(baseRepo, repository) {
			continue
		}
		return pull, true, nil
	}
	return PullRequest{}, false, nil
}

// Reviews fetches a pull request's reviews, bounded and paginated.
func (c *Client) Reviews(ctx context.Context, workspace, repository string, number int) ([]Review, error) {
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return nil, err
	}
	p, err := repoPath(repository, number)
	if err != nil {
		return nil, err
	}
	var out []Review
	err = c.listJSON(ctx, token, c.baseURL()+p+"/reviews", func(raw []byte) (int, error) {
		var page []Review
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, fmt.Errorf("prread: decode reviews: %w", err)
		}
		out = append(out, page...)
		return len(page), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListReviews is an alias for Reviews.
func (c *Client) ListReviews(ctx context.Context, workspace, repository string, number int) ([]Review, error) {
	return c.Reviews(ctx, workspace, repository, number)
}

// ReviewComments fetches the comments attached to one review id, bounded and
// paginated. The caller applies its own smaller cap (the lesson loop keeps at
// most 20).
func (c *Client) ReviewComments(ctx context.Context, workspace, repository string, number int, reviewID int64) ([]ReviewComment, error) {
	if reviewID <= 0 {
		return nil, fmt.Errorf("prread: review id %d must be positive", reviewID)
	}
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return nil, err
	}
	p, err := repoPath(repository, number)
	if err != nil {
		return nil, err
	}
	var out []ReviewComment
	endpoint := c.baseURL() + p + "/reviews/" + strconv.FormatInt(reviewID, 10) + "/comments"
	err = c.listJSON(ctx, token, endpoint, func(raw []byte) (int, error) {
		var page []ReviewComment
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, fmt.Errorf("prread: decode review comments: %w", err)
		}
		out = append(out, page...)
		return len(page), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListReviewComments is an alias for ReviewComments.
func (c *Client) ListReviewComments(ctx context.Context, workspace, repository string, number int, reviewID int64) ([]ReviewComment, error) {
	return c.ReviewComments(ctx, workspace, repository, number, reviewID)
}

// PullRequestReviewComments fetches every inline review comment on a pull
// request, bounded and paginated. Review comments are returned by their own
// timestamps across all reviews, not only the most recently submitted review,
// so a close-reason resolver can pick the latest human text without missing a
// reply on an older review thread.
func (c *Client) PullRequestReviewComments(ctx context.Context, workspace, repository string, number int) ([]ReviewComment, error) {
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return nil, err
	}
	p, err := repoPath(repository, number)
	if err != nil {
		return nil, err
	}
	var out []ReviewComment
	err = c.listJSON(ctx, token, c.baseURL()+p+"/comments", func(raw []byte) (int, error) {
		var page []ReviewComment
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, fmt.Errorf("prread: decode review comments: %w", err)
		}
		out = append(out, page...)
		return len(page), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListPullRequestReviewComments is an alias for PullRequestReviewComments.
func (c *Client) ListPullRequestReviewComments(ctx context.Context, workspace, repository string, number int) ([]ReviewComment, error) {
	return c.PullRequestReviewComments(ctx, workspace, repository, number)
}

// IssueComments fetches a pull request's conversation comments (GitHub stores
// them as issue comments), bounded and paginated.
func (c *Client) IssueComments(ctx context.Context, workspace, repository string, number int) ([]IssueComment, error) {
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return nil, err
	}
	owner, name, ok := splitRepository(repository)
	if !ok {
		return nil, fmt.Errorf("prread: repository %q is not owner/name", repository)
	}
	if number <= 0 {
		return nil, fmt.Errorf("prread: pull request number %d must be positive", number)
	}
	endpoint := c.baseURL() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) +
		"/issues/" + strconv.Itoa(number) + "/comments"
	var out []IssueComment
	err = c.listJSON(ctx, token, endpoint, func(raw []byte) (int, error) {
		var page []IssueComment
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, fmt.Errorf("prread: decode issue comments: %w", err)
		}
		out = append(out, page...)
		return len(page), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListIssueComments is an alias for IssueComments.
func (c *Client) ListIssueComments(ctx context.Context, workspace, repository string, number int) ([]IssueComment, error) {
	return c.IssueComments(ctx, workspace, repository, number)
}

// Files fetches a pull request's changed files, paginated and bounded.
func (c *Client) Files(ctx context.Context, workspace, repository string, number int) ([]File, error) {
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return nil, err
	}
	p, err := repoPath(repository, number)
	if err != nil {
		return nil, err
	}
	var out []File
	err = c.listJSON(ctx, token, c.baseURL()+p+"/files", func(raw []byte) (int, error) {
		var page []File
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, fmt.Errorf("prread: decode files: %w", err)
		}
		out = append(out, page...)
		return len(page), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListFiles is an alias for Files.
func (c *Client) ListFiles(ctx context.Context, workspace, repository string, number int) ([]File, error) {
	return c.Files(ctx, workspace, repository, number)
}

// DiffSummary fetches the pull request's files and returns the redacted,
// bounded diff summary and its digest.
func (c *Client) DiffSummary(ctx context.Context, workspace, repository string, number int) (string, string, error) {
	files, err := c.Files(ctx, workspace, repository, number)
	if err != nil {
		return "", "", err
	}
	summary := BuildDiffSummary(files)
	return summary, Digest(summary), nil
}

// RedactedDiffSummary is an alias for DiffSummary.
func (c *Client) RedactedDiffSummary(ctx context.Context, workspace, repository string, number int) (string, string, error) {
	return c.DiffSummary(ctx, workspace, repository, number)
}

// CompactJSON is a small helper P4 uses when hashing canonical evidence
// without HTML escaping; it keeps the summary builder's JSON deterministic.
func CompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
