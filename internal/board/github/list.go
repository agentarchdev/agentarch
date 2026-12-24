package github

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
)

// maxItemPages bounds one listing so a runaway pagination header cannot spin
// the puller forever. 20 pages of 100 items is plenty for a backlog.
const maxItemPages = 20

var _ board.ItemLister = (*Adapter)(nil)

// ListItems implements board.ItemLister. It resolves the project through the
// owner of the anchor repository because an installation token's viewer has no
// organization project access. Priority is the Priority field value when
// present, otherwise the first priority:<value> label.
func (a *Adapter) ListItems(ctx context.Context, repositoryName, boardID string, columns []string) ([]board.WorkItem, error) {
	number, err := strconv.Atoi(strings.TrimSpace(boardID))
	if err != nil || number <= 0 {
		return nil, fmt.Errorf("%w: board %q is not a project number", board.ErrItemAbsent, boardID)
	}
	owner, name, ok := strings.Cut(strings.TrimSpace(repositoryName), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("github: repository must be owner/name, got %q", repositoryName)
	}
	wanted := make(map[string]bool, len(columns))
	for _, column := range columns {
		if columnName := strings.TrimSpace(column); columnName != "" {
			wanted[columnName] = true
		}
	}
	var (
		items  []board.WorkItem
		cursor *string
	)
	for page := 0; page < maxItemPages; page++ {
		var data projectItemsData
		vars := projectItemsVariables{Number: number, Owner: owner, Name: name, Cursor: cursor}
		if err := a.execute(ctx, projectItemsQuery, vars, &data, readRequest); err != nil {
			return nil, err
		}
		if data.Repository == nil {
			return nil, fmt.Errorf("%w: repository %s was not found", board.ErrItemAbsent, repositoryName)
		}
		project := data.Repository.Owner.ProjectV2
		if project == nil {
			return nil, fmt.Errorf("%w: project #%d was not found for the owner of %s", board.ErrItemAbsent, number, repositoryName)
		}
		for _, node := range project.Items.Nodes {
			if node == nil || strings.TrimSpace(node.ID) == "" {
				continue
			}
			column := ""
			if node.Status != nil {
				column = strings.TrimSpace(node.Status.Name)
			}
			if len(wanted) > 0 && !wanted[column] {
				continue
			}
			item := board.WorkItem{
				Ref:       board.ItemRef{Board: strconv.Itoa(number), Item: node.ID},
				Column:    column,
				Priority:  itemPriority(node),
				UpdatedAt: node.UpdatedAt,
			}
			if node.Content != nil {
				item.Draft = node.Content.TypeName == draftIssueTypename
				item.ContentID = node.Content.ID
				item.Title = node.Content.Title
				item.URL = node.Content.URL
				item.Repository = node.Content.Repository.NameWithOwner
				if node.Content.CreatedAt != nil {
					item.CreatedAt = *node.Content.CreatedAt
				}
				for _, label := range node.Content.Labels.Nodes {
					if value := priorityLabel(label.Name); value != "" && item.Priority == "" {
						item.Priority = value
					}
				}
			}
			items = append(items, item)
		}
		if !project.Items.PageInfo.HasNextPage {
			break
		}
		next := project.Items.PageInfo.EndCursor
		if next == "" {
			return nil, fmt.Errorf("github: project items page has no end cursor")
		}
		cursor = &next
	}
	return items, nil
}

func itemPriority(node *listedItemNode) string {
	if node.Priority == nil {
		return ""
	}
	if name := strings.TrimSpace(node.Priority.Name); name != "" {
		return name
	}
	if node.Priority.Number != nil {
		return strconv.FormatFloat(*node.Priority.Number, 'f', -1, 64)
	}
	return strings.TrimSpace(node.Priority.Text)
}

func priorityLabel(raw string) string {
	name := strings.TrimSpace(raw)
	if len(name) > len("priority:") && strings.EqualFold(name[:len("priority:")], "priority:") {
		return strings.TrimSpace(name[len("priority:"):])
	}
	return ""
}

type projectItemsVariables struct {
	Number int     `json:"number"`
	Owner  string  `json:"owner"`
	Name   string  `json:"name"`
	Cursor *string `json:"cursor,omitempty"`
}

type projectItemsData struct {
	Repository *struct {
		Owner struct {
			ProjectV2 *projectItemsNode `json:"projectV2"`
		} `json:"owner"`
	} `json:"repository"`
}

type projectItemsNode struct {
	ID    string `json:"id"`
	Items struct {
		Nodes    []*listedItemNode `json:"nodes"`
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"items"`
}

type listedItemNode struct {
	ID        string         `json:"id"`
	UpdatedAt time.Time      `json:"updatedAt"`
	Status    *fieldValue    `json:"status"`
	Priority  *priorityVal   `json:"priority"`
	Content   *listedContent `json:"content"`
}

type priorityVal struct {
	Name   string   `json:"name"`
	Number *float64 `json:"number"`
	Text   string   `json:"text"`
}

type listedContent struct {
	TypeName   string       `json:"__typename"`
	ID         string       `json:"id"`
	Title      string       `json:"title"`
	URL        string       `json:"url"`
	CreatedAt  *time.Time   `json:"createdAt"`
	Repository repository   `json:"repository"`
	Labels     listedLabels `json:"labels"`
}

type listedLabels struct {
	Nodes []struct {
		Name string `json:"name"`
	} `json:"nodes"`
}

const projectItemsQuery = `query ProjectItems($number: Int!, $owner: String!, $name: String!, $cursor: String) {
  repository(owner: $owner, name: $name) {
    owner {
      ... on Organization {
        projectV2(number: $number) {
          ...ProjectItemsPage
        }
      }
      ... on User {
        projectV2(number: $number) {
          ...ProjectItemsPage
        }
      }
    }
  }
}

fragment ProjectItemsPage on ProjectV2 {
  id
  items(first: 100, after: $cursor) {
    nodes {
      id
      updatedAt
      status: fieldValueByName(name: "Status") {
        ... on ProjectV2ItemFieldSingleSelectValue {
          name
        }
      }
      priority: fieldValueByName(name: "Priority") {
        ... on ProjectV2ItemFieldSingleSelectValue {
          name
        }
        ... on ProjectV2ItemFieldNumberValue {
          number
        }
        ... on ProjectV2ItemFieldTextValue {
          text
        }
      }
      content {
        __typename
        ... on Issue {
          id
          title
          url
          createdAt
          repository {
            nameWithOwner
          }
          labels(first: 20) {
            nodes {
              name
            }
          }
        }
        ... on PullRequest {
          id
          title
          url
          createdAt
          repository {
            nameWithOwner
          }
          labels(first: 20) {
            nodes {
              name
            }
          }
        }
      }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}`
