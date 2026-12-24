package github

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board"
)

var _ board.CardCreator = (*Adapter)(nil)

// EnsureIssueCard creates or adopts an issue, adds it to the project when
// needed, and moves an unset card into the requested Status column. Every
// write is confirmed by reading the item back.
func (a *Adapter) EnsureIssueCard(ctx context.Context, draft board.CardDraft) (board.CreatedCard, error) {
	boardNumber := strings.TrimSpace(draft.Board)
	number, err := strconv.Atoi(boardNumber)
	if err != nil || number <= 0 {
		return board.CreatedCard{}, fmt.Errorf("%w: board %q is not a project number", board.ErrItemAbsent, draft.Board)
	}
	repositoryName := strings.TrimSpace(draft.Repository)
	owner, name, ok := strings.Cut(repositoryName, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return board.CreatedCard{}, errors.New("github: repository must be owner/name")
	}
	column := strings.TrimSpace(draft.Column)
	if column == "" {
		return board.CreatedCard{}, fmt.Errorf("%w: column is required", board.ErrColumnAbsent)
	}
	marker := strings.TrimSpace(draft.Marker)
	if draft.ExistingIssue == nil && marker == "" {
		return board.CreatedCard{}, board.ErrMarkerRequired
	}
	if name2 := strings.TrimSpace(name); name2 == "" {
		return board.CreatedCard{}, errors.New("github: repository name is required")
	}

	var data intakeProjectData
	vars := intakeProjectVariables{Number: number, Owner: owner, Name: name}
	if err := a.execute(ctx, intakeProjectQuery, vars, &data, readRequest); err != nil {
		return board.CreatedCard{}, err
	}
	var project *struct {
		ID    string             `json:"id"`
		Field *singleSelectField `json:"field"`
	}
	if data.Repository != nil {
		project = data.Repository.Owner.ProjectV2
	}
	if project == nil || project.ID == "" {
		return board.CreatedCard{}, fmt.Errorf("%w: project #%d was not found", board.ErrItemAbsent, number)
	}
	if project.Field == nil {
		return board.CreatedCard{}, fmt.Errorf("%w: project %q has no single-select %q field", board.ErrColumnAbsent, boardNumber, columnField)
	}
	if _, err := resolveOption(project.Field.Options, column); err != nil {
		return board.CreatedCard{}, err
	}

	var (
		issue      board.IssueRef
		existingID board.ItemRef
		hasItem    bool
		created    bool
		added      bool
	)
	if draft.ExistingIssue != nil {
		issue = *draft.ExistingIssue
		if strings.TrimSpace(issue.ID) == "" {
			return board.CreatedCard{}, errors.New("github: an existing issue needs its node id")
		}
		node, err := a.readIssueProjectItems(ctx, issue.ID, readRequest)
		if err != nil {
			return board.CreatedCard{}, err
		}
		if node.Repository.NameWithOwner != "" && !strings.EqualFold(node.Repository.NameWithOwner, repositoryName) {
			return board.CreatedCard{}, fmt.Errorf("%w: issue %q belongs to %s, not %s",
				board.ErrItemAbsent, issue.ID, node.Repository.NameWithOwner, repositoryName)
		}
		if issue.Number == 0 {
			issue.Number = node.Number
		}
		if issue.URL == "" {
			issue.URL = node.URL
		}
		for _, item := range node.ProjectItems.Nodes {
			if strconv.Itoa(item.Project.Number) == boardNumber {
				existingID = board.ItemRef{Board: boardNumber, Item: item.ID}
				hasItem = true
				break
			}
		}
	} else {
		found, child, err := a.findIssueByMarker(ctx, repositoryName, boardNumber, marker)
		if err != nil {
			return board.CreatedCard{}, err
		}
		if found {
			issue = child.issue
			if child.onProject {
				existingID = child.item
				hasItem = true
			}
			if draft.Title == "" {
				draft.Title = child.title
			}
			if draft.Body == "" {
				draft.Body = child.body
			}
		} else {
			if strings.TrimSpace(draft.Title) == "" {
				return board.CreatedCard{}, errors.New("github: a new card needs a title")
			}
			if data.Repository == nil || data.Repository.ID == "" {
				return board.CreatedCard{}, fmt.Errorf("%w: repository %s was not found", board.ErrItemAbsent, repositoryName)
			}
			var input createIssueVariables
			input.Input.RepositoryID = data.Repository.ID
			input.Input.Title = strings.TrimSpace(draft.Title)
			input.Input.Body = withMarker(draft.Body, marker)
			var createdData createIssueData
			if err := a.execute(ctx, createIssueMutation, input, &createdData, mutationRequest); err != nil {
				return board.CreatedCard{}, err
			}
			if createdData.CreateIssue.Issue == nil || createdData.CreateIssue.Issue.ID == "" {
				return board.CreatedCard{}, fmt.Errorf("%w: createIssue returned no issue", board.ErrUnconfirmed)
			}
			issue = board.IssueRef{
				ID: createdData.CreateIssue.Issue.ID, Number: createdData.CreateIssue.Issue.Number,
				URL: createdData.CreateIssue.Issue.URL,
			}
			after, err := a.readIssue(ctx, issue.ID, mutationRequest)
			if err != nil || !carriesMarker(after.Body, marker) {
				return board.CreatedCard{}, fmt.Errorf("%w: confirming issue %q for marker", board.ErrUnconfirmed, issue.ID)
			}
			if issue.Number == 0 {
				issue.Number = after.Number
			}
			if issue.URL == "" {
				issue.URL = after.URL
			}
			created = true
		}
	}

	var item board.ItemRef
	if hasItem {
		item = existingID
	} else {
		var input addItemVariables
		input.Input.ProjectID = project.ID
		input.Input.ContentID = issue.ID
		var addedData addItemData
		if err := a.execute(ctx, addItemMutation, input, &addedData, mutationRequest); err != nil {
			return board.CreatedCard{}, err
		}
		if addedData.AddItem.Item == nil || addedData.AddItem.Item.ID == "" {
			return board.CreatedCard{}, fmt.Errorf("%w: addProjectV2ItemById returned no item", board.ErrUnconfirmed)
		}
		item = board.ItemRef{Board: boardNumber, Item: addedData.AddItem.Item.ID}
		after, err := a.readItemContent(ctx, item.Item, mutationRequest)
		if err != nil || after.Content == nil || after.Content.ID != issue.ID ||
			strconv.Itoa(after.Project.Number) != boardNumber {
			return board.CreatedCard{}, fmt.Errorf("%w: confirming item %q carries issue %q", board.ErrUnconfirmed, item.Item, issue.ID)
		}
		added = true
	}

	currentColumn := ""
	read, err := a.Read(ctx, item)
	if err != nil {
		return board.CreatedCard{}, err
	}
	currentColumn = read.Column
	// Only an unset card is moved into the intake column. An existing card in
	// another column is left where a person put it, and the handler skips
	// signalling it.
	if currentColumn == "" {
		if err := a.Move(ctx, item, column); err != nil {
			return board.CreatedCard{}, err
		}
		currentColumn = column
	}
	return board.CreatedCard{
		Ref: item, Issue: issue, Column: currentColumn, Created: created || added,
	}, nil
}

type markerIssue struct {
	issue     board.IssueRef
	item      board.ItemRef
	onProject bool
	title     string
	body      string
}

func (a *Adapter) findIssueByMarker(ctx context.Context, repository, boardNumber, marker string) (bool, markerIssue, error) {
	var vars searchIssuesVariables
	vars.Query = fmt.Sprintf(`repo:%s in:body "%s"`, repository, marker)
	var found searchIssuesData
	if err := a.execute(ctx, searchIssuesQuery, vars, &found, readRequest); err != nil {
		return false, markerIssue{}, err
	}
	for _, issue := range found.Search.Nodes {
		if issue == nil || !carriesMarker(issue.Body, marker) {
			continue
		}
		out := markerIssue{
			issue: board.IssueRef{ID: issue.ID, Number: issue.Number, URL: issue.URL},
			title: issue.Title, body: issue.Body,
		}
		for _, item := range issue.ProjectItems.Nodes {
			if strconv.Itoa(item.Project.Number) == boardNumber {
				out.item = board.ItemRef{Board: boardNumber, Item: item.ID}
				out.onProject = true
				break
			}
		}
		return true, out, nil
	}
	return false, markerIssue{}, nil
}

func (a *Adapter) readIssueProjectItems(ctx context.Context, issueID string, kind requestKind) (issueNode, error) {
	var data issueData
	if err := a.execute(ctx, issueProjectItemsQuery, idVariables{Issue: issueID}, &data, kind); err != nil {
		return issueNode{}, err
	}
	if data.Node == nil || data.Node.ID == "" {
		return issueNode{}, fmt.Errorf("%w: issue %q", board.ErrItemAbsent, issueID)
	}
	return *data.Node, nil
}

type intakeProjectVariables struct {
	Number int    `json:"number"`
	Owner  string `json:"owner"`
	Name   string `json:"name"`
}

type intakeProjectData struct {
	Repository *struct {
		ID    string `json:"id"`
		Owner struct {
			ProjectV2 *struct {
				ID    string             `json:"id"`
				Field *singleSelectField `json:"field"`
			} `json:"projectV2"`
		} `json:"owner"`
	} `json:"repository"`
}

const intakeProjectQuery = `query IntakeBoard($number: Int!, $owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    id
    owner {
      ... on Organization {
        projectV2(number: $number) {
          ...IntakeProject
        }
      }
      ... on User {
        projectV2(number: $number) {
          ...IntakeProject
        }
      }
    }
  }
}

fragment IntakeProject on ProjectV2 {
  id
  field(name: "Status") {
    ... on ProjectV2SingleSelectField {
      id
      name
      options {
        id
        name
      }
    }
  }
}`

const issueProjectItemsQuery = `query IssueProjectItems($issue: ID!) {
  node(id: $issue) {
    ... on Issue {
      id
      number
      url
      body
      repository {
        nameWithOwner
      }
      projectItems(first: 20) {
        nodes {
          id
          project {
            number
          }
        }
      }
    }
  }
}`
