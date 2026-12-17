package github

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board"
)

// OwnerType is the kind of GitHub account that owns a Projects v2 project.
type OwnerType string

const (
	OwnerTypeUser OwnerType = "user"
	OwnerTypeOrg  OwnerType = "org"
)

// ParseOwnerType accepts the CLI's owner types and rejects anything else.
func ParseOwnerType(raw string) (OwnerType, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "user":
		return OwnerTypeUser, nil
	case "org", "organization":
		return OwnerTypeOrg, nil
	default:
		return "", fmt.Errorf("github: unknown owner type %q (want user or org)", raw)
	}
}

// InitSpec is the desired shape of a workspace board.
//
// Columns are the Status single-select options in their deterministic order:
// squad stage columns, then the workspace success and failure columns. Existing
// options and cards are preserved; missing options are appended. ViewLayout
// defaults to a board view.
type InitSpec struct {
	Owner         string
	OwnerType     OwnerType
	Title         string
	ProjectNumber int
	Columns       []string
	ViewName      string
	ViewLayout    ViewLayout
}

// InitPlan is the GraphQL a dry run would send. It is returned without
// contacting GitHub.
type InitPlan struct {
	OwnerLookup   string
	ProjectLookup string
	ProjectCreate string
	StatusLookup  string
	StatusCreate  string
	StatusUpdate  string
	ViewLookup    string
	ViewCreate    string
	ViewUpdate    string
}

// InitResult describes what EnsureBoard found and changed.
type InitResult struct {
	Owner              string
	OwnerType          OwnerType
	ProjectID          string
	ProjectNumber      int
	ProjectTitle       string
	ProjectCreated     bool
	StatusFieldID      string
	StatusFieldCreated bool
	ExistingOptions    []string
	AddedOptions       []string
	StatusOptions      []string
	ViewID             string
	ViewNumber         int
	ViewName           string
	ViewCreated        bool
	ViewUpdated        bool
}

// PlanBoardInit validates spec and returns the operations a real run would
// send, without contacting GitHub.
func PlanBoardInit(spec InitSpec) (InitPlan, error) {
	spec = withInitDefaults(spec)
	if err := checkInitSpec(spec); err != nil {
		return InitPlan{}, err
	}
	ownerLookup := userOwnerQuery
	if spec.OwnerType == OwnerTypeOrg {
		ownerLookup = orgOwnerQuery
	}
	projectLookup := userProjectsByTitleQuery
	if spec.OwnerType == OwnerTypeOrg {
		projectLookup = orgProjectsByTitleQuery
	}
	if spec.ProjectNumber > 0 {
		projectLookup = userProjectByNumberQuery
		if spec.OwnerType == OwnerTypeOrg {
			projectLookup = orgProjectByNumberQuery
		}
	}
	return InitPlan{
		OwnerLookup:   ownerLookup,
		ProjectLookup: projectLookup,
		ProjectCreate: createProjectMutation,
		StatusLookup:  projectFieldsQuery,
		StatusCreate:  createStatusFieldMutation,
		StatusUpdate:  updateStatusFieldMutation,
		ViewLookup:    projectViewsForInitQuery,
		ViewCreate:    createViewMutation,
		ViewUpdate:    updateViewMutation,
	}, nil
}

// EnsureBoard creates or ensures a Projects v2 project for an explicit owner,
// its Status single-select options, and the board view.
//
// It is idempotent and non-destructive: it finds the existing project by
// number or title, preserves existing Status options and cards, appends only
// missing options, never deletes or renames an option, and leaves an existing
// view with the desired layout untouched (including its filter).
func (a *Adapter) EnsureBoard(ctx context.Context, spec InitSpec) (InitResult, error) {
	spec = withInitDefaults(spec)
	if err := checkInitSpec(spec); err != nil {
		return InitResult{}, err
	}

	ownerID, err := a.findOwner(ctx, spec.Owner, spec.OwnerType)
	if err != nil {
		return InitResult{}, err
	}

	result := InitResult{
		Owner:     spec.Owner,
		OwnerType: spec.OwnerType,
		ViewName:  spec.ViewName,
	}

	project, err := a.findProject(ctx, spec)
	if err != nil {
		return InitResult{}, err
	}
	if project == nil {
		created, err := a.createProject(ctx, ownerID, spec.Title)
		if err != nil {
			return InitResult{}, err
		}
		project = created
		result.ProjectCreated = true
	}
	result.ProjectID = project.ID
	result.ProjectNumber = project.Number
	result.ProjectTitle = project.Title

	field, err := a.findStatusField(ctx, project.ID)
	if err != nil {
		return InitResult{}, err
	}
	switch {
	case field == nil:
		created, err := a.createStatusField(ctx, project.ID, spec.Columns)
		if err != nil {
			return InitResult{}, err
		}
		result.StatusFieldID = created.ID
		result.StatusFieldCreated = true
		result.StatusOptions = optionNames(created.Options)
	case field.ID == "":
		return InitResult{}, fmt.Errorf("%w: Status field read-back carried no id", board.ErrUnconfirmed)
	default:
		existing := optionNames(field.Options)
		result.StatusFieldID = field.ID
		result.ExistingOptions = existing
		if err := checkUniqueOptions(field.Options); err != nil {
			return InitResult{}, err
		}
		missing := missingOptions(spec.Columns, field.Options)
		if len(missing) == 0 {
			result.StatusOptions = existing
		} else {
			updated, err := a.updateStatusField(ctx, field, missing, spec.Columns)
			if err != nil {
				return InitResult{}, err
			}
			result.AddedOptions = missing
			result.StatusOptions = optionNames(updated.Options)
		}
	}

	view, err := a.ensureBoardView(ctx, project.ID, spec)
	if err != nil {
		return InitResult{}, err
	}
	result.ViewID = view.ID
	result.ViewNumber = view.Number
	result.ViewCreated = view.Created
	result.ViewUpdated = view.Updated
	return result, nil
}

func withInitDefaults(spec InitSpec) InitSpec {
	spec.Owner = strings.TrimSpace(spec.Owner)
	spec.Title = strings.TrimSpace(spec.Title)
	spec.ViewName = strings.TrimSpace(spec.ViewName)
	if spec.ViewName == "" {
		spec.ViewName = "Board"
	}
	if spec.ViewLayout == "" {
		spec.ViewLayout = ViewLayoutBoard
	}
	columns := make([]string, 0, len(spec.Columns))
	for _, column := range spec.Columns {
		if trimmed := strings.TrimSpace(column); trimmed != "" {
			columns = append(columns, trimmed)
		}
	}
	spec.Columns = columns
	return spec
}

func checkInitSpec(spec InitSpec) error {
	if spec.Owner == "" {
		return errors.New("github: an owner login is required")
	}
	if strings.ContainsAny(spec.Owner, " \t\r\n") {
		return fmt.Errorf("github: owner %q must not contain whitespace", spec.Owner)
	}
	switch spec.OwnerType {
	case OwnerTypeUser, OwnerTypeOrg:
	default:
		return fmt.Errorf("github: unknown owner type %q (want user or org)", spec.OwnerType)
	}
	if spec.ProjectNumber < 0 {
		return fmt.Errorf("github: project number must be positive, got %d", spec.ProjectNumber)
	}
	if spec.ProjectNumber == 0 && spec.Title == "" {
		return errors.New("github: a project title or number is required")
	}
	if len(spec.Columns) == 0 {
		return errors.New("github: at least one Status column is required")
	}
	seen := make(map[string]bool, len(spec.Columns))
	for _, column := range spec.Columns {
		if err := checkStatusColumn(column); err != nil {
			return err
		}
		if seen[column] {
			return fmt.Errorf("github: duplicate Status column %q", column)
		}
		seen[column] = true
	}
	if err := checkViewSpec(ViewSpec{ProjectNumber: 1, Name: spec.ViewName, Layout: spec.ViewLayout}); err != nil {
		return err
	}
	return nil
}

// checkStatusColumn applies the loader's column rules: a column is non-empty,
// may contain internal spaces (GitHub's own default option is "In Progress"),
// may not contain "/" because attempt keys are written
// "<column>/<attempt>", and must not carry control characters.
func checkStatusColumn(column string) error {
	if column == "" {
		return errors.New("github: Status column name is required")
	}
	if strings.Contains(column, "/") {
		return fmt.Errorf("github: Status column %q must not contain %q: attempt keys are written \"<column>/<attempt>\"", column, "/")
	}
	for _, r := range column {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("github: Status column %q must not contain control characters", column)
		}
	}
	return nil
}

func (a *Adapter) findOwner(ctx context.Context, login string, ownerType OwnerType) (string, error) {
	if ownerType == OwnerTypeUser {
		var user initOwnerUserData
		if err := a.execute(ctx, userOwnerQuery, initOwnerVariables{Login: login}, &user, readRequest); err != nil {
			return "", err
		}
		if user.User != nil && user.User.ID != "" {
			return user.User.ID, nil
		}
		// A null user is either a missing login or an organization. Ask the
		// other type once so a wrong --owner-type gets a precise message.
		var org initOwnerOrgData
		if err := a.execute(ctx, orgOwnerQuery, initOwnerVariables{Login: login}, &org, readRequest); err != nil {
			return "", err
		}
		if org.Organization != nil && org.Organization.ID != "" {
			return "", fmt.Errorf("github: %q is an organization, not a user; pass --owner-type org", login)
		}
		return "", fmt.Errorf("github: user %q was not found; check --owner and --owner-type", login)
	}
	if ownerType == OwnerTypeOrg {
		var org initOwnerOrgData
		if err := a.execute(ctx, orgOwnerQuery, initOwnerVariables{Login: login}, &org, readRequest); err != nil {
			return "", err
		}
		if org.Organization != nil && org.Organization.ID != "" {
			return org.Organization.ID, nil
		}
		var user initOwnerUserData
		if err := a.execute(ctx, userOwnerQuery, initOwnerVariables{Login: login}, &user, readRequest); err != nil {
			return "", err
		}
		if user.User != nil && user.User.ID != "" {
			return "", fmt.Errorf("github: %q is a user, not an organization; pass --owner-type user", login)
		}
		return "", fmt.Errorf("github: organization %q was not found; check --owner and --owner-type", login)
	}
	return "", fmt.Errorf("github: unknown owner type %q", ownerType)
}

func (a *Adapter) findProject(ctx context.Context, spec InitSpec) (*initProject, error) {
	if spec.ProjectNumber > 0 {
		query := userProjectByNumberQuery
		if spec.OwnerType == OwnerTypeOrg {
			query = orgProjectByNumberQuery
		}
		var data initProjectByNumberData
		if err := a.execute(ctx, query, initProjectByNumberVariables{
			Login: spec.Owner, Number: spec.ProjectNumber,
		}, &data, readRequest); err != nil {
			return nil, err
		}
		project := projectFromOwnerData(spec.OwnerType, data)
		if project == nil || project.ID == "" {
			return nil, fmt.Errorf("github: project #%d was not found for %s %q",
				spec.ProjectNumber, ownerLabel(spec.OwnerType), spec.Owner)
		}
		if spec.Title != "" && !strings.EqualFold(project.Title, spec.Title) {
			return nil, fmt.Errorf("github: project #%d is titled %q, not %q",
				spec.ProjectNumber, project.Title, spec.Title)
		}
		return project, nil
	}

	query := userProjectsByTitleQuery
	if spec.OwnerType == OwnerTypeOrg {
		query = orgProjectsByTitleQuery
	}
	var cursor *string
	var matches []initProject
	for {
		var data initProjectsByTitleData
		if err := a.execute(ctx, query, initProjectsVariables{
			Login: spec.Owner, Cursor: cursor,
		}, &data, readRequest); err != nil {
			return nil, err
		}
		owner := projectsFromOwnerData(spec.OwnerType, data)
		if owner == nil {
			return nil, fmt.Errorf("github: %s %q was not found; check --owner and --owner-type",
				ownerLabel(spec.OwnerType), spec.Owner)
		}
		for i := range owner.ProjectsV2.Nodes {
			if owner.ProjectsV2.Nodes[i].Title == spec.Title {
				matches = append(matches, owner.ProjectsV2.Nodes[i])
			}
		}
		if !owner.ProjectsV2.PageInfo.HasNextPage {
			break
		}
		if owner.ProjectsV2.PageInfo.EndCursor == "" {
			return nil, errors.New("github: projects page has no end cursor")
		}
		next := owner.ProjectsV2.PageInfo.EndCursor
		cursor = &next
	}
	switch len(matches) {
	case 0:
		return nil, nil
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("github: %d projects are titled %q for %s %q; pass --project <number>",
			len(matches), spec.Title, ownerLabel(spec.OwnerType), spec.Owner)
	}
}

func (a *Adapter) createProject(ctx context.Context, ownerID, title string) (*initProject, error) {
	var input initCreateProjectVariables
	input.Input.OwnerID = ownerID
	input.Input.Title = title
	var data initCreateProjectData
	if err := a.execute(ctx, createProjectMutation, input, &data, strictMutationRequest); err != nil {
		return nil, err
	}
	created := data.CreateProjectV2.ProjectV2
	if created == nil || created.ID == "" || created.Number == 0 {
		return nil, fmt.Errorf("%w: createProjectV2 returned no project", board.ErrUnconfirmed)
	}
	return created, nil
}

func (a *Adapter) findStatusField(ctx context.Context, projectID string) (*initFieldNode, error) {
	var cursor *string
	for {
		var data initFieldsData
		if err := a.execute(ctx, projectFieldsQuery, initNodeVariables{
			Project: projectID, Cursor: cursor,
		}, &data, readRequest); err != nil {
			return nil, err
		}
		if data.Node == nil || data.Node.ID == "" {
			return nil, fmt.Errorf("github: project %q was not found while reading fields", projectID)
		}
		for i := range data.Node.Fields.Nodes {
			node := &data.Node.Fields.Nodes[i]
			if node.Name != columnField {
				continue
			}
			if node.TypeName != "ProjectV2SingleSelectField" {
				return nil, fmt.Errorf(
					"github: project has a %s field named %q, not a single-select field; rename or delete it in GitHub",
					node.TypeName, columnField)
			}
			return node, nil
		}
		if !data.Node.Fields.PageInfo.HasNextPage {
			return nil, nil
		}
		if data.Node.Fields.PageInfo.EndCursor == "" {
			return nil, errors.New("github: project fields page has no end cursor")
		}
		next := data.Node.Fields.PageInfo.EndCursor
		cursor = &next
	}
}

func (a *Adapter) createStatusField(ctx context.Context, projectID string, columns []string) (*initFieldNode, error) {
	options := make([]initOptionInput, 0, len(columns))
	for i, column := range columns {
		options = append(options, initOptionInput{
			Name:  column,
			Color: optionColor(i),
		})
	}
	var input initCreateFieldVariables
	input.Input.ProjectID = projectID
	input.Input.DataType = "SINGLE_SELECT"
	input.Input.Name = columnField
	input.Input.SingleSelectOptions = options
	var data initCreateFieldData
	if err := a.execute(ctx, createStatusFieldMutation, input, &data, strictMutationRequest); err != nil {
		return nil, err
	}
	created := data.CreateProjectV2Field.ProjectV2Field
	if created == nil || created.ID == "" {
		return nil, fmt.Errorf("%w: createProjectV2Field returned no Status field", board.ErrUnconfirmed)
	}
	if err := confirmOptions(created.Options, nil, columns); err != nil {
		return nil, err
	}
	return created, nil
}

func (a *Adapter) updateStatusField(ctx context.Context, existing *initFieldNode, missing, desired []string) (*initFieldNode, error) {
	options := make([]initOptionInput, 0, len(existing.Options)+len(missing))
	existingNames := make([]string, 0, len(existing.Options))
	for _, option := range existing.Options {
		existingNames = append(existingNames, option.Name)
		options = append(options, initOptionInput{
			ID:          option.ID,
			Name:        option.Name,
			Color:       option.Color,
			Description: option.Description,
		})
	}
	for _, name := range missing {
		options = append(options, initOptionInput{
			Name:  name,
			Color: optionColor(desiredIndex(desired, name)),
		})
	}
	var input initUpdateFieldVariables
	input.Input.FieldID = existing.ID
	input.Input.SingleSelectOptions = options
	var data initUpdateFieldData
	if err := a.execute(ctx, updateStatusFieldMutation, input, &data, strictMutationRequest); err != nil {
		return nil, err
	}
	updated := data.UpdateProjectV2Field.ProjectV2Field
	if updated == nil || updated.ID == "" {
		return nil, fmt.Errorf("%w: updateProjectV2Field returned no Status field", board.ErrUnconfirmed)
	}
	if err := confirmOptions(updated.Options, existingNames, missing); err != nil {
		return nil, err
	}
	return updated, nil
}

// confirmOptions checks that the mutation response carries every option that
// had to survive plus every option that was meant to be added. GitHub applies
// updateProjectV2Field's option list as a replacement; a response that lost an
// existing option means the mutation did not preserve the board, which is
// unconfirmed rather than a success.
func confirmOptions(options []initOption, existing, wanted []string) error {
	present := make(map[string]bool, len(options))
	for _, option := range options {
		present[option.Name] = true
	}
	for _, name := range append(append([]string(nil), existing...), wanted...) {
		if !present[name] {
			return fmt.Errorf("%w: Status field is missing option %q after the mutation", board.ErrUnconfirmed, name)
		}
	}
	return nil
}

func (a *Adapter) ensureBoardView(ctx context.Context, projectID string, spec InitSpec) (View, error) {
	existing, err := a.findBoardView(ctx, projectID, spec.ViewName)
	if err != nil {
		return View{}, err
	}
	if existing == nil {
		var input createViewVariables
		input.Input.ProjectID = projectID
		input.Input.Name = spec.ViewName
		input.Input.Layout = spec.ViewLayout
		var data createViewData
		if err := a.execute(ctx, createViewMutation, input, &data, strictMutationRequest); err != nil {
			return View{}, err
		}
		created := data.CreateProjectV2View.ProjectV2View
		if created.ID == "" {
			return View{}, fmt.Errorf("%w: createProjectV2View returned no view", board.ErrUnconfirmed)
		}
		return View{ID: created.ID, Number: created.Number, Created: true}, nil
	}
	if existing.Layout == string(spec.ViewLayout) {
		return View{ID: existing.ID, Number: existing.Number}, nil
	}
	// Change only the layout; the view's filter and name are preserved.
	var input updateViewVariables
	input.Input.ViewID = existing.ID
	input.Input.Name = existing.Name
	input.Input.Layout = spec.ViewLayout
	input.Input.Filter = existing.Filter
	var data updateViewData
	if err := a.execute(ctx, updateViewMutation, input, &data, strictMutationRequest); err != nil {
		return View{}, err
	}
	if data.UpdateProjectV2View.ProjectV2View.ID == "" {
		return View{}, fmt.Errorf("%w: updateProjectV2View returned no view", board.ErrUnconfirmed)
	}
	return View{ID: existing.ID, Number: existing.Number, Updated: true}, nil
}

func (a *Adapter) findBoardView(ctx context.Context, projectID, name string) (*initView, error) {
	var cursor *string
	var match *initView
	for {
		var data initViewsData
		if err := a.execute(ctx, projectViewsForInitQuery, initNodeVariables{
			Project: projectID, Cursor: cursor,
		}, &data, readRequest); err != nil {
			return nil, err
		}
		if data.Node == nil || data.Node.ID == "" {
			return nil, fmt.Errorf("github: project %q was not found while reading views", projectID)
		}
		for i := range data.Node.Views.Nodes {
			node := &data.Node.Views.Nodes[i]
			if node.Name != name {
				continue
			}
			if match != nil {
				return nil, fmt.Errorf("github: project has more than one view named %q", name)
			}
			match = node
		}
		if !data.Node.Views.PageInfo.HasNextPage {
			return match, nil
		}
		if data.Node.Views.PageInfo.EndCursor == "" {
			return nil, errors.New("github: project views page has no end cursor")
		}
		next := data.Node.Views.PageInfo.EndCursor
		cursor = &next
	}
}

func checkUniqueOptions(options []initOption) error {
	seen := make(map[string]bool, len(options))
	for _, option := range options {
		if seen[option.Name] {
			return fmt.Errorf("github: Status field has duplicate option %q; resolve it in GitHub before rerunning", option.Name)
		}
		seen[option.Name] = true
	}
	return nil
}

func missingOptions(desired []string, existing []initOption) []string {
	present := make(map[string]bool, len(existing))
	for _, option := range existing {
		present[option.Name] = true
	}
	missing := make([]string, 0, len(desired))
	for _, name := range desired {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func optionNames(options []initOption) []string {
	names := make([]string, 0, len(options))
	for _, option := range options {
		names = append(names, option.Name)
	}
	return names
}

func desiredIndex(desired []string, name string) int {
	for i, candidate := range desired {
		if candidate == name {
			return i
		}
	}
	return 0
}

var initOptionPalette = []string{"GRAY", "BLUE", "GREEN", "YELLOW", "ORANGE", "PINK", "PURPLE", "RED"}

func optionColor(index int) string {
	if index < 0 {
		index = 0
	}
	return initOptionPalette[index%len(initOptionPalette)]
}

func ownerLabel(ownerType OwnerType) string {
	if ownerType == OwnerTypeOrg {
		return "organization"
	}
	return "user"
}

// GraphQL shapes below mirror the Projects v2 schema. Inline fragments on the
// ProjectV2FieldConfiguration unions are unnamed in the payload, so a struct
// with the union members' fields decodes either a field or a view node.

type initOwnerUserData struct {
	User *initOwner `json:"user"`
}

type initOwnerOrgData struct {
	Organization *initOwner `json:"organization"`
}

type initOwner struct {
	ID    string `json:"id"`
	Login string `json:"login"`
}

type initProject struct {
	ID     string `json:"id"`
	Number int    `json:"number"`
	Title  string `json:"title"`
}

type initProjectByNumberData struct {
	User         *initProjectOwner `json:"user"`
	Organization *initProjectOwner `json:"organization"`
}

type initProjectOwner struct {
	ProjectV2 *initProject `json:"projectV2"`
}

func projectFromOwnerData(ownerType OwnerType, data initProjectByNumberData) *initProject {
	if ownerType == OwnerTypeOrg {
		if data.Organization != nil {
			return data.Organization.ProjectV2
		}
		return nil
	}
	if data.User != nil {
		return data.User.ProjectV2
	}
	return nil
}

type initPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type initProjectsByTitleData struct {
	User         *initProjectsOwner `json:"user"`
	Organization *initProjectsOwner `json:"organization"`
}

type initProjectsOwner struct {
	ProjectsV2 struct {
		Nodes    []initProject `json:"nodes"`
		PageInfo initPageInfo  `json:"pageInfo"`
	} `json:"projectsV2"`
}

func projectsFromOwnerData(ownerType OwnerType, data initProjectsByTitleData) *initProjectsOwner {
	if ownerType == OwnerTypeOrg {
		return data.Organization
	}
	return data.User
}

type initFieldsData struct {
	Node *initFieldsNode `json:"node"`
}

type initFieldsNode struct {
	ID     string `json:"id"`
	Fields struct {
		Nodes    []initFieldNode `json:"nodes"`
		PageInfo initPageInfo    `json:"pageInfo"`
	} `json:"fields"`
}

type initFieldNode struct {
	TypeName string       `json:"__typename"`
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Options  []initOption `json:"options"`
}

type initOption struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type initViewsData struct {
	Node *initViewsNode `json:"node"`
}

type initViewsNode struct {
	ID    string `json:"id"`
	Views struct {
		Nodes    []initView   `json:"nodes"`
		PageInfo initPageInfo `json:"pageInfo"`
	} `json:"views"`
}

type initView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Number int    `json:"number"`
	Layout string `json:"layout"`
	Filter string `json:"filter"`
}

type initOwnerVariables struct {
	Login string `json:"login"`
}

type initProjectByNumberVariables struct {
	Login  string `json:"login"`
	Number int    `json:"number"`
}

type initProjectsVariables struct {
	Login  string  `json:"login"`
	Cursor *string `json:"cursor,omitempty"`
}

type initNodeVariables struct {
	Project string  `json:"project"`
	Cursor  *string `json:"cursor,omitempty"`
}

type initOptionInput struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type initCreateProjectVariables struct {
	Input struct {
		OwnerID string `json:"ownerId"`
		Title   string `json:"title"`
	} `json:"input"`
}

type initCreateProjectData struct {
	CreateProjectV2 struct {
		ProjectV2 *initProject `json:"projectV2"`
	} `json:"createProjectV2"`
}

type initCreateFieldVariables struct {
	Input struct {
		ProjectID           string            `json:"projectId"`
		DataType            string            `json:"dataType"`
		Name                string            `json:"name"`
		SingleSelectOptions []initOptionInput `json:"singleSelectOptions"`
	} `json:"input"`
}

type initFieldPayload struct {
	ProjectV2Field *initFieldNode `json:"projectV2Field"`
}

type initCreateFieldData struct {
	CreateProjectV2Field initFieldPayload `json:"createProjectV2Field"`
}

type initUpdateFieldVariables struct {
	Input struct {
		FieldID             string            `json:"fieldId"`
		SingleSelectOptions []initOptionInput `json:"singleSelectOptions"`
	} `json:"input"`
}

type initUpdateFieldData struct {
	UpdateProjectV2Field initFieldPayload `json:"updateProjectV2Field"`
}

const userOwnerQuery = `query UserOwner($login: String!) {
  user(login: $login) {
    id
    login
  }
}`

const orgOwnerQuery = `query OrgOwner($login: String!) {
  organization(login: $login) {
    id
    login
  }
}`

const userProjectByNumberQuery = `query UserProjectByNumber($login: String!, $number: Int!) {
  user(login: $login) {
    projectV2(number: $number) {
      id
      number
      title
    }
  }
}`

const orgProjectByNumberQuery = `query OrgProjectByNumber($login: String!, $number: Int!) {
  organization(login: $login) {
    projectV2(number: $number) {
      id
      number
      title
    }
  }
}`

const userProjectsByTitleQuery = `query UserProjectsByTitle($login: String!, $cursor: String) {
  user(login: $login) {
    projectsV2(first: 100, after: $cursor) {
      nodes {
        id
        number
        title
      }
      pageInfo {
        hasNextPage
        endCursor
      }
    }
  }
}`

const orgProjectsByTitleQuery = `query OrgProjectsByTitle($login: String!, $cursor: String) {
  organization(login: $login) {
    projectsV2(first: 100, after: $cursor) {
      nodes {
        id
        number
        title
      }
      pageInfo {
        hasNextPage
        endCursor
      }
    }
  }
}`

const projectFieldsQuery = `query ProjectFields($project: ID!, $cursor: String) {
  node(id: $project) {
    ... on ProjectV2 {
      id
      fields(first: 100, after: $cursor) {
        nodes {
          __typename
          ... on ProjectV2FieldCommon {
            name
          }
          ... on ProjectV2SingleSelectField {
            id
            name
            options {
              id
              name
              color
              description
            }
          }
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

const projectViewsForInitQuery = `query ProjectViewsForInit($project: ID!, $cursor: String) {
  node(id: $project) {
    ... on ProjectV2 {
      id
      views(first: 100, after: $cursor) {
        nodes {
          id
          name
          number
          layout
          filter
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

const createProjectMutation = `mutation CreateProject($input: CreateProjectV2Input!) {
  createProjectV2(input: $input) {
    projectV2 {
      id
      number
      title
    }
  }
}`

const createStatusFieldMutation = `mutation CreateStatusField($input: CreateProjectV2FieldInput!) {
  createProjectV2Field(input: $input) {
    projectV2Field {
      ... on ProjectV2SingleSelectField {
        id
        name
        options {
          id
          name
          color
          description
        }
      }
    }
  }
}`

const updateStatusFieldMutation = `mutation UpdateStatusField($input: UpdateProjectV2FieldInput!) {
  updateProjectV2Field(input: $input) {
    projectV2Field {
      ... on ProjectV2SingleSelectField {
        id
        name
        options {
          id
          name
          color
          description
        }
      }
    }
  }
}`
