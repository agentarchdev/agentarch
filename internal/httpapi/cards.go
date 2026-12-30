package httpapi

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/factory"
)

type BoardResolver func(ctx context.Context, workspace string) (board.Board, error)

type cardListItem struct {
	CardKey    string    `json:"card_key"`
	Workspace  string    `json:"workspace"`
	Project    string    `json:"project"`
	Item       string    `json:"item"`
	Column     string    `json:"column,omitempty"`
	Title      string    `json:"title,omitempty"`
	URL        string    `json:"url,omitempty"`
	Repository string    `json:"repository,omitempty"`
	Priority   string    `json:"priority,omitempty"`
	ContentID  string    `json:"content_id,omitempty"`
	Draft      bool      `json:"draft,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitzero"`
	UpdatedAt  time.Time `json:"updated_at,omitzero"`
}

type cardListResponse struct {
	Workspace string         `json:"workspace"`
	Project   string         `json:"project"`
	Columns   []string       `json:"columns,omitempty"`
	Cards     []cardListItem `json:"cards"`
	Truncated bool           `json:"truncated,omitempty"`
}

type cardDetail struct {
	CardKey    string `json:"card_key"`
	Workspace  string `json:"workspace"`
	Project    string `json:"project"`
	Item       string `json:"item"`
	Column     string `json:"column,omitempty"`
	HasComment bool   `json:"has_comment"`
	Draft      bool   `json:"draft,omitempty"`
	ContentID  string `json:"content_id,omitempty"`
	Title      string `json:"title,omitempty"`
	Body       string `json:"body,omitempty"`
	URL        string `json:"url,omitempty"`
	Repository string `json:"repository,omitempty"`
}

type pendingGateCard struct {
	CardKey    string    `json:"card_key"`
	Workspace  string    `json:"workspace"`
	Project    string    `json:"project"`
	Item       string    `json:"item"`
	Column     string    `json:"column"`
	Title      string    `json:"title,omitempty"`
	URL        string    `json:"url,omitempty"`
	Repository string    `json:"repository,omitempty"`
	Priority   string    `json:"priority,omitempty"`
	Draft      bool      `json:"draft,omitempty"`
	Approvers  []string  `json:"approvers,omitempty"`
	Role       string    `json:"role,omitempty"`
	Reviewers  string    `json:"reviewers,omitempty"`
	Escalation []string  `json:"escalation,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitzero"`
}

type pendingGatesResponse struct {
	Workspace   string               `json:"workspace"`
	HumanStages []factory.SquadStage `json:"human_stages"`
	Cards       []pendingGateCard    `json:"cards"`
}

func (h *handlers) workspaceBoard(ctx context.Context, workspace string) (factory.Snapshot, board.Board, error) {
	snapshot, err := h.currentSnapshot(ctx, workspace)
	if err != nil {
		return factory.Snapshot{}, nil, err
	}
	if snapshot.Settings.Board == nil || strings.TrimSpace(snapshot.Settings.Board.ProjectNumber) == "" {
		return factory.Snapshot{}, nil, errors.New("workspace " + snapshot.Workspace + " has no board configured")
	}
	if h.deps.Boards == nil {
		return factory.Snapshot{}, nil, errors.New("board reads are not configured")
	}
	adapter, err := h.deps.Boards(ctx, snapshot.Workspace)
	if err != nil {
		return factory.Snapshot{}, nil, err
	}
	if adapter == nil {
		return factory.Snapshot{}, nil, errors.New("workspace " + snapshot.Workspace + " has no board adapter")
	}
	return snapshot, adapter, nil
}

func (h *handlers) boardAnchorRepository(workspace, override string) (string, error) {
	if repository := strings.TrimSpace(override); repository != "" {
		return repository, nil
	}
	for _, repository := range h.deps.Repositories[workspace] {
		if value := strings.TrimSpace(repository); value != "" {
			return value, nil
		}
	}
	return "", errors.New("workspace " + workspace + " has no repository configured for board reads")
}

func cardKeyFor(workspace, project, item string) string {
	return cardref.Ref{Workspace: workspace, Project: project, Item: item}.Key()
}

func cleanColumns(columns []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, raw := range columns {
		name := strings.TrimSpace(raw)
		if name == "" || len(name) > 200 || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func (h *handlers) listCardsFor(ctx context.Context, workspace string, columns []string, repository string, limit int) (cardListResponse, error) {
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 500 {
		return cardListResponse{}, errors.New("limit must be an integer between 1 and 500")
	}
	snapshot, adapter, err := h.workspaceBoard(ctx, workspace)
	if err != nil {
		return cardListResponse{}, err
	}
	lister, ok := adapter.(board.ItemLister)
	if !ok {
		return cardListResponse{}, errors.New("the workspace board adapter does not support read-only item listing")
	}
	anchor, err := h.boardAnchorRepository(snapshot.Workspace, repository)
	if err != nil {
		return cardListResponse{}, err
	}
	project := strings.TrimSpace(snapshot.Settings.Board.ProjectNumber)
	cols := cleanColumns(columns)
	items, err := lister.ListItems(ctx, anchor, project, cols)
	if err != nil {
		return cardListResponse{}, err
	}
	response := cardListResponse{Workspace: snapshot.Workspace, Project: project, Columns: cols, Cards: []cardListItem{}}
	for _, item := range items {
		if len(response.Cards) >= limit {
			response.Truncated = true
			break
		}
		response.Cards = append(response.Cards, cardListItem{
			CardKey:    cardKeyFor(snapshot.Workspace, project, item.Ref.Item),
			Workspace:  snapshot.Workspace,
			Project:    project,
			Item:       item.Ref.Item,
			Column:     item.Column,
			Title:      item.Title,
			URL:        item.URL,
			Repository: item.Repository,
			Priority:   item.Priority,
			ContentID:  item.ContentID,
			Draft:      item.Draft,
			CreatedAt:  item.CreatedAt,
			UpdatedAt:  item.UpdatedAt,
		})
	}
	return response, nil
}

func (h *handlers) searchCardsFor(ctx context.Context, workspace, query, repository, column string, limit int) (cardListResponse, error) {
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 500 {
		return cardListResponse{}, errors.New("limit must be an integer between 1 and 500")
	}
	query = strings.ToLower(strings.TrimSpace(query))
	repository = strings.ToLower(strings.TrimSpace(repository))
	column = strings.TrimSpace(column)
	if query == "" && repository == "" && column == "" {
		return cardListResponse{}, errors.New("query, repository, or column is required")
	}
	snapshot, adapter, err := h.workspaceBoard(ctx, workspace)
	if err != nil {
		return cardListResponse{}, err
	}
	lister, ok := adapter.(board.ItemLister)
	if !ok {
		return cardListResponse{}, errors.New("the workspace board adapter does not support read-only item listing")
	}
	anchor, err := h.boardAnchorRepository(snapshot.Workspace, "")
	if err != nil {
		return cardListResponse{}, err
	}
	project := strings.TrimSpace(snapshot.Settings.Board.ProjectNumber)
	items, err := lister.ListItems(ctx, anchor, project, nil)
	if err != nil {
		return cardListResponse{}, err
	}
	response := cardListResponse{Workspace: snapshot.Workspace, Project: project, Cards: []cardListItem{}}
	for _, item := range items {
		if column != "" && !strings.EqualFold(item.Column, column) {
			continue
		}
		if repository != "" && !strings.EqualFold(strings.TrimSpace(item.Repository), repository) {
			continue
		}
		if query != "" {
			haystack := strings.ToLower(strings.Join([]string{
				item.Title, item.URL, item.Repository, item.Priority, item.Column, item.ContentID,
			}, " "))
			if !strings.Contains(haystack, query) {
				continue
			}
		}
		if len(response.Cards) >= limit {
			response.Truncated = true
			break
		}
		response.Cards = append(response.Cards, cardListItem{
			CardKey:    cardKeyFor(snapshot.Workspace, project, item.Ref.Item),
			Workspace:  snapshot.Workspace,
			Project:    project,
			Item:       item.Ref.Item,
			Column:     item.Column,
			Title:      item.Title,
			URL:        item.URL,
			Repository: item.Repository,
			Priority:   item.Priority,
			ContentID:  item.ContentID,
			Draft:      item.Draft,
			CreatedAt:  item.CreatedAt,
			UpdatedAt:  item.UpdatedAt,
		})
	}
	return response, nil
}

func parseCardKeyForWorkspace(workspace, cardKey string) (project, item string, ok bool) {
	prefix := "card-" + workspace + "-"
	if !strings.HasPrefix(cardKey, prefix) {
		return "", "", false
	}
	remainder := strings.TrimPrefix(cardKey, prefix)
	project, item, found := strings.Cut(remainder, "-")
	if !found || project == "" || item == "" {
		return "", "", false
	}
	return project, item, true
}

func (h *handlers) getCardFor(ctx context.Context, workspace, project, item, cardKey string) (cardDetail, error) {
	snapshot, adapter, err := h.workspaceBoard(ctx, workspace)
	if err != nil {
		return cardDetail{}, err
	}
	project = strings.TrimSpace(project)
	item = strings.TrimSpace(item)
	cardKey = strings.TrimSpace(cardKey)
	if project == "" {
		project = strings.TrimSpace(snapshot.Settings.Board.ProjectNumber)
	}
	if item == "" && cardKey != "" {
		if finder, ok := h.deps.Claims.(interface {
			FindClaim(context.Context, string) (cardclaim.Claim, bool, error)
		}); ok {
			if claim, found, err := finder.FindClaim(ctx, cardKey); err == nil && found {
				if claim.Project != "" {
					project = claim.Project
				}
				item = claim.Item
			}
		}
		if item == "" {
			if parsedProject, parsedItem, ok := parseCardKeyForWorkspace(snapshot.Workspace, cardKey); ok {
				project = parsedProject
				item = parsedItem
			}
		}
	}
	if item == "" {
		return cardDetail{}, errors.New("item is required (or card_key naming a known card)")
	}
	if len(project) > 64 || len(item) > 512 {
		return cardDetail{}, errors.New("project or item is too long")
	}
	ref := board.ItemRef{Board: project, Item: item}
	read, err := adapter.Read(ctx, ref)
	if err != nil {
		return cardDetail{}, err
	}
	cardReader, ok := adapter.(board.CardReader)
	if !ok {
		return cardDetail{}, errors.New("the workspace board adapter does not support read-only card content")
	}
	card, err := cardReader.ReadCard(ctx, ref)
	if err != nil {
		return cardDetail{}, err
	}
	return cardDetail{
		CardKey:    cardKeyFor(snapshot.Workspace, project, item),
		Workspace:  snapshot.Workspace,
		Project:    project,
		Item:       item,
		Column:     read.Column,
		HasComment: read.HasComment,
		Draft:      read.Draft,
		ContentID:  read.ContentID,
		Title:      card.Title,
		Body:       card.Body,
		URL:        card.URL,
		Repository: card.Repository,
	}, nil
}

func (h *handlers) pendingGatesFor(ctx context.Context, workspace string) (pendingGatesResponse, error) {
	snapshot, err := h.currentSnapshot(ctx, workspace)
	if err != nil {
		return pendingGatesResponse{}, err
	}
	response := pendingGatesResponse{Workspace: snapshot.Workspace, HumanStages: []factory.SquadStage{}, Cards: []pendingGateCard{}}
	if snapshot.Squad == nil {
		return response, nil
	}
	var columns []string
	byColumn := make(map[string]factory.SquadStage)
	for _, stage := range snapshot.Squad.Stages {
		if stage.Action != factory.SquadActionHuman {
			continue
		}
		columns = append(columns, stage.Column)
		byColumn[stage.Column] = stage
	}
	if len(columns) == 0 {
		return response, nil
	}
	sort.Strings(columns)
	for _, column := range columns {
		response.HumanStages = append(response.HumanStages, byColumn[column])
	}
	_, adapter, err := h.workspaceBoard(ctx, snapshot.Workspace)
	if err != nil {
		return pendingGatesResponse{}, err
	}
	lister, ok := adapter.(board.ItemLister)
	if !ok {
		return pendingGatesResponse{}, errors.New("the workspace board adapter does not support read-only item listing")
	}
	anchor, err := h.boardAnchorRepository(snapshot.Workspace, "")
	if err != nil {
		return pendingGatesResponse{}, err
	}
	project := strings.TrimSpace(snapshot.Settings.Board.ProjectNumber)
	items, err := lister.ListItems(ctx, anchor, project, columns)
	if err != nil {
		return pendingGatesResponse{}, err
	}
	for _, item := range items {
		stage := byColumn[item.Column]
		response.Cards = append(response.Cards, pendingGateCard{
			CardKey:    cardKeyFor(snapshot.Workspace, project, item.Ref.Item),
			Workspace:  snapshot.Workspace,
			Project:    project,
			Item:       item.Ref.Item,
			Column:     item.Column,
			Title:      item.Title,
			URL:        item.URL,
			Repository: item.Repository,
			Priority:   item.Priority,
			Draft:      item.Draft,
			Approvers:  append([]string(nil), stage.Approvers...),
			Role:       stage.Role,
			Reviewers:  stage.Reviewers,
			Escalation: append([]string(nil), stage.Escalation...),
			UpdatedAt:  item.UpdatedAt,
		})
	}
	return response, nil
}
