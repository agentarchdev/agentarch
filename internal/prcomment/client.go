// Package prcomment posts one marked comment on a linked pull request.
//
// It is a bounded writer: the token is narrowed to one repository and only the
// issues/pull_requests/metadata permissions a conversation comment needs. It
// never merges, approves, marks ready or dismisses a review, and it never uses
// the coding run's token. A marker in the body makes retries idempotent: the
// client reads comments back before posting and after posting.
package prcomment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/gitcred"
)

const (
	DefaultBaseURL = "https://api.github.com"
	DefaultTimeout = 15 * time.Second
	// DefaultMaxResponseBytes bounds one response body.
	DefaultMaxResponseBytes int64 = 2 << 20
	// DefaultMaxTotalResponseBytes bounds all comment pages read for read-back.
	DefaultMaxTotalResponseBytes int64 = 4 << 20
	// DefaultMaxPages bounds the comment pages read for marker confirmation.
	DefaultMaxPages = 5
	// DefaultPerPage is the page size requested from GitHub.
	DefaultPerPage = 100
	// DefaultMaxItems bounds the comments read for marker confirmation.
	DefaultMaxItems = 500
	// MaxCommentRunes bounds one comment body.
	MaxCommentRunes = 6000
	// MaxMarkerRunes bounds one marker.
	MaxMarkerRunes = 240
	apiVersion     = "2026-03-10"
)

// WritePermissions is the complete token grant the comment writer asks for.
// It deliberately omits contents, actions, workflows and administration.
func WritePermissions() map[string]string {
	return map[string]string{
		"issues":        "write",
		"pull_requests": "write",
		"metadata":      "read",
	}
}

// ScopeFor returns the narrow installation-token scope for one repository.
func ScopeFor(repository string) (githubapp.Scope, error) {
	_, name, ok := splitRepository(repository)
	if !ok {
		return githubapp.Scope{}, fmt.Errorf("prcomment: repository %q is not owner/name", repository)
	}
	return githubapp.Scope{
		Repositories: []string{name},
		Permissions:  WritePermissions(),
	}, nil
}

// TokenSource mints a comment token for one workspace's repository.
type TokenSource interface {
	Token(ctx context.Context, workspace, repository string) (string, error)
}

// AppTokenSource mints a short-lived installation token from the workspace's
// existing App Secret, narrowed to one repository and WritePermissions.
type AppTokenSource struct {
	Credentials gitcred.CredentialProvider
	Tokens      *githubapp.Source
}

// Token implements TokenSource.
func (s AppTokenSource) Token(ctx context.Context, workspace, repository string) (string, error) {
	if s.Credentials == nil || s.Tokens == nil {
		return "", fmt.Errorf("%w: the PR comment credential source is not configured", gitcred.ErrNotConfigured)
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
		return "", fmt.Errorf("prcomment: mint comment token for workspace %q: %w", workspace, err)
	}
	return token, nil
}

// TokenSourceFunc adapts a function to TokenSource.
type TokenSourceFunc func(ctx context.Context, workspace, repository string) (string, error)

// Token implements TokenSource.
func (f TokenSourceFunc) Token(ctx context.Context, workspace, repository string) (string, error) {
	if f == nil {
		return "", errors.New("prcomment: token source is not configured")
	}
	return f(ctx, workspace, repository)
}

// ErrNotFound reports a 404 from GitHub.
var ErrNotFound = errors.New("prcomment: not found")

// ErrRedirect reports a redirect the client refuses to forward a token to.
var ErrRedirect = errors.New("prcomment: redirect refused")

// ErrUnconfirmed reports a posted comment whose marker could not be read back.
var ErrUnconfirmed = errors.New("prcomment: comment marker was not confirmed after posting")

// APIError reports a non-2xx response with method, path and status only.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("prcomment: %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
}

// Unwrap maps 404 to ErrNotFound.
func (e *APIError) Unwrap() error {
	if e.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	return nil
}

// Client writes one marked PR conversation comment through GitHub's issues
// comments endpoint.
type Client struct {
	BaseURL          string
	HTTPClient       *http.Client
	Tokens           TokenSource
	Timeout          time.Duration
	MaxResponseBytes int64
	MaxTotalBytes    int64
	MaxPages         int
	PerPage          int
	MaxItems         int
}

// NewWithEndpoint returns a client for a GitHub Enterprise or stub endpoint.
func NewWithEndpoint(endpoint string, tokens TokenSource, httpClient *http.Client) *Client {
	return &Client{BaseURL: endpoint, Tokens: tokens, HTTPClient: httpClient}
}

func (c *Client) baseURL() string {
	if c == nil {
		return DefaultBaseURL
	}
	if base := strings.TrimSpace(c.BaseURL); base != "" {
		return strings.TrimRight(base, "/")
	}
	return DefaultBaseURL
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
	if c != nil && c.MaxTotalBytes > 0 {
		return c.MaxTotalBytes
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

func (c *Client) token(ctx context.Context, workspace, repository string) (string, error) {
	if c == nil || c.Tokens == nil {
		return "", errors.New("prcomment: token source is not configured")
	}
	token, err := c.Tokens.Token(ctx, workspace, repository)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(token) == "" {
		return "", errors.New("prcomment: token source returned an empty token")
	}
	return token, nil
}

// Comment posts body with marker on pull request number, once. It first reads
// the conversation comments for marker; if found it returns nil without
// posting. After a successful POST it reads comments back and requires the
// marker to be present.
func (c *Client) Comment(ctx context.Context, workspace, repository string, number int, body, marker string) error {
	if number <= 0 {
		return errors.New("prcomment: pull request number must be positive")
	}
	marker = strings.TrimSpace(marker)
	if marker == "" || utf8.RuneCountInString(marker) > MaxMarkerRunes {
		return errors.New("prcomment: a bounded marker is required")
	}
	if !strings.Contains(body, marker) {
		suffix := "\n\n<!-- " + marker + " -->"
		body = strings.TrimRight(body, "\n")
		if room := MaxCommentRunes - utf8.RuneCountInString(suffix); room > 0 {
			body = boundRunes(body, room)
		}
		body += suffix
	}
	if utf8.RuneCountInString(body) > MaxCommentRunes {
		body = boundRunes(body, MaxCommentRunes)
	}
	token, err := c.token(ctx, workspace, repository)
	if err != nil {
		return err
	}
	owner, name, ok := splitRepository(repository)
	if !ok {
		return fmt.Errorf("prcomment: repository %q is not owner/name", repository)
	}
	base := c.baseURL() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
	commentsURL := base + "/issues/" + fmt.Sprintf("%d", number) + "/comments"
	found, err := c.hasMarker(ctx, token, commentsURL, marker)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return fmt.Errorf("prcomment: encode comment: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, commentsURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("prcomment: build comment request: %w", err)
	}
	applyHeaders(request, token)
	request.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient().Do(request)
	if err != nil {
		return fmt.Errorf("prcomment: post comment: %w", err)
	}
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
		_ = response.Body.Close()
		return &APIError{Method: http.MethodPost, Path: "/repos/" + owner + "/" + name + "/issues/" + fmt.Sprintf("%d", number) + "/comments", StatusCode: response.StatusCode}
	}
	if _, readErr := readBounded(response, c.maxResponseBytes()); readErr != nil {
		return readErr
	}
	// The POST response body is not trusted as proof; the marker read-back
	// below is. A 2xx with an empty body is still confirmed only by that read.
	confirmed, err := c.hasMarker(ctx, token, commentsURL, marker)
	if err != nil {
		return err
	}
	if !confirmed {
		return ErrUnconfirmed
	}
	return nil
}

func (c *Client) hasMarker(ctx context.Context, token, commentsURL, marker string) (bool, error) {
	next := commentsURL + "?per_page=" + fmt.Sprintf("%d", c.perPage()) + "&page=1"
	var total int64
	items := 0
	for page := 0; page < c.maxPages(); page++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return false, fmt.Errorf("prcomment: build comment read: %w", err)
		}
		applyHeaders(request, token)
		response, err := c.httpClient().Do(request)
		if err != nil {
			return false, fmt.Errorf("prcomment: read comments: %w", err)
		}
		if response.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
			_ = response.Body.Close()
			return false, &APIError{Method: http.MethodGet, Path: requestPath(next), StatusCode: response.StatusCode}
		}
		raw, readErr := readBounded(response, c.maxResponseBytes())
		if readErr != nil {
			return false, readErr
		}
		total += int64(len(raw))
		if total > c.maxTotalBytes() {
			return false, fmt.Errorf("prcomment: comments exceed %d bytes", c.maxTotalBytes())
		}
		var comments []struct {
			Body string `json:"body"`
		}
		if err := json.Unmarshal(raw, &comments); err != nil {
			return false, fmt.Errorf("prcomment: decode comments: %w", err)
		}
		items += len(comments)
		if items > c.maxItems() {
			return false, fmt.Errorf("prcomment: comments exceed %d items", c.maxItems())
		}
		for _, comment := range comments {
			if strings.Contains(comment.Body, marker) {
				return true, nil
			}
		}
		linkNext := nextLink(response.Header.Get("Link"), next)
		if linkNext == "" {
			return false, nil
		}
		next = linkNext
	}
	return false, fmt.Errorf("prcomment: comment pagination exceeded %d pages", c.maxPages())
}

func applyHeaders(request *http.Request, token string) {
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", apiVersion)
}

func readBounded(response *http.Response, limit int64) ([]byte, error) {
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("prcomment: read response: %w", err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("prcomment: response exceeds %d bytes", limit)
	}
	return raw, nil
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
		resolved := base.ResolveReference(parsed)
		if !strings.EqualFold(resolved.Host, base.Host) || !strings.EqualFold(resolved.Scheme, base.Scheme) {
			return ""
		}
		return resolved.String()
	}
	return ""
}

func requestPath(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "invalid-url"
	}
	return parsed.Path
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
	for _, part := range []string{owner, name} {
		if part == "." || part == ".." || strings.Contains(part, "/") || strings.Contains(part, `\`) {
			return "", "", false
		}
	}
	return owner, name, true
}

func boundRunes(value string, max int) string {
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:max-3])) + "..."
}
