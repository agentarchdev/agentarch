package runtimebuild

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// ConfigClient reads recipes and manages pin branches and pull requests in a
// configured configuration repository through the agentarch-builder App's
// config-repo token. It has no merge, approve or default-branch write method.
type ConfigClient struct {
	githubClient
}

// NewConfigClient returns a config-repository client. endpoint empty means
// api.github.com.
func NewConfigClient(endpoint string, httpClient *http.Client, tokens TokenSource) *ConfigClient {
	return &ConfigClient{githubClient: githubClient{
		BaseURL:    endpoint,
		HTTPClient: httpClient,
		Tokens:     tokens,
	}}
}

var (
	_ RecipeReader           = (*ConfigClient)(nil)
	_ ConfigRepositoryReader = (*ConfigClient)(nil)
)

func configRepoBase(repository string) (string, error) {
	owner, name, ok := splitRepo(repository)
	if !ok {
		return "", &RecipeReadError{Kind: "fetch_failed", Detail: fmt.Sprintf("repository %q is not owner/name", repository)}
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

func (c *ConfigClient) tokenFunc(repository string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if c.Tokens == nil {
			return "", fmt.Errorf("%w: config token source is not configured", ErrAppNotConfigured)
		}
		return c.Tokens.ConfigToken(ctx, repository)
	}
}

func (c *ConfigClient) doConfig(ctx context.Context, repository, method, path string, body []byte) ([]byte, http.Header, error) {
	base, err := configRepoBase(repository)
	if err != nil {
		return nil, nil, err
	}
	return c.do(ctx, c.tokenFunc(repository), method, base+path, body)
}

type githubContents struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Path     string `json:"path"`
	SHA      string `json:"sha"`
	Size     int    `json:"size"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
}

func mapRepoReadError(err error, what string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrAppNotConfigured) {
		return err
	}
	status := GitHubStatus(err)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &RecipeReadError{Kind: "fetch_unauthorized",
			Detail: fmt.Sprintf("%s: GitHub denied access (%d)", what, status)}
	case http.StatusNotFound:
		return &RecipeReadError{Kind: "recipe_not_found", Detail: fmt.Sprintf("%s not found", what)}
	}
	return &RecipeReadError{Kind: "fetch_failed", Detail: fmt.Sprintf("%s failed", what)}
}

// ReadRecipe reads one recipe file at a commit, bounded to the recipe size
// limit plus enough to report a too-large recipe. A missing commit maps to
// commit_not_found; a missing file maps to recipe_not_found.
func (c *ConfigClient) ReadRecipe(ctx context.Context, repository, commit, path string) ([]byte, error) {
	if strings.TrimSpace(commit) == "" || strings.TrimSpace(path) == "" {
		return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "commit and recipe path are required"}
	}
	endpoint := "/contents/" + escapeSegments(path) + "?ref=" + url.QueryEscape(commit)
	raw, _, err := c.doConfig(ctx, repository, http.MethodGet, endpoint, nil)
	if err != nil {
		if IsGitHubNotFound(err) {
			// Distinguish a missing commit from a missing recipe path.
			_, _, commitErr := c.doConfig(ctx, repository, http.MethodGet,
				"/commits/"+url.PathEscape(commit), nil)
			if IsGitHubNotFound(commitErr) {
				return nil, &RecipeReadError{Kind: "commit_not_found",
					Detail: fmt.Sprintf("commit %s was not found in %s", commit, repository)}
			}
		}
		return nil, mapRepoReadError(err, "recipe "+path)
	}
	var entry githubContents
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "decode recipe response failed"}
	}
	if entry.Type != "" && entry.Type != "file" {
		return nil, &RecipeReadError{Kind: "recipe_not_found", Detail: fmt.Sprintf("%s is not a file", path)}
	}
	if !strings.EqualFold(entry.Encoding, "base64") || strings.TrimSpace(entry.Content) == "" {
		if entry.Size > factory.MaxRecipeBytes {
			return nil, ErrRecipeTooLarge
		}
		return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "recipe response carried no base64 content"}
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(entry.Content, "\n", ""))
	if err != nil {
		return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "decode recipe content failed"}
	}
	if len(decoded) > 1<<20 {
		return nil, ErrRecipeTooLarge
	}
	return decoded, nil
}

// DefaultBranch returns the repository's default branch.
func (c *ConfigClient) DefaultBranch(ctx context.Context, repository string) (string, error) {
	raw, _, err := c.doConfig(ctx, repository, http.MethodGet, "", nil)
	if err != nil {
		return "", mapRepoReadError(err, "repository metadata")
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(raw, &repo); err != nil {
		return "", &RecipeReadError{Kind: "fetch_failed", Detail: "decode repository metadata failed"}
	}
	branch := strings.TrimSpace(repo.DefaultBranch)
	if branch == "" {
		return "", &RecipeReadError{Kind: "fetch_failed", Detail: "repository has no default branch"}
	}
	return branch, nil
}

// BranchHead returns the head commit of a branch. found is false when the
// branch does not exist.
func (c *ConfigClient) BranchHeadInfo(ctx context.Context, repository, branch string) (string, bool, error) {
	raw, _, err := c.doConfig(ctx, repository, http.MethodGet,
		"/git/ref/heads/"+escapeSegments(branch), nil)
	if err != nil {
		if IsGitHubNotFound(err) {
			return "", false, nil
		}
		return "", false, mapRepoReadError(err, "branch "+branch)
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(raw, &ref); err != nil {
		return "", false, &RecipeReadError{Kind: "fetch_failed", Detail: "decode branch head failed"}
	}
	sha := strings.TrimSpace(ref.Object.SHA)
	if sha == "" {
		return "", false, &RecipeReadError{Kind: "fetch_failed", Detail: "branch has no head sha"}
	}
	return sha, true, nil
}

// BranchHead implements ConfigRepositoryReader and PinGitHub's presence-aware
// branch lookup requires BranchHeadInfo; this method returns the head or a
// not-found error.
func (c *ConfigClient) BranchHead(ctx context.Context, repository, branch string) (string, error) {
	sha, found, err := c.BranchHeadInfo(ctx, repository, branch)
	if err != nil {
		return "", err
	}
	if !found {
		return "", &RecipeReadError{Kind: "recipe_not_found", Detail: "branch " + branch + " was not found"}
	}
	return sha, nil
}

// DefaultBranchHead returns the default branch name and its head commit.
func (c *ConfigClient) DefaultBranchHead(ctx context.Context, repository string) (string, string, error) {
	branch, err := c.DefaultBranch(ctx, repository)
	if err != nil {
		return "", "", err
	}
	sha, found, err := c.BranchHeadInfo(ctx, repository, branch)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", &RecipeReadError{Kind: "fetch_failed", Detail: "default branch head was not found"}
	}
	return branch, sha, nil
}

// ListRecipes lists runtime recipe names under runtimes/ at ref. A missing
// runtimes directory is an empty list. Pins and non-YAML entries are skipped.
func (c *ConfigClient) ListRecipes(ctx context.Context, repository, ref string) ([]string, error) {
	endpoint := "/contents/runtimes"
	if strings.TrimSpace(ref) != "" {
		endpoint += "?ref=" + url.QueryEscape(ref)
	}
	raw, _, err := c.doConfig(ctx, repository, http.MethodGet, endpoint, nil)
	if err != nil {
		if IsGitHubNotFound(err) {
			return []string{}, nil
		}
		if errors.Is(err, ErrAppNotConfigured) {
			return nil, err
		}
		return nil, mapRepoReadError(err, "runtimes directory")
	}
	var entries []githubContents
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "decode runtimes directory failed"}
	}
	names := []string{}
	for _, entry := range entries {
		if entry.Type != "" && entry.Type != "file" {
			continue
		}
		name := strings.TrimSpace(entry.Path)
		if name == "" {
			name = "runtimes/" + entry.Name
		}
		if !strings.HasPrefix(name, "runtimes/") || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		base := strings.TrimSuffix(strings.TrimPrefix(name, "runtimes/"), ".yaml")
		if base == "" || strings.Contains(base, "/") {
			continue
		}
		names = append(names, base)
	}
	sortStrings(names)
	return names, nil
}

// PathExists reports whether a file exists at ref.
func (c *ConfigClient) PathExists(ctx context.Context, repository, ref, path string) (bool, error) {
	endpoint := "/contents/" + escapeSegments(path)
	if strings.TrimSpace(ref) != "" {
		endpoint += "?ref=" + url.QueryEscape(ref)
	}
	_, _, err := c.doConfig(ctx, repository, http.MethodGet, endpoint, nil)
	if err != nil {
		if IsGitHubNotFound(err) {
			return false, nil
		}
		if errors.Is(err, ErrAppNotConfigured) {
			return false, err
		}
		return false, mapRepoReadError(err, path)
	}
	return true, nil
}

// RemoteFile is one file at a ref with its blob sha (needed for updates).
type RemoteFile struct {
	Path    string
	SHA     string
	Content []byte
	Exists  bool
}

// GetFile reads one file at ref. found is false for a missing path.
func (c *ConfigClient) GetFile(ctx context.Context, repository, ref, path string) (RemoteFile, bool, error) {
	endpoint := "/contents/" + escapeSegments(path)
	if strings.TrimSpace(ref) != "" {
		endpoint += "?ref=" + url.QueryEscape(ref)
	}
	raw, _, err := c.doConfig(ctx, repository, http.MethodGet, endpoint, nil)
	if err != nil {
		if IsGitHubNotFound(err) {
			return RemoteFile{Path: path}, false, nil
		}
		if errors.Is(err, ErrAppNotConfigured) {
			return RemoteFile{}, false, err
		}
		return RemoteFile{}, false, mapRepoReadError(err, path)
	}
	var entry githubContents
	if err := json.Unmarshal(raw, &entry); err != nil {
		return RemoteFile{}, false, &RecipeReadError{Kind: "fetch_failed", Detail: "decode file response failed"}
	}
	if entry.Type != "" && entry.Type != "file" {
		return RemoteFile{}, false, &RecipeReadError{Kind: "fetch_failed", Detail: path + " is not a file"}
	}
	content := []byte{}
	if strings.EqualFold(entry.Encoding, "base64") && strings.TrimSpace(entry.Content) != "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(entry.Content, "\n", ""))
		if err != nil {
			return RemoteFile{}, false, &RecipeReadError{Kind: "fetch_failed", Detail: "decode file content failed"}
		}
		content = decoded
	}
	return RemoteFile{Path: path, SHA: entry.SHA, Content: content, Exists: true}, true, nil
}

// CreateBranch creates branch at sha. It never updates an existing ref.
func (c *ConfigClient) CreateBranch(ctx context.Context, repository, branch, sha string) error {
	body, err := json.Marshal(map[string]string{
		"ref": "refs/heads/" + branch,
		"sha": sha,
	})
	if err != nil {
		return err
	}
	_, _, err = c.doConfig(ctx, repository, http.MethodPost, "/git/refs", body)
	return err
}

// PutFile creates or updates one file on a non-default branch. GitHub updates
// an existing file only when sha is its current blob sha.
func (c *ConfigClient) PutFile(ctx context.Context, repository, branch, path, message string, content []byte, sha string) error {
	payload := map[string]string{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  branch,
	}
	if strings.TrimSpace(sha) != "" {
		payload["sha"] = sha
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, _, err = c.doConfig(ctx, repository, http.MethodPut, "/contents/"+escapeSegments(path), body)
	return err
}

// PullRequest is the subset of a GitHub pull request the proposer uses.
type PullRequest struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	Merged  bool   `json:"merged"`
	Head    struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// ListOpenPRs lists open pull requests, bounded to five pages of 100.
func (c *ConfigClient) ListOpenPRs(ctx context.Context, repository string) ([]PullRequest, error) {
	var all []PullRequest
	for page := 1; page <= 5; page++ {
		path := fmt.Sprintf("/pulls?state=open&per_page=100&page=%d", page)
		raw, _, err := c.doConfig(ctx, repository, http.MethodGet, path, nil)
		if err != nil {
			return nil, mapRepoReadError(err, "pull requests")
		}
		var batch []PullRequest
		if err := json.Unmarshal(raw, &batch); err != nil {
			return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "decode pull requests failed"}
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
		if len(all) > 1000 {
			return nil, &RecipeReadError{Kind: "fetch_failed", Detail: "too many open pull requests"}
		}
	}
	return all, nil
}

// CreatePR opens a normal (non-draft) pull request. It never merges, approves
// or requests review.
func (c *ConfigClient) CreatePR(ctx context.Context, repository, title, body, head, base string) (PullRequest, error) {
	payload, err := json.Marshal(struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Draft bool   `json:"draft"`
	}{Title: title, Body: body, Head: head, Base: base, Draft: false})
	if err != nil {
		return PullRequest{}, err
	}
	raw, _, err := c.doConfig(ctx, repository, http.MethodPost, "/pulls", payload)
	if err != nil {
		return PullRequest{}, err
	}
	var pr PullRequest
	if err := json.Unmarshal(raw, &pr); err != nil {
		return PullRequest{}, &RecipeReadError{Kind: "fetch_failed", Detail: "decode created pull request failed"}
	}
	if pr.Number <= 0 {
		return PullRequest{}, &RecipeReadError{Kind: "fetch_failed", Detail: "created pull request has no number"}
	}
	return pr, nil
}

// UpdatePR updates a pull request's title and body.
func (c *ConfigClient) UpdatePR(ctx context.Context, repository string, number int, title, body string) (PullRequest, error) {
	payload, err := json.Marshal(struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}{Title: title, Body: body})
	if err != nil {
		return PullRequest{}, err
	}
	raw, _, err := c.doConfig(ctx, repository, http.MethodPatch,
		fmt.Sprintf("/pulls/%d", number), payload)
	if err != nil {
		return PullRequest{}, err
	}
	var pr PullRequest
	if err := json.Unmarshal(raw, &pr); err != nil {
		return PullRequest{}, &RecipeReadError{Kind: "fetch_failed", Detail: "decode updated pull request failed"}
	}
	return pr, nil
}

// ClosePR closes a pull request without merging it.
func (c *ConfigClient) ClosePR(ctx context.Context, repository string, number int) error {
	body, err := json.Marshal(map[string]string{"state": "closed"})
	if err != nil {
		return err
	}
	_, _, err = c.doConfig(ctx, repository, http.MethodPatch,
		fmt.Sprintf("/pulls/%d", number), body)
	return err
}

// AddLabel adds a label to a pull request. A token without issues permission
// gets a 403/404; the proposer treats the label as best effort.
func (c *ConfigClient) AddLabel(ctx context.Context, repository string, number int, label string) error {
	body, err := json.Marshal(map[string][]string{"labels": {label}})
	if err != nil {
		return err
	}
	_, _, err = c.doConfig(ctx, repository, http.MethodPost,
		fmt.Sprintf("/issues/%d/labels", number), body)
	return err
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// ValidateConfigAppCredentials is kept for callers wiring the App Secret.
var _ = time.Second
