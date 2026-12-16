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
type CheckRunPayload struct {
	Action     string         `json:"action"`
	CheckRun   *CheckRun      `json:"check_run,omitempty"`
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
	CheckConclusion   string
	CheckApp          string
	Text              string
	Sender            Actor
	ReceivedAt        time.Time
	CompletedAt       string
	StartedAt         string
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
	if action != CheckActionCompleted {
		return CheckRunResult{}, fmt.Errorf("%w: action %q", ErrCheckRunIgnored, action)
	}
	if payload.CheckRun == nil {
		return CheckRunResult{}, errors.New("webhook: check_run payload has no check_run")
	}
	run := payload.CheckRun
	if status := strings.ToLower(strings.TrimSpace(run.Status)); status != "" && status != CheckActionCompleted {
		return CheckRunResult{}, fmt.Errorf("%w: status %q", ErrCheckRunIgnored, run.Status)
	}
	if !FailingCheckConclusion(run.Conclusion) {
		return CheckRunResult{}, fmt.Errorf("%w: conclusion %q", ErrCheckRunIgnored, run.Conclusion)
	}
	// A bot, platform-owned account or App can never trigger a coding update.
	// The same exclusion a human review gate uses applies here.
	if !IsHumanExcluding(payload.Sender, excludedLogins...) {
		return CheckRunResult{}, fmt.Errorf("%w: sender %q is not a human", ErrCheckRunIgnored, payload.Sender.Login)
	}
	if selfCheckApp(run.App, excludedLogins) || selfCheckApp(suiteApp(run), excludedLogins) {
		return CheckRunResult{}, fmt.Errorf("%w: check run belongs to a platform or self App", ErrCheckRunIgnored)
	}

	candidate, ok := checkPullRequest(run)
	if !ok {
		return CheckRunResult{}, fmt.Errorf("%w: check_run names no linked pull request", ErrCheckRunIgnored)
	}
	repository := strings.TrimSpace(payload.Repository.FullName)
	if repository == "" {
		repository = strings.TrimSpace(candidate.Base.Repo.FullName)
	}
	if repository == "" {
		repository = strings.TrimSpace(candidate.Head.Repo.FullName)
	}
	if repository == "" {
		return CheckRunResult{}, fmt.Errorf("%w: check_run names no repository", ErrCheckRunIgnored)
	}
	headSHA := strings.TrimSpace(run.HeadSHA)
	if headSHA == "" && run.CheckSuite != nil {
		headSHA = strings.TrimSpace(run.CheckSuite.HeadSHA)
	}
	if headSHA == "" {
		headSHA = strings.TrimSpace(candidate.Head.SHA)
	}
	// A check run for an old commit is stale: a newer push already exists and
	// auto-fixing the old failure would race the current head.
	if candidateHead := strings.TrimSpace(candidate.Head.SHA); candidateHead != "" && headSHA != "" && candidateHead != headSHA {
		return CheckRunResult{}, fmt.Errorf("%w: check head %s differs from pull request head %s", ErrCheckRunIgnored, headSHA, candidateHead)
	}
	headRef := strings.TrimSpace(candidate.Head.Ref)
	if headRef == "" && run.CheckSuite != nil {
		headRef = strings.TrimSpace(run.CheckSuite.HeadBranch)
	}
	runID := RunIDFromBranch(headRef)
	if runID == "" {
		return CheckRunResult{}, fmt.Errorf("%w: head branch %q is not a linked run branch", ErrCheckRunIgnored, headRef)
	}
	appName := ""
	if run.App != nil {
		appName = firstNonEmpty(run.App.Slug, run.App.Name)
	}
	text := ""
	if run.Output != nil {
		text = strings.TrimSpace(strings.Join(nonEmpty(run.Output.Title, run.Output.Summary, run.Output.Text), "\n\n"))
		text = boundRunes(text, 2000)
	}
	pullURL := strings.TrimSpace(candidate.HTMLURL)
	if pullURL == "" {
		pullURL = fmt.Sprintf("https://github.com/%s/pull/%d", repository, candidate.Number)
	}
	return CheckRunResult{
		Provider:          ProviderGitHub,
		Event:             event,
		Action:            action,
		DeliveryID:        delivery,
		Repository:        repository,
		PullRequestNumber: candidate.Number,
		PullRequestURL:    pullURL,
		HeadSHA:           headSHA,
		HeadRef:           headRef,
		RunID:             runID,
		CheckName:         boundRunes(run.Name, 300),
		CheckConclusion:   strings.ToLower(strings.TrimSpace(run.Conclusion)),
		CheckApp:          boundRunes(appName, 200),
		Text:              text,
		Sender:            payload.Sender,
		ReceivedAt:        now.UTC(),
		CompletedAt:       strings.TrimSpace(run.CompletedAt),
		StartedAt:         strings.TrimSpace(run.StartedAt),
	}, nil
}

func checkPullRequest(run *CheckRun) (CheckPullRequest, bool) {
	for _, candidate := range run.PullRequests {
		if candidate.Number > 0 {
			return candidate, true
		}
	}
	if run.CheckSuite != nil {
		for _, candidate := range run.CheckSuite.PullRequests {
			if candidate.Number > 0 {
				return candidate, true
			}
		}
	}
	return CheckPullRequest{}, false
}

func suiteApp(run *CheckRun) *CheckApp {
	if run == nil || run.CheckSuite == nil {
		return nil
	}
	return run.CheckSuite.App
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
		// The platform's own App names start with agentarch (for example
		// agentarch-coding and agentarch-board). None of them may trigger a
		// follow-up from their own checks.
		if strings.HasPrefix(lower, "agentarch") {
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
