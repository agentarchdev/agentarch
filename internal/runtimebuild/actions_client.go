package runtimebuild

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// WorkflowRun is the subset of a GitHub Actions workflow run the builder
// uses.
type WorkflowRun struct {
	ID           int64  `json:"id"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	HTMLURL      string `json:"html_url"`
	DisplayTitle string `json:"display_title"`
	RunAttempt   int    `json:"run_attempt"`
}

// WorkflowJob is the subset of a workflow job the builder uses.
type WorkflowJob struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// WorkflowArtifact is the subset of a workflow artifact the builder uses.
type WorkflowArtifact struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	SizeInBytes        int64  `json:"size_in_bytes"`
	Expired            bool   `json:"expired"`
	ArchiveDownloadURL string `json:"archive_download_url"`
}

// Builder is the build-host seam. The GitHub Actions adapter is the production
// implementation; the in-cluster adapter, if added later, stays additive.
type Builder interface {
	Dispatch(ctx context.Context, build Build) (WorkflowRun, error)
	FindRun(ctx context.Context, buildID string) (WorkflowRun, bool, error)
	GetRun(ctx context.Context, runID int64) (WorkflowRun, error)
	ListJobs(ctx context.Context, runID int64) ([]WorkflowJob, error)
	ListArtifacts(ctx context.Context, runID int64) ([]WorkflowArtifact, error)
	DownloadArtifact(ctx context.Context, artifact WorkflowArtifact, maxBytes int) ([]byte, error)
	GetJobLog(ctx context.Context, jobID int64, maxBytes int) (string, error)
	CancelRun(ctx context.Context, runID int64) error
}

// ActionsClient implements Builder over the GitHub Actions REST API. It uses
// the builder App's platform-repo token and sends no config-repo token,
// platform secret or registry password to the build workflow.
type ActionsClient struct {
	githubClient
	PlatformRepository string
	WorkflowFile       string
	WorkflowRef        string
	// BuildTimeout is the platform-configured effective build timeout passed
	// to the workflow as timeout_minutes.
	BuildTimeout time.Duration
}

// NewActionsClient returns a GitHub Actions builder for one platform
// repository. endpoint empty means api.github.com; httpClient nil means a
// bounded default client.
func NewActionsClient(endpoint string, httpClient *http.Client, tokens TokenSource, platformRepository, workflowFile, workflowRef string) *ActionsClient {
	client := &ActionsClient{
		githubClient: githubClient{
			BaseURL:    endpoint,
			HTTPClient: httpClient,
			Tokens:     tokens,
		},
		PlatformRepository: platformRepository,
		WorkflowFile:       workflowFile,
		WorkflowRef:        workflowRef,
	}
	return client
}

var _ Builder = (*ActionsClient)(nil)

func (c *ActionsClient) platformPath() (string, error) {
	owner, name, ok := splitRepo(c.PlatformRepository)
	if !ok {
		return "", fmt.Errorf("runtimebuild: platform repository %q is not owner/name", c.PlatformRepository)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

func escapeSegments(value string) string {
	parts := strings.Split(value, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func (c *ActionsClient) workflowFile() string {
	file := strings.TrimPrefix(strings.TrimSpace(c.WorkflowFile), ".github/workflows/")
	if file == "" {
		file = DefaultWorkflowFile
	}
	return file
}

func (c *ActionsClient) tokenFunc() func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if c.Tokens == nil {
			return "", fmt.Errorf("%w: builder token source is not configured", ErrAppNotConfigured)
		}
		return c.Tokens.PlatformToken(ctx)
	}
}

// DispatchInputs builds the exact nine workflow inputs. The recipe travels
// as base64 only; no credential is included. timeoutMinutes is bounded to the
// platform maximum so a workflow dispatch can never exceed one hour.
func DispatchInputs(build Build, timeoutMinutes int) map[string]string {
	if timeoutMinutes <= 0 {
		timeoutMinutes = TimeoutMinutes(DefaultBuildTimeout)
	}
	if max := TimeoutMinutes(MaxBuildTimeout); timeoutMinutes > max {
		timeoutMinutes = max
	}
	return map[string]string{
		"build_id":         build.ID,
		"runtime_name":     build.Recipe.Name,
		"recipe_b64":       base64.StdEncoding.EncodeToString([]byte(build.RecipeYAML)),
		"recipe_digest":    build.Recipe.Digest,
		"base_image":       build.Base.Image,
		"base_digest":      build.Base.Digest,
		"platforms":        strings.Join(build.Platforms.Requested, ","),
		"image_repository": build.ImageRepository,
		"timeout_minutes":  strconv.Itoa(timeoutMinutes),
	}
}

// Dispatch triggers the runtime-build workflow for a queued build. GitHub's
// dispatch API accepts ref, inputs and return_run_details; the run title
// runtime-build-<build_id> is set by the workflow's run-name expression.
func (c *ActionsClient) Dispatch(ctx context.Context, build Build) (WorkflowRun, error) {
	base, err := c.platformPath()
	if err != nil {
		return WorkflowRun{}, err
	}
	ref := strings.TrimSpace(c.WorkflowRef)
	if ref == "" {
		ref = DefaultWorkflowRef
	}
	payload := map[string]any{
		"ref":                ref,
		"inputs":             DispatchInputs(build, TimeoutMinutes(c.BuildTimeout)),
		"return_run_details": true,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return WorkflowRun{}, err
	}
	path := base + "/actions/workflows/" + escapeSegments(c.workflowFile()) + "/dispatches"
	raw, _, err := c.do(ctx, c.tokenFunc(), http.MethodPost, path, body)
	if err != nil {
		return WorkflowRun{}, err
	}
	var run WorkflowRun
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &run)
	}
	return run, nil
}

// FindRun locates the dispatched run by its display title. It scans the most
// recent workflow dispatches for the workflow, bounded to 100 runs.
func (c *ActionsClient) FindRun(ctx context.Context, buildID string) (WorkflowRun, bool, error) {
	base, err := c.platformPath()
	if err != nil {
		return WorkflowRun{}, false, err
	}
	path := base + "/actions/workflows/" + escapeSegments(c.workflowFile()) +
		"/runs?event=workflow_dispatch&per_page=100"
	raw, _, err := c.do(ctx, c.tokenFunc(), http.MethodGet, path, nil)
	if err != nil {
		return WorkflowRun{}, false, err
	}
	var payload struct {
		WorkflowRuns []WorkflowRun `json:"workflow_runs"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return WorkflowRun{}, false, fmt.Errorf("runtimebuild: decode workflow runs: %w", err)
	}
	title := RunTitle(buildID)
	for _, run := range payload.WorkflowRuns {
		if strings.TrimSpace(run.DisplayTitle) == title {
			return run, true, nil
		}
	}
	return WorkflowRun{}, false, nil
}

// RunTitle is the run-name the workflow sets for a build.
func RunTitle(buildID string) string { return "runtime-build-" + buildID }

// GetRun reads one workflow run.
func (c *ActionsClient) GetRun(ctx context.Context, runID int64) (WorkflowRun, error) {
	base, err := c.platformPath()
	if err != nil {
		return WorkflowRun{}, err
	}
	path := base + "/actions/runs/" + jsonNumber(runID)
	raw, _, err := c.do(ctx, c.tokenFunc(), http.MethodGet, path, nil)
	if err != nil {
		return WorkflowRun{}, err
	}
	var run WorkflowRun
	if err := json.Unmarshal(raw, &run); err != nil {
		return WorkflowRun{}, fmt.Errorf("runtimebuild: decode workflow run: %w", err)
	}
	return run, nil
}

// ListJobs lists the jobs of a workflow run.
func (c *ActionsClient) ListJobs(ctx context.Context, runID int64) ([]WorkflowJob, error) {
	base, err := c.platformPath()
	if err != nil {
		return nil, err
	}
	path := base + "/actions/runs/" + jsonNumber(runID) + "/jobs?per_page=100"
	raw, _, err := c.do(ctx, c.tokenFunc(), http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Jobs []WorkflowJob `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("runtimebuild: decode workflow jobs: %w", err)
	}
	return payload.Jobs, nil
}

// ListArtifacts lists the artifacts of a workflow run.
func (c *ActionsClient) ListArtifacts(ctx context.Context, runID int64) ([]WorkflowArtifact, error) {
	base, err := c.platformPath()
	if err != nil {
		return nil, err
	}
	path := base + "/actions/runs/" + jsonNumber(runID) + "/artifacts?per_page=100"
	raw, _, err := c.do(ctx, c.tokenFunc(), http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Artifacts []WorkflowArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("runtimebuild: decode workflow artifacts: %w", err)
	}
	return payload.Artifacts, nil
}

// DownloadArtifact downloads the zip archive of one artifact.
func (c *ActionsClient) DownloadArtifact(ctx context.Context, artifact WorkflowArtifact, maxBytes int) ([]byte, error) {
	base, err := c.platformPath()
	if err != nil {
		return nil, err
	}
	target := strings.TrimSpace(artifact.ArchiveDownloadURL)
	if target == "" {
		target = c.baseURL() + base + "/actions/artifacts/" + jsonNumber(artifact.ID) + "/zip"
	}
	return c.download(ctx, c.tokenFunc(), target, maxBytes)
}

// GetJobLog downloads one job's log, redirected to storage by GitHub, and
// returns it bounded. The caller scrubs and truncates before storing.
func (c *ActionsClient) GetJobLog(ctx context.Context, jobID int64, maxBytes int) (string, error) {
	base, err := c.platformPath()
	if err != nil {
		return "", err
	}
	if maxBytes <= 0 {
		maxBytes = MaxLogText
	}
	path := base + "/actions/jobs/" + jsonNumber(jobID) + "/logs"
	raw, err := c.download(ctx, c.tokenFunc(), path, maxBytes)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// CancelRun asks GitHub to cancel a workflow run.
func (c *ActionsClient) CancelRun(ctx context.Context, runID int64) error {
	base, err := c.platformPath()
	if err != nil {
		return err
	}
	path := base + "/actions/runs/" + jsonNumber(runID) + "/cancel"
	_, _, err = c.do(ctx, c.tokenFunc(), http.MethodPost, path, []byte("{}"))
	return err
}

func jsonNumber(value int64) string {
	return fmt.Sprintf("%d", value)
}

// ClassifyDispatchError maps a dispatch error to the bounded dispatch
// failure reason.
func ClassifyDispatchError(err error) (reason, message string) {
	if err == nil {
		return "", ""
	}
	if errors.Is(err, ErrAppNotConfigured) {
		return "app_not_configured", Scrub(err.Error())
	}
	switch GitHubStatus(err) {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "dispatch_unauthorized", Scrub(err.Error())
	case http.StatusNotFound:
		return "workflow_not_found", Scrub(err.Error())
	}
	return "workflow_dispatch_failed", Scrub(err.Error())
}

// RunFinished reports whether a workflow run reached a terminal status.
func RunFinished(run WorkflowRun) bool {
	return strings.EqualFold(run.Status, "completed")
}

// RunSucceeded reports whether a finished run concluded in success.
func RunSucceeded(run WorkflowRun) bool {
	return RunFinished(run) && strings.EqualFold(run.Conclusion, "success")
}

// RunDurationElapsed reports whether a dispatched run exceeded the build
// timeout, measured from dispatch_started_at.
func RunDurationElapsed(startedAt time.Time, now time.Time, timeout time.Duration) bool {
	if startedAt.IsZero() || timeout <= 0 {
		return false
	}
	return now.Sub(startedAt) > timeout
}
