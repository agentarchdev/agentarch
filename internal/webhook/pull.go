package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// Pull-request events the lesson loop acts on. A board hook and a pull hook
// have separate secrets and routes; the constants here name the deliveries
// the pull route understands.
const (
	EventPullRequest       = "pull_request"
	EventPullRequestReview = "pull_request_review"

	PullActionSubmitted = "submitted"
	PullActionDismissed = "dismissed"
	PullActionClosed    = "closed"

	ReviewStateChangesRequested = "CHANGES_REQUESTED"
	ReviewStateCommented        = "COMMENTED"
	ReviewStateApproved         = "APPROVED"
	ReviewStateDismissed        = "DISMISSED"
)

// PullKind is the trigger a pull-request delivery represents.
type PullKind string

const (
	PullReviewChangesRequested PullKind = "review_changes_requested"
	PullReviewDismissed        PullKind = "review_dismissed"
	PullClosedUnmerged         PullKind = "pr_closed_unmerged"
	PullMerged                 PullKind = "pr_merged"
)

// Dispositions recorded on a rejection signal. They mirror rejection.Signal's
// bounded disposition vocabulary; the webhook package does not import the
// record store.
const (
	DispositionReviewChangesRequested = "review_changes_requested"
	DispositionPRClosedUnmerged       = "pr_closed_unmerged"
	DispositionReviewDismissed        = "review_dismissed"
	DispositionPRMerged               = "pr_merged"
	DispositionStale                  = "stale"
)

var (
	// ErrNotPullEvent reports a delivery for an event the pull route does not
	// handle. The handler acknowledges it without work.
	ErrNotPullEvent = errors.New("webhook: not a pull request event")
	// ErrPullIgnored reports a known pull event whose action the platform
	// does not act on. Like ErrNotAColumnChange it is acknowledged, not failed.
	ErrPullIgnored = errors.New("webhook: pull request event ignored")
)

// Actor is a GitHub account as a payload names it.
type Actor struct {
	Login string `json:"login"`
	Type  string `json:"type"`
	ID    int64  `json:"id,omitempty"`
}

// IsHuman reports whether an actor is a person rather than a GitHub App bot,
// an organization or a mannequin. GitHub gives an App's bot user type "Bot";
// the [bot] login suffix is also rejected as a belt-and-suspenders check for
// hand-written payloads that mislabel one.
func IsHuman(actor Actor) bool { return IsHumanExcluding(actor) }

// IsHumanExcluding is IsHuman plus an optional list of platform-owned logins
// the caller must never treat as reviewers.
func IsHumanExcluding(actor Actor, excluded ...string) bool {
	login := strings.TrimSpace(actor.Login)
	if login == "" || strings.TrimSpace(actor.Type) != "User" {
		return false
	}
	lower := strings.ToLower(login)
	if strings.HasSuffix(lower, "[bot]") || strings.HasSuffix(lower, "-bot") {
		return false
	}
	for _, name := range excluded {
		if strings.EqualFold(strings.TrimSpace(name), login) {
			return false
		}
	}
	return true
}

// Human is an alias for IsHuman kept for callers that read it as a predicate.
func Human(actor Actor) bool { return IsHuman(actor) }

// SameRepositoryHead reports whether a pull request head repository is the
// same repository as its base. A fork head, or a payload that omits the head
// repository, is never the linked run's branch: the same branch name in a fork
// must not join the run or trigger a follow-up.
func SameRepositoryHead(baseRepository, headRepository string) bool {
	base := strings.TrimSpace(baseRepository)
	head := strings.TrimSpace(headRepository)
	return base != "" && head != "" && strings.EqualFold(base, head)
}

// PullRepository is the subset of a repository object the join reads.
type PullRepository struct {
	FullName string `json:"full_name"`
	Name     string `json:"name,omitempty"`
	ID       int64  `json:"id,omitempty"`
	URL      string `json:"url,omitempty"`
	Owner    Actor  `json:"owner,omitempty"`
}

// PullRef is one side of a pull request (head or base).
type PullRef struct {
	Ref  string         `json:"ref"`
	SHA  string         `json:"sha"`
	Repo PullRepository `json:"repo,omitempty"`
}

// PullRequest is the subset of GitHub's pull_request object the platform
// reads. Unknown fields are intentionally ignored: GitHub adds fields to this
// object regularly and a webhook must not fail on an unrelated addition.
type PullRequest struct {
	Number    int     `json:"number"`
	Title     string  `json:"title,omitempty"`
	HTMLURL   string  `json:"html_url"`
	URL       string  `json:"url,omitempty"`
	Body      string  `json:"body"`
	State     string  `json:"state,omitempty"`
	Merged    bool    `json:"merged"`
	MergedAt  *string `json:"merged_at"`
	UpdatedAt string  `json:"updated_at,omitempty"`
	ClosedAt  string  `json:"closed_at,omitempty"`
	User      Actor   `json:"user,omitempty"`
	Head      PullRef `json:"head"`
	Base      PullRef `json:"base"`
}

// IsMerged reports whether the payload says the pull request was merged. A
// close counts only when both merged is false and merged_at is null/empty.
func (p PullRequest) IsMerged() bool {
	return p.Merged || (p.MergedAt != nil && strings.TrimSpace(*p.MergedAt) != "")
}

// Review is the subset of a pull_request_review object the platform reads.
type Review struct {
	ID          int64  `json:"id"`
	State       string `json:"state"`
	CommitID    string `json:"commit_id"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	SubmittedAt string `json:"submitted_at"`
	User        Actor  `json:"user"`
}

// PullPayload is the subset of a pull_request or pull_request_review delivery
// the platform reads.
type PullPayload struct {
	Action      string         `json:"action"`
	Review      *Review        `json:"review,omitempty"`
	PullRequest *PullRequest   `json:"pull_request"`
	Repository  PullRepository `json:"repository,omitempty"`
	Sender      Actor          `json:"sender"`
}

// PullResult is one decoded pull-request delivery. DecodePull fills it before
// classification, so a caller can inspect the raw facts even when the event is
// ignored. It never carries a token or a body outside the reviewed pull
// request and review fields.
type PullResult struct {
	Provider    string
	Event       string
	Action      string
	DeliveryID  string
	Repository  string
	TopRepo     string
	PullRequest PullRequest
	Review      *Review
	Sender      Actor
	Reviewer    Actor
	ReceivedAt  time.Time
}

// DecisionTime is the event's own timestamp for the decision ledger. A
// redelivery carries the same payload, so this is the same instant every time
// and the deterministic ledger id keeps the same digest. The handler's receive
// time is deliberately not used: it changes on every redelivery.
func (r PullResult) DecisionTime() time.Time {
	var raw string
	if r.Review != nil {
		raw = r.Review.SubmittedAt
	}
	if strings.TrimSpace(raw) == "" {
		raw = r.PullRequest.ClosedAt
	}
	if strings.TrimSpace(raw) == "" {
		raw = r.PullRequest.UpdatedAt
	}
	if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil && !parsed.IsZero() {
		return parsed.UTC()
	}
	// A payload without a usable timestamp still needs a deterministic,
	// non-zero time: epoch keeps every redelivery identical.
	return time.Unix(0, 0).UTC()
}

// PullClassification is what the platform should do with a decoded event.
// Ignored is a machine reason for an accepted no-op; Stale marks a
// changes-requested review targeting an old commit; Eligible reports whether
// the event starts a lesson workflow once the run join succeeds.
type PullClassification struct {
	Kind          PullKind
	Disposition   string
	Stale         bool
	Ignored       string
	IgnoredDetail string
}

// Eligible reports whether this event should join a run and start work.
func (c PullClassification) Eligible() bool {
	return c.Kind != "" && c.Ignored == "" && !c.Stale
}

// DecodePull reads one pull-request delivery. The event header is passed in
// because GitHub does not repeat it in the body. A malformed payload is an
// error; an event or action the platform does not act on returns a sentinel
// the handler acknowledges as accepted-and-ignored.
func DecodePull(event, deliveryID string, body []byte, now time.Time) (PullResult, error) {
	event = strings.TrimSpace(event)
	delivery := strings.TrimSpace(deliveryID)
	if event != EventPullRequest && event != EventPullRequestReview {
		return PullResult{}, fmt.Errorf("%w: %q", ErrNotPullEvent, event)
	}
	if delivery == "" {
		return PullResult{}, errors.New("webhook: delivery id is required")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return PullResult{}, errors.New("webhook: pull request payload is empty")
	}
	var payload PullPayload
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&payload); err != nil {
		return PullResult{}, fmt.Errorf("webhook: decode pull request payload: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return PullResult{}, errors.New("webhook: pull request payload must contain exactly one JSON object")
	}
	action := strings.TrimSpace(payload.Action)
	if action == "" {
		return PullResult{}, errors.New("webhook: pull request payload has no action")
	}
	switch event {
	case EventPullRequestReview:
		if action != PullActionSubmitted && action != PullActionDismissed {
			return PullResult{}, fmt.Errorf("%w: action %q", ErrPullIgnored, action)
		}
	case EventPullRequest:
		if action != PullActionClosed {
			return PullResult{}, fmt.Errorf("%w: action %q", ErrPullIgnored, action)
		}
	}
	if payload.PullRequest == nil {
		return PullResult{}, errors.New("webhook: pull request payload has no pull_request")
	}
	pull := *payload.PullRequest
	if pull.Number <= 0 {
		return PullResult{}, errors.New("webhook: pull_request has no number")
	}
	repository := strings.TrimSpace(pull.Base.Repo.FullName)
	if repository == "" {
		repository = strings.TrimSpace(payload.Repository.FullName)
	}
	if repository == "" {
		return PullResult{}, errors.New("webhook: pull request names no repository")
	}
	result := PullResult{
		Provider:    ProviderGitHub,
		Event:       event,
		Action:      action,
		DeliveryID:  delivery,
		Repository:  repository,
		TopRepo:     strings.TrimSpace(payload.Repository.FullName),
		PullRequest: pull,
		Sender:      payload.Sender,
		Reviewer:    payload.Sender,
		ReceivedAt:  now.UTC(),
	}
	if event == EventPullRequestReview {
		if payload.Review == nil {
			return PullResult{}, errors.New("webhook: pull_request_review has no review")
		}
		review := *payload.Review
		if review.ID <= 0 {
			return PullResult{}, errors.New("webhook: review has no id")
		}
		if action == PullActionSubmitted && strings.TrimSpace(review.State) == "" {
			return PullResult{}, errors.New("webhook: review has no state")
		}
		result.Review = &review
		// A submitted review is attributed to its author. A dismissal is
		// attributed to the human sender who dismissed it, which may be a
		// different person from the review author.
		if action == PullActionSubmitted {
			result.Reviewer = review.User
		}
	}
	return result, nil
}

// ClassifyPull decides what a decoded event means. It checks the review state
// or merge state, the human actor, and for a submitted changes-requested
// review whether it targets the current head. A stale review is not ignored:
// the handler joins the run first so the durable signal can name the run and
// record disposition "stale".
func ClassifyPull(result PullResult, excludedLogins ...string) PullClassification {
	var c PullClassification
	switch result.Event {
	case EventPullRequestReview:
		if result.Review == nil || result.PullRequest.Number <= 0 {
			c.Ignored = "malformed"
			c.IgnoredDetail = "review event has no pull request or review"
			return c
		}
		switch result.Action {
		case PullActionDismissed:
			if !IsHumanExcluding(result.Sender, excludedLogins...) {
				c.Ignored = "bot_actor"
				c.IgnoredDetail = fmt.Sprintf("sender %q is not a human", result.Sender.Login)
				return c
			}
			c.Kind = PullReviewDismissed
			c.Disposition = DispositionReviewDismissed
			return c
		case PullActionSubmitted:
			if result.Review.State != ReviewStateChangesRequested {
				c.Ignored = "review_state"
				c.IgnoredDetail = fmt.Sprintf("review state %q is not %s", result.Review.State, ReviewStateChangesRequested)
				return c
			}
			if !IsHumanExcluding(result.Review.User, excludedLogins...) {
				c.Ignored = "bot_actor"
				c.IgnoredDetail = fmt.Sprintf("review author %q is not a human", result.Review.User.Login)
				return c
			}
			c.Kind = PullReviewChangesRequested
			c.Disposition = DispositionReviewChangesRequested
			if StaleReview(result.Review.CommitID, result.PullRequest.Head.SHA) {
				c.Stale = true
				c.Disposition = DispositionStale
			}
			return c
		}
	case EventPullRequest:
		if result.Action != PullActionClosed {
			c.Ignored = "action"
			c.IgnoredDetail = fmt.Sprintf("pull request action %q is not %s", result.Action, PullActionClosed)
			return c
		}
		if result.PullRequest.IsMerged() {
			// A merged pull request completes the task out of band. The card
			// route fails the issue with reason "PR was merged"; the lesson
			// loop never treats a merge as a rejection.
			c.Kind = PullMerged
			c.Disposition = DispositionPRMerged
			return c
		}
		if !IsHumanExcluding(result.Sender, excludedLogins...) {
			c.Ignored = "bot_actor"
			c.IgnoredDetail = fmt.Sprintf("sender %q is not a human", result.Sender.Login)
			return c
		}
		c.Kind = PullClosedUnmerged
		c.Disposition = DispositionPRClosedUnmerged
		return c
	}
	c.Ignored = "event"
	c.IgnoredDetail = fmt.Sprintf("event %q is not a pull request event", result.Event)
	return c
}

// StaleReview reports whether a review targets a commit other than the pull
// request head. Either commit being empty means the payload cannot prove a
// mismatch, so the review is accepted as current.
func StaleReview(commitID, headSHA string) bool {
	commitID = strings.TrimSpace(commitID)
	headSHA = strings.TrimSpace(headSHA)
	if commitID == "" || headSHA == "" {
		return false
	}
	return commitID != headSHA
}

// Stale is an alias for StaleReview.
func Stale(commitID, headSHA string) bool { return StaleReview(commitID, headSHA) }

var (
	runIDBranchPrefix = "agentarch/run-"
	runIDBodyDash     = regexp.MustCompile("-\\s*Run:\\s*`run-([A-Za-z0-9._-]+)`")
	runIDBodySentence = regexp.MustCompile("for AgentArch run `run-([A-Za-z0-9._-]+)`")
	revertTargetLine  = regexp.MustCompile(`(?im)^[ \t>*-]*reverts[ \t]+(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#([1-9][0-9]{0,9})\b`)
)

// RevertTarget is the pull request a merged revert PR names in its body.
type RevertTarget struct {
	Repository  string
	PullRequest int
}

// RevertTargetFromPull reads GitHub's generated "Reverts owner/repo#123"
// line. A missing repository means the revert PR's own repository.
func RevertTargetFromPull(pull PullRequest) (RevertTarget, bool) {
	match := revertTargetLine.FindStringSubmatch(pull.Body)
	if len(match) != 3 {
		return RevertTarget{}, false
	}
	number := 0
	for _, r := range match[2] {
		number = number*10 + int(r-'0')
		if number > 1_000_000_000 {
			return RevertTarget{}, false
		}
	}
	if number <= 0 {
		return RevertTarget{}, false
	}
	return RevertTarget{Repository: strings.TrimSpace(match[1]), PullRequest: number}, true
}

// RunIDFromBranchAndBody extracts the run id from a pull request's head ref
// and body markers. RunIDFromPull is the webhook-payload wrapper.
func RunIDFromBranchAndBody(ref, body string) string {
	if ref = strings.TrimSpace(ref); strings.HasPrefix(ref, runIDBranchPrefix) {
		id := strings.TrimSpace(strings.TrimPrefix(ref, runIDBranchPrefix))
		if validRunID(id) {
			return id
		}
	}
	if match := runIDBodyDash.FindStringSubmatch(body); len(match) == 2 && validRunID(match[1]) {
		return match[1]
	}
	if match := runIDBodySentence.FindStringSubmatch(body); len(match) == 2 && validRunID(match[1]) {
		return match[1]
	}
	return ""
}

// RunIDFromPull extracts the run id a pull request names. The server-generated
// branch agentarch/run-<id> is primary; the body markers the coding wrapper
// writes are the fallback for a human who renamed the branch or a hand-made
// pull request.
func RunIDFromPull(pull PullRequest) string {
	return RunIDFromBranchAndBody(pull.Head.Ref, pull.Body)
}

func validRunID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// ReviewCommit is the review's commit id, or empty when there is no review.
func (r PullResult) ReviewCommit() string {
	if r.Review == nil {
		return ""
	}
	return r.Review.CommitID
}
