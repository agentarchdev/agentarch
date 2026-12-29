package httpapi

import (
	"context"
	"errors"
	"strings"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/prread"
)

type PullRequestReviewReader interface {
	Reviews(ctx context.Context, workspace, repository string, number int) ([]prread.Review, error)
}

type pullRequestReviewView struct {
	ID          int64  `json:"id"`
	State       string `json:"state"`
	User        string `json:"user,omitempty"`
	Body        string `json:"body,omitempty"`
	CommitID    string `json:"commit_id,omitempty"`
	SubmittedAt string `json:"submitted_at,omitempty"`
	HTMLURL     string `json:"html_url,omitempty"`
}

type pullRequestDetail struct {
	Workspace       string                  `json:"workspace"`
	Repository      string                  `json:"repository"`
	Number          int                     `json:"number"`
	Title           string                  `json:"title,omitempty"`
	State           string                  `json:"state,omitempty"`
	HTMLURL         string                  `json:"html_url,omitempty"`
	Merged          bool                    `json:"merged"`
	MergedAt        *string                 `json:"merged_at,omitempty"`
	Mergeable       *bool                   `json:"mergeable,omitempty"`
	MergeableState  string                  `json:"mergeable_state,omitempty"`
	User            string                  `json:"user,omitempty"`
	HeadRef         string                  `json:"head_ref,omitempty"`
	HeadSHA         string                  `json:"head_sha,omitempty"`
	BaseRef         string                  `json:"base_ref,omitempty"`
	BaseSHA         string                  `json:"base_sha,omitempty"`
	Reviews         []pullRequestReviewView `json:"reviews,omitempty"`
	CardKeys        []string                `json:"card_keys,omitempty"`
	ReviewReadNote  string                  `json:"review_read_note,omitempty"`
	LinkedCardsNote string                  `json:"linked_cards_note,omitempty"`
}

func (h *handlers) pullRequestFor(ctx context.Context, workspace, repository string, number int) (pullRequestDetail, error) {
	workspace = strings.TrimSpace(workspace)
	repository = strings.ToLower(strings.TrimSpace(repository))
	if workspace == "" || len(workspace) > 128 {
		return pullRequestDetail{}, errors.New("workspace is required and must be at most 128 characters")
	}
	owner, name, ok := strings.Cut(repository, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || len(repository) > 300 {
		return pullRequestDetail{}, errors.New("repository must be owner/name")
	}
	if number < 1 {
		return pullRequestDetail{}, errors.New("pull_request_number must be positive")
	}
	if h.deps.PRRead == nil {
		return pullRequestDetail{}, errors.New("pull request reads are not configured")
	}
	allowed := len(h.deps.Repositories[workspace]) == 0 && len(h.deps.Repositories) == 0
	for _, raw := range h.deps.Repositories[workspace] {
		if strings.EqualFold(strings.TrimSpace(raw), repository) {
			allowed = true
			break
		}
	}
	if !allowed {
		return pullRequestDetail{}, errors.New("repository is not allow-listed for the workspace")
	}
	pr, err := h.deps.PRRead.PullRequest(ctx, workspace, repository, number)
	if err != nil {
		return pullRequestDetail{}, err
	}
	detail := pullRequestDetail{
		Workspace:      workspace,
		Repository:     repository,
		Number:         pr.Number,
		Title:          pr.Title,
		State:          pr.State,
		HTMLURL:        pr.HTMLURL,
		Merged:         pr.Merged,
		MergedAt:       pr.MergedAt,
		Mergeable:      pr.Mergeable,
		MergeableState: pr.MergeableState,
		User:           pr.User.Login,
		HeadRef:        pr.Head.Ref,
		HeadSHA:        pr.Head.SHA,
		BaseRef:        pr.Base.Ref,
		BaseSHA:        pr.Base.SHA,
	}
	if reviewer, ok := h.deps.PRRead.(PullRequestReviewReader); ok {
		reviews, err := reviewer.Reviews(ctx, workspace, repository, number)
		if err != nil {
			detail.ReviewReadNote = "could not read reviews: " + err.Error()
		} else {
			if len(reviews) > 50 {
				reviews = reviews[:50]
			}
			for _, review := range reviews {
				detail.Reviews = append(detail.Reviews, pullRequestReviewView{
					ID: review.ID, State: review.State, User: review.User.Login,
					Body:     clipRunes(credscan.Redact(review.Body), 2000),
					CommitID: review.CommitID, SubmittedAt: review.SubmittedAt, HTMLURL: review.HTMLURL,
				})
			}
		}
	}
	if h.deps.Decisions != nil {
		list, err := h.listDecisionsFor(ctx, ledger.Filter{
			PullRequestRepo: repository, PullRequestNumber: int64(number), Limit: 200,
		})
		if err != nil {
			detail.LinkedCardsNote = "could not read linked decisions: " + err.Error()
		} else {
			seen := make(map[string]bool)
			for _, entry := range list.Entries {
				if key := strings.TrimSpace(entry.CardKey); key != "" && !seen[key] {
					seen[key] = true
					detail.CardKeys = append(detail.CardKeys, key)
				}
			}
		}
	}
	return detail, nil
}
