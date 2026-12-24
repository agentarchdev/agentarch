package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// EventCheckRun is the GitHub check_run webhook event. Only a completed,
// failing check run that GitHub links to a pull request can ask a card for a
// bounded follow-up.
const EventCheckRun = "check_run"

const (
	CheckActionCompleted = "completed"

	checkActionCreated     = "created"
	checkActionRequested   = "requested"
	checkActionRerequested = "rerequested"

	checkStatusCompleted = "completed"

	checkConclusionFailure        = "failure"
	checkConclusionTimedOut       = "timed_out"
	checkConclusionCancelled      = "cancelled"
	checkConclusionActionRequired = "action_required"
	checkConclusionStartupFailure = "startup_failure"
)

var (
	// ErrNotCheckRunEvent reports a delivery for another event.
	ErrNotCheckRunEvent = errors.New("webhook: not a check_run event")
	// ErrCheckRunIgnored reports a check_run the platform accepts without
	// acting on.
	ErrCheckRunIgnored = errors.New("webhook: check_run ignored")
)

// CheckApp is the GitHub App that produced a check run or suite.
type CheckApp struct {
	ID    int64  `json:"id,omitempty"`
	Slug  string `json:"slug,omitempty"`
	Name  string `json:"name,omitempty"`
	Owner *Actor `json:"owner,omitempty"`
}

// CheckPullRequest links a check run or suite to a pull request.
type CheckPullRequest struct {
	Number  int     `json:"number"`
	HTMLURL string  `json:"html_url,omitempty"`
	Head    PullRef `json:"head"`
	Base    PullRef `json:"base,omitempty"`
}

// CheckOutput is the check run's bounded display output.
type CheckOutput struct {
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
	Text    string `json:"text,omitempty"`
}

// CheckRun is the subset of GitHub's check_run object the platform reads.
type CheckRun struct {
	ID           int64              `json:"id"`
	Name         string             `json:"name"`
	HeadSHA      string             `json:"head_sha"`
	Status       string             `json:"status"`
	Conclusion   string             `json:"conclusion"`
	HTMLURL      string             `json:"html_url,omitempty"`
	DetailsURL   string             `json:"details_url,omitempty"`
	StartedAt    string             `json:"started_at,omitempty"`
	CompletedAt  string             `json:"completed_at,omitempty"`
	App          *CheckApp          `json:"app,omitempty"`
	Output       *CheckOutput       `json:"output,omitempty"`
	PullRequests []CheckPullRequest `json:"pull_requests,omitempty"`
	CheckSuite   *CheckSuite        `json:"check_suite,omitempty"`
}

// CheckSuite is the subset of GitHub's check_suite object read for a pull
// request link when the check run itself names none.
type CheckSuite struct {
	ID           int64              `json:"id"`
	HeadSHA      string             `json:"head_sha,omitempty"`
	HeadBranch   string             `json:"head_branch,omitempty"`
	Conclusion   string             `json:"conclusion,omitempty"`
	App          *CheckApp          `json:"app,omitempty"`
	PullRequests []CheckPullRequest `json:"pull_requests,omitempty"`
}

// CheckRunPayload is the subset of a check_run delivery the platform reads.
// The top-level check_suite is present in GitHub's delivery payload even when
// check_run.check_suite is absent, and is the fallback source of the linked
// branch and pull requests when check_run.pull_requests is empty.
type CheckRunPayload struct {
	Action     string         `json:"action"`
	CheckRun   *CheckRun      `json:"check_run,omitempty"`
	CheckSuite *CheckSuite    `json:"check_suite,omitempty"`
	Repository PullRepository `json:"repository,omitempty"`
	Sender     Actor          `json:"sender"`
}

// CheckRunResult is one decoded and filtered check_run delivery. It carries
// only bounded facts and never a token or arbitrary payload.
type CheckRunResult struct {
	Provider          string
	Event             string
	Action            string
	DeliveryID        string
	Repository        string
	PullRequestNumber int
	PullRequestURL    string
	HeadSHA           string
	HeadRef           string
	RunID             string
	CheckName         string
	// Status is the normalized check_run status: completed, queued,
	// in_progress, or another provider value. Completed is true only when a
	// completed check run has a conclusion; Failing is true only for a
	// completed failed/timed-out/cancelled/action-required/startup-failure
	// conclusion, which is what asks the card for an automatic follow-up.
	Status    string
	Completed bool
	Failing   bool
	// CheckConclusion is the normalized completed conclusion, empty while the
	// check is pending.
	CheckConclusion   string
	CheckApp          string
	CheckAppID        int64
	CheckAppSlug      string
	CheckAppName      string
	CheckSuiteApp     string
	CheckSuiteAppID   int64
	CheckSuiteAppSlug string
	CheckSuiteAppName string
	Text              string
	Sender            Actor
	ReceivedAt        time.Time
	CompletedAt       string
	StartedAt         string
	// PullRequestMissing is set when neither check_run.pull_requests nor
	// check_suite.pull_requests named a pull request. Repository, HeadSHA,
	// HeadRef and RunID are already validated; the webhook handler routes the
	// feedback with PullRequestNumber 0 and the card workflow activity resolves
	// the one open same-repository pull request for that managed branch and
	// head commit with a bounded read-only lookup.
	PullRequestMissing bool
}

// DecisionTime is the check run's own completion timestamp, falling back to
// its start time and then epoch so a redelivery keeps the same ledger digest.
func (r CheckRunResult) DecisionTime() time.Time {
	for _, raw := range []string{r.CompletedAt, r.StartedAt} {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil && !parsed.IsZero() {
			return parsed.UTC()
		}
	}
	return time.Unix(0, 0).UTC()
}

// ObservationTime is the timestamp a check status row should carry. It uses
// the run's own times first and falls back to the delivery receive time so a
// pending observation still has a real ordering value.
func (r CheckRunResult) ObservationTime() time.Time {
	for _, raw := range []string{r.CompletedAt, r.StartedAt} {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil && !parsed.IsZero() {
			return parsed.UTC()
		}
	}
	if !r.ReceivedAt.IsZero() {
		return r.ReceivedAt.UTC()
	}
	return time.Now().UTC()
}

// FailingCheckConclusion reports whether a completed check conclusion is one
// the platform treats as failing.
func FailingCheckConclusion(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case checkConclusionFailure, checkConclusionTimedOut, checkConclusionCancelled,
		checkConclusionActionRequired, checkConclusionStartupFailure:
		return true
	default:
		return false
	}
}

type repositoryIdentity struct {
	fullName string
	id       int64
	url      string
}

func pullRepositoryIdentity(repo PullRepository) repositoryIdentity {
	return repositoryIdentity{
		fullName: strings.TrimSpace(repo.FullName),
		id:       repo.ID,
		url:      strings.TrimRight(strings.TrimSpace(repo.URL), "/"),
	}
}

func (id repositoryIdentity) present() bool {
	return id.fullName != "" || id.id != 0 || id.url != ""
}

// checkPullRequestRepositoryIdentity verifies one side of the pull request
// against the top-level payload repository. GitHub omits full_name from the
// pull request's nested head/base repositories on real App deliveries, while
// the nested objects and the top-level repository share numeric id and url.
// Every identity signal both objects carry must agree, and at least one signal
// must be present on both sides; a missing repo or an unshared identity is a
// fork or malformed link and stays ignored.
func checkPullRequestRepositoryIdentity(side string, candidate, repository PullRepository, repositoryName string) error {
	got := pullRepositoryIdentity(candidate)
	want := pullRepositoryIdentity(repository)
	if !got.present() {
		return fmt.Errorf("%w: pull request %s repository is missing", ErrCheckRunIgnored, side)
	}
	compared := false
	if got.fullName != "" && want.fullName != "" {
		compared = true
		if !strings.EqualFold(got.fullName, want.fullName) {
			return fmt.Errorf("%w: pull request %s repository %s is not %s", ErrCheckRunIgnored, side, got.fullName, want.fullName)
		}
	}
	if got.id != 0 && want.id != 0 {
		compared = true
		if got.id != want.id {
			return fmt.Errorf("%w: pull request %s repository id %d is not %d", ErrCheckRunIgnored, side, got.id, want.id)
		}
	}
	if got.url != "" && want.url != "" {
		compared = true
		if !strings.EqualFold(got.url, want.url) {
			return fmt.Errorf("%w: pull request %s repository url %s is not %s", ErrCheckRunIgnored, side, got.url, want.url)
		}
	}
	if !compared {
		return fmt.Errorf("%w: pull request %s repository shares no identity signal with %s", ErrCheckRunIgnored, side, repositoryName)
	}
	return nil
}

// DecodeCheckRun reads one check_run delivery and resolves its pull-request
// link. The event header is passed in because GitHub does not repeat it in the
// body. A malformed payload is an error; a check the platform accepts without
// acting on returns ErrCheckRunIgnored, which the handler answers 202.
func DecodeCheckRun(event, deliveryID string, body []byte, now time.Time, excludedLogins ...string) (CheckRunResult, error) {
	event = strings.TrimSpace(event)
	delivery := strings.TrimSpace(deliveryID)
	if event != EventCheckRun {
		return CheckRunResult{}, fmt.Errorf("%w: %q", ErrNotCheckRunEvent, event)
	}
	if delivery == "" {
		return CheckRunResult{}, errors.New("webhook: delivery id is required")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return CheckRunResult{}, errors.New("webhook: check_run payload is empty")
	}
	var payload CheckRunPayload
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&payload); err != nil {
		return CheckRunResult{}, fmt.Errorf("webhook: decode check_run payload: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return CheckRunResult{}, errors.New("webhook: check_run payload must contain exactly one JSON object")
	}
	action := strings.TrimSpace(payload.Action)
	if action == "" {
		return CheckRunResult{}, errors.New("webhook: check_run payload has no action")
	}
	switch action {
	case CheckActionCompleted, checkActionCreated, checkActionRequested, checkActionRerequested:
	default:
		return CheckRunResult{}, fmt.Errorf("%w: action %q", ErrCheckRunIgnored, action)
	}
	if payload.CheckRun == nil {
		return CheckRunResult{}, errors.New("webhook: check_run payload has no check_run")
	}
	run := payload.CheckRun
	status := strings.ToLower(strings.TrimSpace(run.Status))
	completed := action == CheckActionCompleted
	if completed {
		if status != "" && status != checkStatusCompleted {
			return CheckRunResult{}, fmt.Errorf("%w: status %q", ErrCheckRunIgnored, run.Status)
		}
		status = checkStatusCompleted
	} else if status == "" || status == checkStatusCompleted {
		status = "queued"
	}
	conclusion := ""
	if completed {
		conclusion = strings.ToLower(strings.TrimSpace(run.Conclusion))
		if conclusion == "" {
			return CheckRunResult{}, fmt.Errorf("%w: conclusion %q", ErrCheckRunIgnored, run.Conclusion)
		}
	}
	suite := effectiveSuite(run, payload.CheckSuite)
	if selfCheckApp(run.App, excludedLogins) || (suite != nil && selfCheckApp(suite.App, excludedLogins)) {
		return CheckRunResult{}, fmt.Errorf("%w: check run belongs to a platform or self App", ErrCheckRunIgnored)
	}
	// A check_run is not a human review: GitHub's own Actions checks report
	// sender agentarch-coding[bot] (or github-actions[bot]), and quality CI
	// systems report another Bot. The trusted boundary is the platform's own
	// check Apps above; the sender identity is recorded, not treated as a
	// human-only gate.

	candidate, hasCandidate := checkPullRequest(run, suite)
	repository := strings.TrimSpace(payload.Repository.FullName)
	if hasCandidate {
		baseRepo := strings.TrimSpace(candidate.Base.Repo.FullName)
		headRepo := strings.TrimSpace(candidate.Head.Repo.FullName)
		if repository == "" {
			repository = baseRepo
		}
		if repository == "" {
			repository = headRepo
		}
		if repository == "" {
			return CheckRunResult{}, fmt.Errorf("%w: check_run names no repository", ErrCheckRunIgnored)
		}
		if err := checkPullRequestRepositoryIdentity("head", candidate.Head.Repo, payload.Repository, repository); err != nil {
			return CheckRunResult{}, err
		}
		if pullRepositoryIdentity(candidate.Base.Repo).present() {
			if err := checkPullRequestRepositoryIdentity("base", candidate.Base.Repo, payload.Repository, repository); err != nil {
				return CheckRunResult{}, err
			}
		}
	}
	if repository == "" {
		return CheckRunResult{}, fmt.Errorf("%w: check_run names no repository", ErrCheckRunIgnored)
	}
	headSHA := strings.TrimSpace(run.HeadSHA)
	if headSHA == "" && suite != nil {
		headSHA = strings.TrimSpace(suite.HeadSHA)
	}
	if hasCandidate && headSHA == "" {
		headSHA = strings.TrimSpace(candidate.Head.SHA)
	}
	headRef := ""
	if hasCandidate {
		headRef = strings.TrimSpace(candidate.Head.Ref)
	}
	if headRef == "" && suite != nil {
		headRef = strings.TrimSpace(suite.HeadBranch)
	}
	if !hasCandidate {
		// check_run.pull_requests and check_suite.pull_requests are both
		// allowed to be empty on App-token branch and draft pull requests.
		// The managed branch and head commit still identify the linked run;
		// the card workflow activity resolves the open same-repository pull
		// request with a bounded read-only lookup before trusting the link.
		if headSHA == "" || headRef == "" {
			return CheckRunResult{}, fmt.Errorf("%w: check_run names no linked pull request and no managed head branch", ErrCheckRunIgnored)
		}
	}
	if hasCandidate {
		// A check run for an old commit is stale: a newer push already exists
		// and auto-fixing the old failure would race the current head.
		if candidateHead := strings.TrimSpace(candidate.Head.SHA); candidateHead != "" && headSHA != "" && candidateHead != headSHA {
			return CheckRunResult{}, fmt.Errorf("%w: check head %s differs from pull request head %s", ErrCheckRunIgnored, headSHA, candidateHead)
		}
	}
	if headSHA == "" {
		return CheckRunResult{}, fmt.Errorf("%w: check_run names no head commit", ErrCheckRunIgnored)
	}
	runID := RunIDFromBranch(headRef)
	if runID == "" {
		return CheckRunResult{}, fmt.Errorf("%w: head branch %q is not a linked run branch", ErrCheckRunIgnored, headRef)
	}
	result := CheckRunResult{
		Provider:           ProviderGitHub,
		Event:              event,
		Action:             action,
		DeliveryID:         delivery,
		Repository:         repository,
		HeadSHA:            headSHA,
		HeadRef:            headRef,
		RunID:              runID,
		CheckName:          boundRunes(run.Name, 300),
		Status:             status,
		Completed:          completed,
		Failing:            completed && FailingCheckConclusion(conclusion),
		CheckConclusion:    conclusion,
		Sender:             payload.Sender,
		ReceivedAt:         now.UTC(),
		CompletedAt:        strings.TrimSpace(run.CompletedAt),
		StartedAt:          strings.TrimSpace(run.StartedAt),
		PullRequestMissing: !hasCandidate,
	}
	if run.App != nil {
		result.CheckAppID = run.App.ID
		result.CheckAppSlug = boundRunes(run.App.Slug, 200)
		result.CheckAppName = boundRunes(run.App.Name, 200)
		result.CheckApp = boundRunes(firstNonEmpty(run.App.Slug, run.App.Name), 200)
	} else if app := firstApp(run.App, suiteAppValue(suite)); app != nil {
		result.CheckAppID = app.ID
		result.CheckAppSlug = boundRunes(app.Slug, 200)
		result.CheckAppName = boundRunes(app.Name, 200)
		result.CheckApp = boundRunes(firstNonEmpty(app.Slug, app.Name), 200)
	}
	if suite != nil && suite.App != nil {
		result.CheckSuiteAppID = suite.App.ID
		result.CheckSuiteAppSlug = boundRunes(suite.App.Slug, 200)
		result.CheckSuiteAppName = boundRunes(suite.App.Name, 200)
		result.CheckSuiteApp = boundRunes(firstNonEmpty(suite.App.Slug, suite.App.Name), 200)
	}
	if run.Output != nil {
		text := strings.TrimSpace(strings.Join(nonEmpty(run.Output.Title, run.Output.Summary, run.Output.Text), "\n\n"))
		result.Text = boundRunes(text, 2000)
	}
	if hasCandidate {
		result.PullRequestNumber = candidate.Number
		pullURL := strings.TrimSpace(candidate.HTMLURL)
		if pullURL == "" {
			pullURL = fmt.Sprintf("https://github.com/%s/pull/%d", repository, candidate.Number)
		}
		result.PullRequestURL = pullURL
	}
	return result, nil
}

func effectiveSuite(run *CheckRun, top *CheckSuite) *CheckSuite {
	if run == nil {
		return top
	}
	nested := run.CheckSuite
	if nested == nil {
		return top
	}
	if top == nil {
		return nested
	}
	merged := *nested
	if merged.HeadSHA == "" {
		merged.HeadSHA = top.HeadSHA
	}
	if merged.HeadBranch == "" {
		merged.HeadBranch = top.HeadBranch
	}
	if merged.App == nil {
		merged.App = top.App
	}
	if len(merged.PullRequests) == 0 {
		merged.PullRequests = top.PullRequests
	}
	return &merged
}

func firstApp(apps ...*CheckApp) *CheckApp {
	for _, app := range apps {
		if app != nil {
			return app
		}
	}
	return nil
}

func suiteAppValue(suite *CheckSuite) *CheckApp {
	if suite == nil {
		return nil
	}
	return suite.App
}

func checkPullRequest(run *CheckRun, suite *CheckSuite) (CheckPullRequest, bool) {
	for _, candidate := range run.PullRequests {
		if candidate.Number > 0 {
			return candidate, true
		}
	}
	if suite != nil {
		for _, candidate := range suite.PullRequests {
			if candidate.Number > 0 {
				return candidate, true
			}
		}
	}
	return CheckPullRequest{}, false
}

func selfCheckApp(app *CheckApp, excludedLogins []string) bool {
	if app == nil {
		return false
	}
	for _, value := range []string{app.Slug, app.Name} {
		lower := strings.ToLower(strings.TrimSpace(value))
		if lower == "" {
			continue
		}
		// Match the platform's known Apps exactly. A broad prefix match would
		// also drop a separate CI App whose slug happened to start with
		// agentarch.
		switch lower {
		case "agentarch", "agentarch-coding", "agentarch-board":
			return true
		}
		for _, login := range excludedLogins {
			excluded := strings.ToLower(strings.TrimSpace(login))
			excluded = strings.TrimSuffix(excluded, "[bot]")
			if excluded != "" && (lower == excluded || strings.TrimSuffix(lower, "[bot]") == excluded) {
				return true
			}
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func boundRunes(value string, max int) string {
	value = strings.TrimSpace(value)
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:max])) + "…"
}

// RunIDFromBranch extracts the run id from a server-generated run branch.
func RunIDFromBranch(ref string) string {
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, runIDBranchPrefix) {
		return ""
	}
	id := strings.TrimSpace(strings.TrimPrefix(ref, runIDBranchPrefix))
	if !validRunID(id) || strings.Contains(id, "..") || strings.HasSuffix(id, ".lock") {
		return ""
	}
	return id
}
