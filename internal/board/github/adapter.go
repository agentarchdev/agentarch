// Package github implements board.Board for GitHub Projects v2.
//
// The adapter owns the only knowledge of GitHub's GraphQL shapes. It never
// sends a version or etag, because GitHub's UpdateProjectV2ItemFieldValueInput
// has none; the read-back after each mutation is the only confirmation
// available. The API version is pinned because items(query:) filtering and the
// REST items API are recent.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
)

const (
	// defaultEndpoint is GitHub's GraphQL API. Tests point Config.Endpoint at
	// an httptest server instead.
	defaultEndpoint = "https://api.github.com/graphql"
	// apiVersion is the pinned REST/GraphQL version. A dated version keeps a
	// future GitHub change from moving this adapter's behavior silently.
	apiVersion = "2026-03-10"
	// columnField is the single-select field the adapter treats as a column.
	// The project's options are its columns.
	columnField = "Status"
	// maxResponseBytes bounds one GraphQL response. Project item reads are
	// small; a larger body is a misconfigured endpoint, not data.
	maxResponseBytes = 1 << 20
)

// Config is one workspace's GitHub connection.
type Config struct {
	// Endpoint overrides the GraphQL endpoint. Empty means api.github.com.
	Endpoint string
	// Token is an installation or personal token. It is never logged.
	Token string
}

// doer is the HTTP seam. It is satisfied by *http.Client and by test doubles.
type doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Adapter implements board.Board against GitHub Projects v2.
type Adapter struct {
	endpoint string
	token    string
	client   doer
}

var _ board.Board = (*Adapter)(nil)
var _ board.CardReader = (*Adapter)(nil)

// ReadCard reads an item's title, body and URL. It is the input a coding run
// implements; the call is a read, so an ambiguous response stays retryable.
func (a *Adapter) ReadCard(ctx context.Context, ref board.ItemRef) (board.Card, error) {
	var data itemData
	if err := a.execute(ctx, projectCardQuery, itemVariables{Item: ref.Item}, &data, readRequest); err != nil {
		return board.Card{}, err
	}
	item, err := a.checkedItem(data.Item, ref)
	if err != nil {
		return board.Card{}, err
	}
	if item.Content == nil {
		return board.Card{}, fmt.Errorf("%w: item %q has no content", board.ErrItemAbsent, ref.Item)
	}
	return board.Card{
		Title:      strings.TrimSpace(item.Content.Title),
		Body:       strings.TrimSpace(item.Content.Body),
		URL:        strings.TrimSpace(item.Content.URL),
		Repository: strings.TrimSpace(item.Content.Repository.NameWithOwner),
	}, nil
}

// New returns an adapter. A nil client uses http.DefaultClient.
func New(cfg Config, client doer) *Adapter {
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &Adapter{endpoint: endpoint, token: cfg.Token, client: client}
}

// ResolveColumns maps each policy column to its single-select option id. One
// item read carries the project's options; a name the board does not define,
// or one two options share, is ErrColumnAbsent rather than a guess.
func (a *Adapter) ResolveColumns(ctx context.Context, ref board.ItemRef, names []string) (map[string]string, error) {
	item, err := a.readProjectItem(ctx, ref, readRequest)
	if err != nil {
		return nil, err
	}
	field := item.Project.Field
	if field == nil {
		return nil, fmt.Errorf(
			"%w: project %q has no single-select %q field", board.ErrColumnAbsent, ref.Board, columnField)
	}
	resolved := make(map[string]string, len(names))
	for _, name := range names {
		id, err := resolveOption(field.Options, name)
		if err != nil {
			return nil, err
		}
		resolved[name] = id
	}
	return resolved, nil
}

// Read returns the item's current column and whether it carries a comment.
func (a *Adapter) Read(ctx context.Context, ref board.ItemRef) (board.Item, error) {
	item, err := a.readProjectItem(ctx, ref, readRequest)
	if err != nil {
		return board.Item{}, err
	}
	contentID := ""
	if item.Content != nil {
		contentID = item.Content.ID
	}
	return board.Item{
		Ref:        ref,
		Column:     fieldValueName(item),
		HasComment: item.Content != nil && item.Content.Comments.TotalCount > 0,
		Draft:      item.Content != nil && item.Content.TypeName == draftIssueTypename,
		ContentID:  contentID,
	}, nil
}

// Move resolves column to a single-select option, writes it, and confirms it by
// reading the item's field value back.
func (a *Adapter) Move(ctx context.Context, ref board.ItemRef, column string) error {
	item, err := a.readProjectItem(ctx, ref, readRequest)
	if err != nil {
		return err
	}
	field := item.Project.Field
	if field == nil {
		return fmt.Errorf("%w: project %q has no single-select %q field", board.ErrColumnAbsent, ref.Board, columnField)
	}
	optionID, err := resolveOption(field.Options, column)
	if err != nil {
		return err
	}

	// No version or etag is sent: UpdateProjectV2ItemFieldValueInput has none,
	// so the write is unconditional. The read-back below is the confirmation.
	var input updateFieldVariables
	input.Input.ProjectID = item.Project.ID
	input.Input.ItemID = item.ID
	input.Input.FieldID = field.ID
	input.Input.Value.SingleSelectOptionID = optionID
	if err := a.execute(ctx, updateFieldMutation, input, &struct{}{}, mutationRequest); err != nil {
		return err
	}

	// The write may have landed even if this read cannot complete, so a
	// timeout or 502 here is unconfirmed rather than a retryable read error.
	after, err := a.readProjectItem(ctx, ref, mutationRequest)
	if err != nil {
		return err
	}
	if got := fieldValueName(after); got != column {
		return fmt.Errorf("%w: column is %q after the move, want %q", board.ErrUnconfirmed, got, column)
	}
	return nil
}

// Comment posts body unless a comment containing marker is already there, then
// confirms the marker by reading the comments back. The marker makes a retried
// handoff safe: a comment that landed despite a lost response is not repeated.
func (a *Adapter) Comment(ctx context.Context, ref board.ItemRef, body, marker string) error {
	// This read only decides whether to post; nothing has been mutated yet, so
	// a failure stays retryable and a retry re-reads before posting.
	item, err := a.readComments(ctx, ref, readRequest)
	if err != nil {
		return err
	}
	if item.Content == nil || item.Content.ID == "" {
		return fmt.Errorf("%w: item %q has no commentable content", board.ErrUnconfirmed, ref.Item)
	}
	if hasMarker(item.Content.Comments.Nodes, marker) {
		return nil
	}

	var input addCommentVariables
	input.Input.SubjectID = item.Content.ID
	input.Input.Body = body
	if err := a.execute(ctx, addCommentMutation, input, &struct{}{}, mutationRequest); err != nil {
		return err
	}

	// The comment may have landed even if this confirmation read cannot
	// complete, so a failure here is unconfirmed, not a retryable read error.
	after, err := a.readComments(ctx, ref, mutationRequest)
	if err != nil {
		return err
	}
	if after.Content == nil || !hasMarker(after.Content.Comments.Nodes, marker) {
		return fmt.Errorf("%w: comment marker %q was not found after posting", board.ErrUnconfirmed, marker)
	}
	return nil
}

// readProjectItem reads the item, its project, the column field's options, and
// the item's current field value. kind says whether a failed request is
// retryable or may have followed a mutation.
func (a *Adapter) readProjectItem(ctx context.Context, ref board.ItemRef, kind requestKind) (itemNode, error) {
	var data itemData
	if err := a.execute(ctx, projectItemQuery, itemVariables{Item: ref.Item}, &data, kind); err != nil {
		return itemNode{}, err
	}
	return a.checkedItem(data.Item, ref)
}

// readComments reads the item's content and its comments. kind says whether a
// failed request is retryable or may have followed a mutation.
func (a *Adapter) readComments(ctx context.Context, ref board.ItemRef, kind requestKind) (itemNode, error) {
	var data itemData
	if err := a.execute(ctx, itemCommentsQuery, itemVariables{Item: ref.Item}, &data, kind); err != nil {
		return itemNode{}, err
	}
	return a.checkedItem(data.Item, ref)
}

// checkedItem rejects a null item, a node that is not a project item, and an
// item that belongs to a different project than ref names.
func (a *Adapter) checkedItem(item *itemNode, ref board.ItemRef) (itemNode, error) {
	if item == nil || item.ID == "" || item.Project.ID == "" {
		return itemNode{}, fmt.Errorf("%w: %q", board.ErrItemAbsent, ref.Item)
	}
	if strconv.Itoa(item.Project.Number) != ref.Board {
		return itemNode{}, fmt.Errorf(
			"%w: item %q belongs to project %d, not %q",
			board.ErrItemAbsent, ref.Item, item.Project.Number, ref.Board,
		)
	}
	return *item, nil
}

// resolveOption maps a column name to exactly one option id. A missing or
// duplicated name is a configuration error, never a guess.
func resolveOption(options []option, column string) (string, error) {
	var matches []string
	for _, candidate := range options {
		if candidate.Name == column {
			matches = append(matches, candidate.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q", board.ErrColumnAbsent, column)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("%w: %d options are named %q", board.ErrColumnAbsent, len(matches), column)
	}
}

// fieldValueName returns the item's current single-select value, or "" when the
// field has no value.
func fieldValueName(item itemNode) string {
	if item.FieldValueByName == nil {
		return ""
	}
	return item.FieldValueByName.Name
}

func hasMarker(comments []comment, marker string) bool {
	for _, candidate := range comments {
		if strings.Contains(candidate.Body, marker) {
			return true
		}
	}
	return false
}

// request is the GraphQL envelope the API accepts. Struct fields, not a map,
// keep the encoded body deterministic.
type request struct {
	Query     string `json:"query"`
	Variables any    `json:"variables,omitempty"`
}

// response is the GraphQL envelope GitHub returns.
type response struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// requestKind says whether a failed request may have changed the board.
//
// A readRequest is never ambiguous: nothing was mutated, so a timeout, 502, or
// decode failure is a plain error a retry can fix. A mutationRequest may have
// applied even when the response is lost, so those failures become
// board.ErrUnconfirmed. The reads that confirm a mutation also pass
// mutationRequest, because the mutation already happened by then.
type requestKind int

const (
	readRequest requestKind = iota
	mutationRequest
	// strictMutationRequest treats a GraphQL error envelope as a definitive
	// refusal: the server answered and applied nothing. A lost response, a
	// timeout, or a decode failure after the request may still have applied a
	// mutation, so those remain board.ErrUnconfirmed.
	strictMutationRequest
)

// execute posts one GraphQL operation. For a mutationRequest, a lost,
// timed-out, or ambiguous response is ErrUnconfirmed: the handler cannot tell
// whether GitHub applied it, and returning nil would invent an outcome. For a
// readRequest the same failures stay plain and retryable.
func (a *Adapter) execute(ctx context.Context, query string, variables any, out any, kind requestKind) error {
	body, err := json.Marshal(request{Query: query, Variables: variables})
	if err != nil {
		return fmt.Errorf("github: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("github: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}

	// ambiguous reports a failure whose effect cannot be established. Only a
	// request that may have mutated the board is unconfirmed; the same
	// failure on a read is a plain, retryable error.
	ambiguous := func(format string, args ...any) error {
		err := fmt.Errorf(format, args...)
		if kind == mutationRequest || kind == strictMutationRequest {
			return fmt.Errorf("%w: %v", board.ErrUnconfirmed, err)
		}
		return fmt.Errorf("github: %w", err)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		if isTimeout(err) {
			return ambiguous("request timed out: %v", err)
		}
		return fmt.Errorf("github: request failed: %w", err)
	}
	defer resp.Body.Close()

	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return rateLimitError(resp, snippet(payload))
	case resp.StatusCode == http.StatusForbidden && isRateLimited(resp, payload):
		// GitHub uses 403 for both a refused scope and a primary/secondary
		// rate limit. Only the headers or body distinguish them; treating a
		// limit as a missing permission would stop retries for good.
		return rateLimitError(resp, snippet(payload))
	case resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout:
		return ambiguous("HTTP %d", resp.StatusCode)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusNotFound:
		// The token cannot see the project, or the credential is not valid.
		// Neither is transient, and the handoff turns this into a sentence
		// naming the Secret and the project.
		return fmt.Errorf("%w: HTTP %d: %s", board.ErrAccessDenied, resp.StatusCode, snippet(payload))
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("github: HTTP %d: %s", resp.StatusCode, snippet(payload))
	}
	if readErr != nil {
		return ambiguous("read response: %v", readErr)
	}

	var envelope response
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return ambiguous("decode response: %v", err)
	}
	if len(envelope.Errors) > 0 {
		message := envelope.Errors[0].Message
		if isRateLimitMessage(message) {
			return rateLimitError(resp, message)
		}
		if permissionErrorMessage(message) {
			return fmt.Errorf("%w: %s", board.ErrAccessDenied, message)
		}
		if kind == strictMutationRequest {
			return fmt.Errorf("github: %s", message)
		}
		return ambiguous("%s", message)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return ambiguous("response carried no data")
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return ambiguous("decode data: %v", err)
	}
	return nil
}

// isRateLimited reports whether a 403 response carries GitHub's rate-limit
// signals instead of a permission refusal.
func isRateLimited(resp *http.Response, payload []byte) bool {
	if strings.TrimSpace(resp.Header.Get("Retry-After")) != "" {
		return true
	}
	if strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" {
		return true
	}
	return isRateLimitMessage(string(payload))
}

func isRateLimitMessage(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate-limit") ||
		strings.Contains(lower, "abuse detection")
}

// rateLimitError reads Retry-After or the reset timestamp and bounds the wait
// so a bad header cannot park a job for longer than the outbox's own ceiling.
func rateLimitError(resp *http.Response, message string) error {
	delay := time.Duration(0)
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
			delay = time.Duration(seconds) * time.Second
		} else if when, err := http.ParseTime(raw); err == nil {
			if wait := time.Until(when); wait > 0 {
				delay = wait
			}
		}
	}
	if delay <= 0 {
		if raw := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); raw != "" {
			if unix, err := strconv.ParseInt(raw, 10, 64); err == nil {
				if wait := time.Until(time.Unix(unix, 0)); wait > 0 {
					delay = wait
				}
			}
		}
	}
	const maxRetryAfter = 5 * time.Minute
	if delay > maxRetryAfter {
		delay = maxRetryAfter
	}
	return &board.RateLimitError{RetryAfter: delay, Message: message}
}

type itemVariables struct {
	Item string `json:"item"`
}

type updateFieldVariables struct {
	Input struct {
		ProjectID string `json:"projectId"`
		ItemID    string `json:"itemId"`
		FieldID   string `json:"fieldId"`
		Value     struct {
			SingleSelectOptionID string `json:"singleSelectOptionId"`
		} `json:"value"`
	} `json:"input"`
}

type addCommentVariables struct {
	Input struct {
		SubjectID string `json:"subjectId"`
		Body      string `json:"body"`
	} `json:"input"`
}

type itemData struct {
	Item *itemNode `json:"item"`
}

type itemNode struct {
	ID               string      `json:"id"`
	Project          project     `json:"project"`
	Content          *content    `json:"content"`
	FieldValueByName *fieldValue `json:"fieldValueByName"`
}

type project struct {
	ID     string             `json:"id"`
	Number int                `json:"number"`
	Field  *singleSelectField `json:"field"`
}

type singleSelectField struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Options []option `json:"options"`
}

type option struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type fieldValue struct {
	Name     string `json:"name"`
	OptionID string `json:"optionId"`
}

type content struct {
	TypeName   string     `json:"__typename"`
	ID         string     `json:"id"`
	Title      string     `json:"title"`
	Body       string     `json:"body"`
	URL        string     `json:"url"`
	Repository repository `json:"repository"`
	Comments   comments   `json:"comments"`
}

type comments struct {
	TotalCount int       `json:"totalCount"`
	Nodes      []comment `json:"nodes"`
}

type comment struct {
	ID   string `json:"id"`
	Body string `json:"body"`
}

// draftIssueTypename is the GraphQL type of a card that lives only on the
// project. It has no issue or pull request behind it, and addComment takes
// only those, so a handoff refuses it before mutating the card.
const draftIssueTypename = "ProjectV2DraftIssue"

const projectItemQuery = `query ProjectItem($item: ID!) {
  item: node(id: $item) {
    ... on ProjectV2Item {
      id
      project {
        id
        number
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
      }
      fieldValueByName(name: "Status") {
        ... on ProjectV2ItemFieldSingleSelectValue {
          name
          optionId
        }
      }
      content {
        __typename
        ... on Issue {
          comments(first: 1) {
            totalCount
          }
        }
        ... on PullRequest {
          comments(first: 1) {
            totalCount
          }
        }
      }
    }
  }
}`

const itemCommentsQuery = `query ItemComments($item: ID!) {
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
          comments(first: 100) {
            nodes {
              id
              body
            }
          }
        }
        ... on PullRequest {
          id
          comments(first: 100) {
            nodes {
              id
              body
            }
          }
        }
      }
    }
  }
}`

const projectCardQuery = `query ProjectItemCard($item: ID!) {
  item: node(id: $item) {
    ... on ProjectV2Item {
      id
      project {
        id
        number
      }
      content {
        ... on Issue {
          title
          body
          url
          repository {
            nameWithOwner
          }
        }
        ... on PullRequest {
          title
          body
          url
          repository {
            nameWithOwner
          }
        }
        ... on DraftIssue {
          title
          body
        }
      }
    }
  }
}`

const updateFieldMutation = `mutation UpdateField($input: UpdateProjectV2ItemFieldValueInput!) {
  updateProjectV2ItemFieldValue(input: $input) {
    projectV2Item {
      id
    }
  }
}`

const addCommentMutation = `mutation AddComment($input: AddCommentInput!) {
  addComment(input: $input) {
    commentEdge {
      node {
        id
      }
    }
  }
}`
