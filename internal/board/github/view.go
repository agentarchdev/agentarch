package github

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board"
)

// ViewLayout is a GitHub Projects v2 view layout. The values are the GraphQL
// enum members, not the CLI's lower-case names.
type ViewLayout string

const (
	ViewLayoutBoard   ViewLayout = "BOARD_LAYOUT"
	ViewLayoutTable   ViewLayout = "TABLE_LAYOUT"
	ViewLayoutRoadmap ViewLayout = "ROADMAP_LAYOUT"
)

// ParseViewLayout accepts the CLI's layout names and returns the GraphQL enum
// member. It rejects anything else instead of guessing a layout.
func ParseViewLayout(raw string) (ViewLayout, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "board":
		return ViewLayoutBoard, nil
	case "table":
		return ViewLayoutTable, nil
	case "roadmap":
		return ViewLayoutRoadmap, nil
	default:
		return "", fmt.Errorf("github: unknown view layout %q (want board, table, or roadmap)", raw)
	}
}

// ViewSpec is one desired project view. Filter is optional; an empty filter
// means the view shows every item.
type ViewSpec struct {
	ProjectNumber int
	Name          string
	Layout        ViewLayout
	Filter        string
}

// View is the project view GitHub created or updated.
type View struct {
	ID      string
	Number  int
	Created bool
	// Updated is set by board-init when an existing view's layout changed.
	Updated bool
}

// ViewPlan is the GraphQL a dry run would send. Lookup runs first; Create
// applies when no view has the name and Update applies when one does. It is
// returned without contacting GitHub.
type ViewPlan struct {
	Lookup string
	Create string
	Update string
}

// PlanView validates spec and returns the operations a real run would send.
func PlanView(spec ViewSpec) (ViewPlan, error) {
	if err := checkViewSpec(spec); err != nil {
		return ViewPlan{}, err
	}
	return ViewPlan{
		Lookup: projectViewsQuery,
		Create: createViewMutation,
		Update: updateViewMutation,
	}, nil
}

// UpsertView creates the named view or updates the view that already has that
// name. It never creates fields, options, or columns: those come from the
// project, and only a view is written here.
func (a *Adapter) UpsertView(ctx context.Context, spec ViewSpec) (View, error) {
	if err := checkViewSpec(spec); err != nil {
		return View{}, err
	}

	projectID, existing, err := a.findProjectView(ctx, spec.ProjectNumber, spec.Name)
	if err != nil {
		return View{}, err
	}
	if existing != nil {
		if err := a.updateView(ctx, existing.ID, spec); err != nil {
			return View{}, err
		}
		return View{ID: existing.ID, Number: existing.Number, Created: false}, nil
	}

	var input createViewVariables
	input.Input.ProjectID = projectID
	input.Input.Name = spec.Name
	input.Input.Layout = spec.Layout

	var data createViewData
	if err := a.execute(ctx, createViewMutation, input, &data, mutationRequest); err != nil {
		return View{}, err
	}
	created := data.CreateProjectV2View.ProjectV2View
	if created.ID == "" {
		return View{}, fmt.Errorf("%w: createProjectV2View returned no view", board.ErrUnconfirmed)
	}

	// CreateProjectV2ViewInput has no filter field, so a filtered view takes a
	// second mutation. A failure here leaves the view without its filter; the
	// next run finds it by name and updates it.
	if spec.Filter != "" {
		if err := a.updateView(ctx, created.ID, spec); err != nil {
			return View{}, err
		}
	}
	return View{ID: created.ID, Number: created.Number, Created: true}, nil
}

func checkViewSpec(spec ViewSpec) error {
	if spec.ProjectNumber <= 0 {
		return fmt.Errorf("github: project number must be positive, got %d", spec.ProjectNumber)
	}
	if strings.TrimSpace(spec.Name) == "" {
		return errors.New("github: view name is required")
	}
	switch spec.Layout {
	case ViewLayoutBoard, ViewLayoutTable, ViewLayoutRoadmap:
		return nil
	default:
		return fmt.Errorf("github: unknown view layout %q", spec.Layout)
	}
}

// findProjectView walks the project's views until it finds one named name. A
// missing project is named as such; any other GraphQL error stays loud.
func (a *Adapter) findProjectView(ctx context.Context, number int, name string) (string, *viewNode, error) {
	var cursor *string
	for {
		variables := projectViewsVariables{Number: number, Cursor: cursor}
		var data projectViewsData
		if err := a.execute(ctx, projectViewsQuery, variables, &data, readRequest); err != nil {
			return "", nil, err
		}
		project := data.Viewer.ProjectV2
		if project == nil || project.ID == "" {
			return "", nil, fmt.Errorf("github: project #%d was not found for the token's user", number)
		}
		for i := range project.Views.Nodes {
			if project.Views.Nodes[i].Name == name {
				return project.ID, &project.Views.Nodes[i], nil
			}
		}
		if !project.Views.PageInfo.HasNextPage {
			return project.ID, nil, nil
		}
		next := project.Views.PageInfo.EndCursor
		if next == "" {
			return "", nil, errors.New("github: project views page has no end cursor")
		}
		cursor = &next
	}
}

func (a *Adapter) updateView(ctx context.Context, viewID string, spec ViewSpec) error {
	var input updateViewVariables
	input.Input.ViewID = viewID
	input.Input.Name = spec.Name
	input.Input.Layout = spec.Layout
	input.Input.Filter = spec.Filter

	var data updateViewData
	if err := a.execute(ctx, updateViewMutation, input, &data, mutationRequest); err != nil {
		return err
	}
	if data.UpdateProjectV2View.ProjectV2View.ID == "" {
		return fmt.Errorf("%w: updateProjectV2View returned no view", board.ErrUnconfirmed)
	}
	return nil
}

type projectViewsVariables struct {
	Number int     `json:"number"`
	Cursor *string `json:"cursor,omitempty"`
}

type projectViewsData struct {
	Viewer struct {
		ProjectV2 *projectNode `json:"projectV2"`
	} `json:"viewer"`
}

type projectNode struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Views struct {
		Nodes    []viewNode `json:"nodes"`
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"views"`
}

type viewNode struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Number int    `json:"number"`
}

type createViewVariables struct {
	Input struct {
		ProjectID string     `json:"projectId"`
		Name      string     `json:"name"`
		Layout    ViewLayout `json:"layout"`
	} `json:"input"`
}

type createViewData struct {
	CreateProjectV2View struct {
		ProjectV2View struct {
			ID     string `json:"id"`
			Number int    `json:"number"`
		} `json:"projectV2View"`
	} `json:"createProjectV2View"`
}

type updateViewVariables struct {
	Input struct {
		ViewID string     `json:"viewId"`
		Name   string     `json:"name"`
		Layout ViewLayout `json:"layout"`
		Filter string     `json:"filter"`
	} `json:"input"`
}

type updateViewData struct {
	UpdateProjectV2View struct {
		ProjectV2View struct {
			ID string `json:"id"`
		} `json:"projectV2View"`
	} `json:"updateProjectV2View"`
}

const projectViewsQuery = `query ProjectViews($number: Int!, $cursor: String) {
  viewer {
    projectV2(number: $number) {
      id
      title
      views(first: 100, after: $cursor) {
        nodes {
          id
          name
          number
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

const createViewMutation = `mutation CreateView($input: CreateProjectV2ViewInput!) {
  createProjectV2View(input: $input) {
    projectV2View {
      id
      number
    }
  }
}`

const updateViewMutation = `mutation UpdateView($input: UpdateProjectV2ViewInput!) {
  updateProjectV2View(input: $input) {
    projectV2View {
      id
    }
  }
}`
