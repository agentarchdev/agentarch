package github

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board"
)

var _ board.IssueWriter = (*Adapter)(nil)

// CreateIssue creates a child issue in the parent card's repository and
// confirms it by reading the issue back for the marker.
//
// The mutation has no idempotency key, so a lost response is ErrUnconfirmed
// rather than a success: the caller's retry searches for the marker, finds the
// issue if it landed, and reuses it instead of creating a second one.
func (a *Adapter) CreateIssue(ctx context.Context, parent board.ItemRef, draft board.IssueDraft) (board.IssueRef, error) {
	marker := strings.TrimSpace(draft.Marker)
	if marker == "" {
		return board.IssueRef{}, board.ErrMarkerRequired
	}
	title := strings.TrimSpace(draft.Title)
	if title == "" {
		return board.IssueRef{}, errors.New("github: a child issue needs a title")
	}

	node, err := a.readParent(ctx, parent, readRequest)
	if err != nil {
		return board.IssueRef{}, err
	}
	if node.Content == nil || node.Content.Repository.ID == "" {
		return board.IssueRef{}, fmt.Errorf(
			"%w: item %q has no issue to create a child under", board.ErrItemAbsent, parent.Item)
	}

	var input createIssueVariables
	input.Input.RepositoryID = node.Content.Repository.ID
	input.Input.Title = title
	input.Input.Body = withMarker(draft.Body, marker)
	var created createIssueData
	if err := a.execute(ctx, createIssueMutation, input, &created, mutationRequest); err != nil {
		return board.IssueRef{}, err
	}
	if created.CreateIssue.Issue == nil || created.CreateIssue.Issue.ID == "" {
		// The mutation was accepted but named no issue: the platform cannot
		// tell whether one exists, so this is unconfirmed, not absent.
		return board.IssueRef{}, fmt.Errorf("%w: createIssue returned no issue", board.ErrUnconfirmed)
	}
	issue := created.CreateIssue.Issue

	// The confirmation read is what makes the marker true: an issue the model
	// can search for is one the platform can find after a retry.
	after, err := a.readIssue(ctx, issue.ID, mutationRequest)
	if err != nil {
		// The create may have landed; a confirmation read that cannot complete
		// leaves the caller unable to tell, which is what unconfirmed means.
		return board.IssueRef{}, fmt.Errorf("%w: confirming issue %q: %v", board.ErrUnconfirmed, issue.ID, err)
	}
	if !carriesMarker(after.Body, marker) {
		return board.IssueRef{}, fmt.Errorf(
			"%w: issue %q does not carry marker %q after creation", board.ErrUnconfirmed, issue.ID, marker)
	}
	return board.IssueRef{ID: after.ID, Number: after.Number, URL: after.URL}, nil
}

// markerPrefix starts the one line that identifies a child issue. A body that
// already carries a line with this prefix is stripped of it before the
// platform's own marker is appended, so no model-written text can stand in for
// the marker.
const markerPrefix = "Child-Key: "

// AddItemToProject adds the issue to the parent's project and confirms the new
// item by reading it back: the item must belong to the project and carry the
// issue as its content.
func (a *Adapter) AddItemToProject(ctx context.Context, parent board.ItemRef, issue board.IssueRef) (board.ItemRef, error) {
	if strings.TrimSpace(issue.ID) == "" {
		return board.ItemRef{}, errors.New("github: add an issue to a project needs the issue id")
	}
	node, err := a.readParent(ctx, parent, readRequest)
	if err != nil {
		return board.ItemRef{}, err
	}

	var input addItemVariables
	input.Input.ProjectID = node.Project.ID
	input.Input.ContentID = issue.ID
	var added addItemData
	if err := a.execute(ctx, addItemMutation, input, &added, mutationRequest); err != nil {
		return board.ItemRef{}, err
	}
	if added.AddItem.Item == nil || added.AddItem.Item.ID == "" {
		return board.ItemRef{}, fmt.Errorf("%w: addProjectV2ItemById returned no item", board.ErrUnconfirmed)
	}

	after, err := a.readItemContent(ctx, added.AddItem.Item.ID, mutationRequest)
	if err != nil {
		return board.ItemRef{}, fmt.Errorf(
			"%w: confirming item %q: %v", board.ErrUnconfirmed, added.AddItem.Item.ID, err)
	}
	if after.Content == nil || after.Content.ID != issue.ID {
		return board.ItemRef{}, fmt.Errorf(
			"%w: item %q carries another content after the add", board.ErrUnconfirmed, added.AddItem.Item.ID)
	}
	if strconv.Itoa(after.Project.Number) != parent.Board {
		return board.ItemRef{}, fmt.Errorf(
			"%w: item %q landed on project %d, not %q",
			board.ErrUnconfirmed, added.AddItem.Item.ID, after.Project.Number, parent.Board)
	}
	return board.ItemRef{Board: parent.Board, Item: added.AddItem.Item.ID}, nil
}

// LinkParent makes the child a sub-issue of the parent's issue. A child already
// linked is a no-op, so a retried materialization does not ask the tracker
// twice, and a link that cannot be read back is ErrUnconfirmed.
func (a *Adapter) LinkParent(ctx context.Context, parent board.ItemRef, child board.IssueRef) error {
	if strings.TrimSpace(child.ID) == "" {
		return errors.New("github: linking a child needs the child issue id")
	}
	node, err := a.readParent(ctx, parent, readRequest)
	if err != nil {
		return err
	}
	if node.Content == nil || node.Content.ID == "" {
		return fmt.Errorf("%w: item %q has no issue to link a child under", board.ErrItemAbsent, parent.Item)
	}
	parentIssue := node.Content.ID

	linked, err := a.readSubIssues(ctx, parentIssue, readRequest)
	if err != nil {
		return err
	}
	if linked.has(child.ID) {
		return nil
	}

	var input addSubIssueVariables
	input.Input.IssueID = parentIssue
	input.Input.SubIssueID = child.ID
	if err := a.execute(ctx, addSubIssueMutation, input, &struct{}{}, mutationRequest); err != nil {
		return err
	}

	// The link may have landed even if this confirmation read cannot complete,
	// so a failure here is unconfirmed, not a retryable read error.
	after, err := a.readSubIssues(ctx, parentIssue, mutationRequest)
	if err != nil {
		return fmt.Errorf("%w: confirming the link of %q: %v", board.ErrUnconfirmed, child.ID, err)
	}
	if !after.has(child.ID) {
		return fmt.Errorf(
			"%w: issue %q is not a sub-issue of %q after linking", board.ErrUnconfirmed, child.ID, parentIssue)
	}
	return nil
}

// FindChild searches the parent card's repository for an issue whose body
// carries marker, and reports whether that issue is already on the project.
//
// Search is a hint, not the answer: the adapter re-checks the marker on the
// issue body it gets back, because a tracker's search is fuzzy about
// punctuation and a near-miss must not be mistaken for the child.
func (a *Adapter) FindChild(ctx context.Context, parent board.ItemRef, marker string) (board.Child, bool, error) {
	trimmed := strings.TrimSpace(marker)
	if trimmed == "" {
		return board.Child{}, false, board.ErrMarkerRequired
	}
	node, err := a.readParent(ctx, parent, readRequest)
	if err != nil {
		return board.Child{}, false, err
	}
	if node.Content == nil || node.Content.Repository.NameWithOwner == "" {
		return board.Child{}, false, fmt.Errorf(
			"%w: item %q has no issue to search beside", board.ErrItemAbsent, parent.Item)
	}

	var vars searchIssuesVariables
	vars.Query = fmt.Sprintf(`repo:%s in:body "%s"`, node.Content.Repository.NameWithOwner, trimmed)
	var found searchIssuesData
	if err := a.execute(ctx, searchIssuesQuery, vars, &found, readRequest); err != nil {
		return board.Child{}, false, err
	}
	project := strconv.Itoa(node.Project.Number)
	for _, issue := range found.Search.Nodes {
		if issue == nil || !carriesMarker(issue.Body, trimmed) {
			continue
		}
		child := board.Child{Issue: board.IssueRef{ID: issue.ID, Number: issue.Number, URL: issue.URL}}
		for _, item := range issue.ProjectItems.Nodes {
			if strconv.Itoa(item.Project.Number) != project {
				continue
			}
			child.Item = board.ItemRef{Board: project, Item: item.ID}
			child.OnProject = true
		}
		return child, true, nil
	}
	return board.Child{}, false, nil
}

// readParent reads the parent card and the issue behind it: the repository a
// child is created in, the project it is added to, and the issue it is linked
// under all come from here, so no workspace setting is needed.
func (a *Adapter) readParent(ctx context.Context, ref board.ItemRef, kind requestKind) (parentNode, error) {
	var data parentData
	if err := a.execute(ctx, parentIssueQuery, itemVariables{Item: ref.Item}, &data, kind); err != nil {
		return parentNode{}, err
	}
	if data.Item == nil || data.Item.ID == "" || data.Item.Project.ID == "" {
		return parentNode{}, fmt.Errorf("%w: %q", board.ErrItemAbsent, ref.Item)
	}
	if strconv.Itoa(data.Item.Project.Number) != ref.Board {
		return parentNode{}, fmt.Errorf(
			"%w: item %q belongs to project %d, not %q",
			board.ErrItemAbsent, ref.Item, data.Item.Project.Number, ref.Board,
		)
	}
	return *data.Item, nil
}

// readIssue reads one issue back.
func (a *Adapter) readIssue(ctx context.Context, id string, kind requestKind) (issueNode, error) {
	var data issueData
	if err := a.execute(ctx, childIssueQuery, idVariables{Issue: id}, &data, kind); err != nil {
		return issueNode{}, err
	}
	if data.Node == nil || data.Node.ID == "" {
		return issueNode{}, fmt.Errorf("%w: issue %q", board.ErrItemAbsent, id)
	}
	return *data.Node, nil
}

// readItemContent reads one project item's content id, which is what confirms
// an add.
func (a *Adapter) readItemContent(ctx context.Context, id string, kind requestKind) (itemContentNode, error) {
	var data itemContentData
	if err := a.execute(ctx, itemContentQuery, itemVariables{Item: id}, &data, kind); err != nil {
		return itemContentNode{}, err
	}
	if data.Item == nil || data.Item.ID == "" {
		return itemContentNode{}, fmt.Errorf("%w: item %q", board.ErrItemAbsent, id)
	}
	return *data.Item, nil
}

// readSubIssues reads the parent issue's sub-issues.
func (a *Adapter) readSubIssues(ctx context.Context, id string, kind requestKind) (subIssues, error) {
	var data subIssuesData
	if err := a.execute(ctx, subIssuesQuery, idVariables{Issue: id}, &data, kind); err != nil {
		return subIssues{}, err
	}
	if data.Node == nil || data.Node.ID == "" {
		return subIssues{}, fmt.Errorf("%w: issue %q", board.ErrItemAbsent, id)
	}
	return data.Node.SubIssues, nil
}

// carriesMarker reports whether a line of the body is exactly the marker. A
// substring test would let one child key match another that extends it
// (impl against implementation), which is the duplicate this check prevents.
func carriesMarker(body, marker string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// withMarker puts the marker in the body exactly once.
func withMarker(body, marker string) string {
	kept := make([]string, 0, 8)
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), markerPrefix) {
			continue
		}
		kept = append(kept, line)
	}
	trimmed := strings.TrimSpace(strings.Join(kept, "\n"))
	if trimmed == "" {
		return marker
	}
	return trimmed + "\n\n" + marker
}

func (s subIssues) has(id string) bool {
	for _, node := range s.Nodes {
		if node.ID == id {
			return true
		}
	}
	return false
}

type parentData struct {
	Item *parentNode `json:"item"`
}

type parentNode struct {
	ID      string       `json:"id"`
	Project project      `json:"project"`
	Content *parentIssue `json:"content"`
}

type parentIssue struct {
	ID         string     `json:"id"`
	Number     int        `json:"number"`
	URL        string     `json:"url"`
	Repository repository `json:"repository"`
}

type repository struct {
	ID            string `json:"id"`
	NameWithOwner string `json:"nameWithOwner"`
}

type issueData struct {
	Node *issueNode `json:"node"`
}

type issueNode struct {
	ID           string     `json:"id"`
	Number       int        `json:"number"`
	URL          string     `json:"url"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	ProjectItems subItems   `json:"projectItems"`
	SubIssues    subIssues  `json:"subIssues"`
	Repository   repository `json:"repository"`
}

// contentID is the content node of a project item as an add confirms it.
type contentID struct {
	ID string `json:"id"`
}

type subItems struct {
	Nodes []struct {
		ID      string  `json:"id"`
		Project project `json:"project"`
	} `json:"nodes"`
}

type subIssues struct {
	Nodes []struct {
		ID string `json:"id"`
	} `json:"nodes"`
}

type itemContentData struct {
	Item *itemContentNode `json:"item"`
}

type itemContentNode struct {
	ID      string     `json:"id"`
	Project project    `json:"project"`
	Content *contentID `json:"content"`
}

type searchIssuesData struct {
	Search struct {
		Nodes []*issueNode `json:"nodes"`
	} `json:"search"`
}

type createIssueData struct {
	CreateIssue struct {
		Issue *issueNode `json:"issue"`
	} `json:"createIssue"`
}

type addItemData struct {
	AddItem struct {
		Item *struct {
			ID string `json:"id"`
		} `json:"item"`
	} `json:"addProjectV2ItemById"`
}

type subIssuesData struct {
	Node *issueNode `json:"node"`
}

type idVariables struct {
	Issue string `json:"issue"`
}

type searchIssuesVariables struct {
	Query string `json:"q"`
}

type createIssueVariables struct {
	Input struct {
		RepositoryID string `json:"repositoryId"`
		Title        string `json:"title"`
		Body         string `json:"body"`
	} `json:"input"`
}

type addItemVariables struct {
	Input struct {
		ProjectID string `json:"projectId"`
		ContentID string `json:"contentId"`
	} `json:"input"`
}

type addSubIssueVariables struct {
	Input struct {
		IssueID    string `json:"issueId"`
		SubIssueID string `json:"subIssueId"`
	} `json:"input"`
}

const parentIssueQuery = `query ParentIssue($item: ID!) {
  item: node(id: $item) {
    ... on ProjectV2Item {
      id
      project {
        id
        number
      }
      content {
        ... on Issue {
          id
          number
          url
          repository {
            id
            nameWithOwner
          }
        }
      }
    }
  }
}`

const childIssueQuery = `query ChildIssue($issue: ID!) {
  node(id: $issue) {
    ... on Issue {
      id
      number
      url
      body
    }
  }
}`

const itemContentQuery = `query ItemContent($item: ID!) {
  item: node(id: $item) {
    ... on ProjectV2Item {
      id
      project {
        id
        number
      }
      content {
        ... on Issue {
          id
        }
        ... on PullRequest {
          id
        }
        ... on DraftIssue {
          id
        }
      }
    }
  }
}`

const subIssuesQuery = `query SubIssues($issue: ID!) {
  node(id: $issue) {
    ... on Issue {
      id
      subIssues(first: 100) {
        nodes {
          id
        }
      }
    }
  }
}`

const searchIssuesQuery = `query SearchIssues($q: String!) {
  search(query: $q, type: ISSUE, first: 20) {
    nodes {
      ... on Issue {
        id
        number
        url
        title
        body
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
  }
}`

const createIssueMutation = `mutation CreateIssue($input: CreateIssueInput!) {
  createIssue(input: $input) {
    issue {
      id
      number
      url
    }
  }
}`

const addItemMutation = `mutation AddItem($input: AddProjectV2ItemByIdInput!) {
  addProjectV2ItemById(input: $input) {
    item {
      id
    }
  }
}`

const addSubIssueMutation = `mutation AddSubIssue($input: AddSubIssueInput!) {
  addSubIssue(input: $input) {
    issue {
      id
    }
    subIssue {
      id
    }
  }
}`
