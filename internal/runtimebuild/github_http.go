package runtimebuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// GitHubAPIBaseURL is GitHub's public REST API base.
	GitHubAPIBaseURL = "https://api.github.com"
	// githubAPIVersion pins the REST API version the token source uses.
	githubAPIVersion                    = "2026-03-10"
	defaultGitHubTimeout                = 20 * time.Second
	defaultGitHubMaxResponseBytes int64 = 4 << 20
	defaultGitHubMaxAttempts            = 3
	defaultGitHubRetryBase              = 150 * time.Millisecond
)

// GitHubError reports a failed GitHub REST call by method, path and status
// only. It never carries a token, request body or response body that could
// echo a credential.
type GitHubError struct {
	Method     string
	Path       string
	StatusCode int
	Cause      error
}

func (e *GitHubError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("github: %s %s: %v", e.Method, e.Path, e.Cause)
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("github: %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("github: %s %s: request failed", e.Method, e.Path)
}

func (e *GitHubError) Unwrap() error { return e.Cause }

// GitHubStatus returns the HTTP status of err when it is a GitHubError.
func GitHubStatus(err error) int {
	var apiErr *GitHubError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// IsGitHubNotFound reports a 404 GitHub response.
func IsGitHubNotFound(err error) bool { return GitHubStatus(err) == http.StatusNotFound }

type githubClient struct {
	BaseURL          string
	HTTPClient       *http.Client
	Tokens           TokenSource
	Timeout          time.Duration
	MaxResponseBytes int64
	MaxAttempts      int
	RetryBase        time.Duration
	Sleep            func(context.Context, time.Duration) error
}

func (c *githubClient) baseURL() string {
	if base := strings.TrimSpace(c.BaseURL); base != "" {
		return strings.TrimRight(base, "/")
	}
	return GitHubAPIBaseURL
}

func (c *githubClient) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return defaultGitHubTimeout
}

func (c *githubClient) maxResponseBytes() int64 {
	if c.MaxResponseBytes > 0 {
		return c.MaxResponseBytes
	}
	return defaultGitHubMaxResponseBytes
}

func (c *githubClient) maxAttempts() int {
	if c.MaxAttempts > 0 {
		return c.MaxAttempts
	}
	return defaultGitHubMaxAttempts
}

func (c *githubClient) retryBase() time.Duration {
	if c.RetryBase > 0 {
		return c.RetryBase
	}
	return defaultGitHubRetryBase
}

func (c *githubClient) sleep(ctx context.Context, delay time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func transientStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// do performs an API request with a token from tokenFunc. Redirects are
// refused so a token scoped to one host is never forwarded. Transient
// 5xx/429 responses are retried a bounded number of times.
func (c *githubClient) do(
	ctx context.Context, tokenFunc func(context.Context) (string, error),
	method, path string, body []byte,
) ([]byte, http.Header, error) {
	if tokenFunc == nil {
		return nil, nil, errors.New("runtimebuild: GitHub token source is not configured")
	}
	requestURL := c.baseURL() + path
	client := &http.Client{
		Timeout: c.timeout(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("runtimebuild: GitHub redirect refused")
		},
	}
	if c.HTTPClient != nil {
		clone := *c.HTTPClient
		clone.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("runtimebuild: GitHub redirect refused")
		}
		client = &clone
	}

	var lastErr error
	attempts := c.maxAttempts()
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := c.retryBase() << (attempt - 1)
			if delay > 2*time.Second {
				delay = 2 * time.Second
			}
			if err := c.sleep(ctx, delay); err != nil {
				return nil, nil, &GitHubError{Method: method, Path: path, Cause: err}
			}
		}
		token, err := tokenFunc(ctx)
		if err != nil {
			return nil, nil, err
		}
		reqCtx, cancel := context.WithTimeout(ctx, c.timeout())
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, requestURL, reader)
		if err != nil {
			cancel()
			return nil, nil, &GitHubError{Method: method, Path: path, Cause: err}
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = &GitHubError{Method: method, Path: path, Cause: err}
			if ctx.Err() != nil {
				return nil, nil, lastErr
			}
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes()+1))
		status := resp.StatusCode
		headers := resp.Header.Clone()
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = &GitHubError{Method: method, Path: path, Cause: readErr}
			continue
		}
		if int64(len(raw)) > c.maxResponseBytes() {
			return nil, nil, &GitHubError{Method: method, Path: path,
				Cause: fmt.Errorf("response exceeds %d bytes", c.maxResponseBytes())}
		}
		if status >= 200 && status < 300 {
			return raw, headers, nil
		}
		lastErr = &GitHubError{Method: method, Path: path, StatusCode: status}
		if !transientStatus(status) {
			return nil, nil, lastErr
		}
	}
	return nil, nil, lastErr
}

// download performs a bounded GET that follows redirects (GitHub artifact and
// log downloads redirect to a short-lived storage URL). The Authorization
// header is only sent to the configured API host; Go's HTTP client drops it
// on cross-host redirects automatically and we do so explicitly as well.
func (c *githubClient) download(
	ctx context.Context, tokenFunc func(context.Context) (string, error),
	rawURL string, maxBytes int,
) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	base, err := url.Parse(c.baseURL())
	if err != nil {
		return nil, &GitHubError{Method: http.MethodGet, Path: "download", Cause: err}
	}
	requestURL := rawURL
	if strings.HasPrefix(rawURL, "/") {
		requestURL = c.baseURL() + rawURL
	}
	parsed, err := url.Parse(requestURL)
	if err != nil {
		return nil, &GitHubError{Method: http.MethodGet, Path: "download", Cause: err}
	}
	if !strings.EqualFold(parsed.Scheme, base.Scheme) || !strings.EqualFold(parsed.Host, base.Host) {
		// Artifact records can carry an absolute URL under github.com; only
		// follow API-host URLs for the authenticated request. A redirect from
		// the API host to storage is handled below by the client.
		if !strings.EqualFold(parsed.Host, "github.com") && !strings.EqualFold(parsed.Host, "api.github.com") {
			return nil, &GitHubError{Method: http.MethodGet, Path: parsed.Path,
				Cause: errors.New("download URL left the GitHub API host")}
		}
	}
	token, err := tokenFunc(ctx)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < c.maxAttempts(); attempt++ {
		if attempt > 0 {
			if err := c.sleep(ctx, c.retryBase()<<(attempt-1)); err != nil {
				return nil, &GitHubError{Method: http.MethodGet, Path: parsed.Path, Cause: err}
			}
		}
		reqCtx, cancel := context.WithTimeout(ctx, c.timeout())
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, requestURL, nil)
		if err != nil {
			cancel()
			return nil, &GitHubError{Method: http.MethodGet, Path: parsed.Path, Cause: err}
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		client := c.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: c.timeout()}
		}
		// Follow redirects explicitly, keeping Authorization only on the API
		// host. Storage redirect targets get no credential.
		current := req
		var resp *http.Response
		for redirects := 0; redirects <= 5; redirects++ {
			nextClient := *client
			nextClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			resp, err = nextClient.Do(current)
			if err != nil {
				break
			}
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				location := resp.Header.Get("Location")
				_ = resp.Body.Close()
				if location == "" {
					err = errors.New("redirect without Location")
					break
				}
				nextURL, resolveErr := current.URL.Parse(location)
				if resolveErr != nil {
					err = resolveErr
					break
				}
				followReq, buildErr := http.NewRequestWithContext(current.Context(), http.MethodGet, nextURL.String(), nil)
				if buildErr != nil {
					err = buildErr
					break
				}
				if strings.EqualFold(nextURL.Host, base.Host) {
					followReq.Header.Set("Authorization", "Bearer "+token)
				}
				followReq.Header.Set("Accept", "application/vnd.github+json")
				followReq.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
				current = followReq
				continue
			}
			break
		}
		if err != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			cancel()
			lastErr = &GitHubError{Method: http.MethodGet, Path: parsed.Path, Cause: err}
			continue
		}
		if resp == nil {
			cancel()
			lastErr = &GitHubError{Method: http.MethodGet, Path: parsed.Path, Cause: errors.New("no response")}
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
		status := resp.StatusCode
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = &GitHubError{Method: http.MethodGet, Path: parsed.Path, Cause: readErr}
			continue
		}
		if status >= 200 && status < 300 {
			if len(raw) > maxBytes {
				return nil, &GitHubError{Method: http.MethodGet, Path: parsed.Path,
					Cause: fmt.Errorf("response exceeds %d bytes", maxBytes)}
			}
			return raw, nil
		}
		lastErr = &GitHubError{Method: http.MethodGet, Path: parsed.Path, StatusCode: status}
		if !transientStatus(status) {
			return nil, lastErr
		}
	}
	return nil, lastErr
}
