package handoff

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bolacha/agento/internal/board"
	"github.com/bolacha/agento/internal/board/githubapp"
	"github.com/bolacha/agento/internal/boardconfig"
)

type fakeProvider struct {
	ws  boardconfig.Workspace
	err error
	got string
}

func (f *fakeProvider) Resolve(_ context.Context, workspaceID string) (boardconfig.Workspace, error) {
	f.got = workspaceID
	return f.ws, f.err
}

type fakeTokens struct {
	token string
	err   error
	creds githubapp.Credentials
	calls int
}

func (f *fakeTokens) Token(_ context.Context, creds githubapp.Credentials) (string, error) {
	f.calls++
	f.creds = creds
	return f.token, f.err
}

type fakeBoard struct {
	item       board.Item
	readErr    error
	moveErr    error
	commentErr error
	moves      []string
	comments   []string
	markers    []string
	reads      int
}

func (f *fakeBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	f.reads++
	return f.item, f.readErr
}

func (f *fakeBoard) Move(_ context.Context, _ board.ItemRef, column string) error {
	if f.moveErr != nil {
		return f.moveErr
	}
	f.moves = append(f.moves, column)
	return nil
}

func (f *fakeBoard) Comment(_ context.Context, _ board.ItemRef, body, marker string) error {
	if f.commentErr != nil {
		return f.commentErr
	}
	f.comments = append(f.comments, body)
	f.markers = append(f.markers, marker)
	return nil
}

func service(provider boardconfig.Provider, tokens Tokens, b *fakeBoard) *Service {
	return &Service{
		Configs: provider,
		Tokens:  tokens,
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
	}
}

func request() Request {
	return Request{
		WorkspaceID: "ws-1",
		Provider:    ProviderGitHub,
		Ref:         board.ItemRef{Board: "7", Item: "PVTI_1"},
		Status:      "succeeded",
		RunID:       "run-1",
		BudgetUSD:   1.5,
	}
}

func workspace() boardconfig.Workspace {
	return boardconfig.Workspace{
		Name: "agento-board-ws-1",
		Config: boardconfig.Config{
			ProjectNumber: "7",
			SuccessColumn: "Review",
			FailureColumn: "Blocked",
		},
		Credentials: boardconfig.Credentials{Token: "static"},
	}
}

// A run that did not succeed still lands, in the failure column, and the
// comment says what happened. The three terminal failures are one behaviour.
func TestHandoffUsesTheFailureColumnForANonSucceededRun(t *testing.T) {
	for _, status := range []string{"failed", "budget_exhausted", "canceled"} {
		t.Run(status, func(t *testing.T) {
			b := &fakeBoard{item: board.Item{Column: "In Progress"}}
			req := request()
			req.Status = status

			outcome, err := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b).
				Handoff(context.Background(), req)
			if err != nil {
				t.Fatalf("handoff: %v", err)
			}
			if outcome.Column != "Blocked" {
				t.Fatalf("column = %q, want the failure column Blocked", outcome.Column)
			}
			if len(b.moves) != 1 || b.moves[0] != "Blocked" {
				t.Fatalf("moves = %v, want one move to Blocked", b.moves)
			}
			if len(b.comments) != 1 || !strings.Contains(b.comments[0], status) {
				t.Fatalf("comments = %v, want one naming %q", b.comments, status)
			}
		})
	}
}

func TestHandoffMovesThenComments(t *testing.T) {
	provider := &fakeProvider{ws: workspace()}
	tokens := &fakeTokens{token: "tok"}
	b := &fakeBoard{item: board.Item{Ref: request().Ref, Column: "In Progress"}}

	outcome, err := service(provider, tokens, b).Handoff(context.Background(), request())
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if !outcome.Moved || !outcome.Commented || outcome.Column != "Review" {
		t.Fatalf("outcome = %+v, want a move to Review and a comment", outcome)
	}
	if len(b.moves) != 1 || b.moves[0] != "Review" {
		t.Fatalf("moves = %v, want one move to Review", b.moves)
	}
	if len(b.comments) != 1 {
		t.Fatalf("comments = %d, want 1", len(b.comments))
	}
	if b.markers[0] != "run-1" {
		t.Fatalf("marker = %q, want the run id", b.markers[0])
	}
	if !strings.Contains(b.comments[0], "run-1") || !strings.Contains(b.comments[0], "1.5000") {
		t.Fatalf("comment = %q, want the run id and the budget", b.comments[0])
	}
	if provider.got != "ws-1" {
		t.Fatalf("resolved workspace = %q, want ws-1", provider.got)
	}
	if tokens.creds.Token != "static" {
		t.Fatalf("token request = %+v, want the workspace credential", tokens.creds)
	}
}

func TestHandoffSkipsAMoveThatWouldChangeNothing(t *testing.T) {
	provider := &fakeProvider{ws: workspace()}
	b := &fakeBoard{item: board.Item{Column: "Review"}}

	outcome, err := service(provider, &fakeTokens{token: "tok"}, b).Handoff(context.Background(), request())
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if outcome.Moved {
		t.Fatal("moved a card already in the target column")
	}
	if len(b.comments) != 1 {
		t.Fatalf("comments = %d, want the comment to still run", len(b.comments))
	}
}

func TestHandoffFailsWhenTheCardBelongsToAnotherProject(t *testing.T) {
	provider := &fakeProvider{ws: workspace()}
	req := request()
	req.Ref.Board = "8"

	_, err := service(provider, &fakeTokens{token: "tok"}, &fakeBoard{}).Handoff(context.Background(), req)
	if err == nil {
		t.Fatal("handoff succeeded, want a mismatch error")
	}
	if !strings.Contains(err.Error(), "project") {
		t.Fatalf("error = %q, want the project named", err)
	}
}

func TestHandoffRejectsAnUnsupportedProvider(t *testing.T) {
	req := request()
	req.Provider = "linear"

	_, err := service(&fakeProvider{ws: workspace()}, &fakeTokens{}, &fakeBoard{}).Handoff(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "linear") {
		t.Fatalf("error = %v, want the provider named", err)
	}
}

func TestHandoffKeepsTheUnconfirmedClassification(t *testing.T) {
	provider := &fakeProvider{ws: workspace()}
	b := &fakeBoard{
		item:    board.Item{Column: "In Progress"},
		moveErr: board.ErrUnconfirmed,
	}

	_, err := service(provider, &fakeTokens{token: "tok"}, b).Handoff(context.Background(), request())
	if !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("error = %v, want board.ErrUnconfirmed", err)
	}
}

func TestHandoffReportsAFailedConfiguration(t *testing.T) {
	provider := &fakeProvider{err: fmt.Errorf(
		"%w: ConfigMap agento-board-ws-1 has no \"success_column\"", boardconfig.ErrNotConfigured,
	)}

	_, err := service(provider, &fakeTokens{token: "tok"}, &fakeBoard{}).Handoff(context.Background(), request())
	if err == nil || !strings.Contains(err.Error(), "success_column") {
		t.Fatalf("error = %v, want the missing key named", err)
	}
	if !errors.Is(err, ErrPermanent) {
		t.Fatalf("error = %v, want a permanent classification", err)
	}
}

// A workspace read that failed for another reason is worth another attempt: the
// objects may exist and the API server may have been busy.
func TestHandoffKeepsAWorkspaceReadFailureRetryable(t *testing.T) {
	provider := &fakeProvider{err: errors.New(
		"board config: ConfigMap control-plane/agento-board-ws-1: the server is currently unable to handle the request",
	)}

	_, err := service(provider, &fakeTokens{token: "tok"}, &fakeBoard{}).Handoff(context.Background(), request())
	if err == nil {
		t.Fatal("handoff succeeded, want an error")
	}
	if errors.Is(err, ErrPermanent) {
		t.Fatalf("error = %v, want a retryable classification", err)
	}
}

// A retry cannot create a Secret, a column, or a card, so those failures must
// end the handoff instead of spending twenty Temporal attempts on them.
func TestPermanentFailuresAreMarked(t *testing.T) {
	cases := map[string]struct {
		provider *fakeProvider
		board    *fakeBoard
		request  func() Request
	}{
		"unsupported provider": {
			provider: &fakeProvider{ws: workspace()},
			board:    &fakeBoard{},
			request: func() Request {
				req := request()
				req.Provider = "linear"
				return req
			},
		},
		"another project": {
			provider: &fakeProvider{ws: workspace()},
			board:    &fakeBoard{},
			request: func() Request {
				req := request()
				req.Ref.Board = "8"
				return req
			},
		},
		"unconfirmed move": {
			provider: &fakeProvider{ws: workspace()},
			board:    &fakeBoard{item: board.Item{Column: "In Progress"}, moveErr: fmt.Errorf("move: %w", board.ErrUnconfirmed)},
			request:  request,
		},
		"absent column": {
			provider: &fakeProvider{ws: workspace()},
			board:    &fakeBoard{item: board.Item{Column: "In Progress"}, moveErr: fmt.Errorf("move: %w", board.ErrColumnAbsent)},
			request:  request,
		},
		"absent card": {
			provider: &fakeProvider{ws: workspace()},
			board:    &fakeBoard{readErr: fmt.Errorf("read: %w", board.ErrItemAbsent)},
			request:  request,
		},
		"unconfirmed comment": {
			provider: &fakeProvider{ws: workspace()},
			board:    &fakeBoard{item: board.Item{Column: "Review"}, commentErr: fmt.Errorf("comment: %w", board.ErrUnconfirmed)},
			request:  request,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := service(tc.provider, &fakeTokens{token: "tok"}, tc.board).Handoff(context.Background(), tc.request())
			if err == nil {
				t.Fatal("handoff succeeded, want an error")
			}
			if !errors.Is(err, ErrPermanent) {
				t.Fatalf("error = %v, want a permanent classification", err)
			}
		})
	}
}

// A transport failure before the adapter observes anything is worth another
// attempt, so it must stay retryable.
func TestTransientFailuresStayRetryable(t *testing.T) {
	provider := &fakeProvider{ws: workspace()}
	b := &fakeBoard{readErr: errors.New("dial tcp: connection reset")}

	_, err := service(provider, &fakeTokens{token: "tok"}, b).Handoff(context.Background(), request())
	if err == nil {
		t.Fatal("handoff succeeded, want an error")
	}
	if errors.Is(err, ErrPermanent) {
		t.Fatalf("error = %v, want a retryable classification", err)
	}
}

// The classification is for the activity's retry decision, not for the run's
// error field, which a person reads. The message stays the reason alone.
func TestPermanentMessageIsTheReasonAlone(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "In Progress"}, moveErr: fmt.Errorf("move: %w", board.ErrUnconfirmed)}

	_, err := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b).Handoff(context.Background(), request())
	if err == nil {
		t.Fatal("handoff succeeded, want an error")
	}
	if strings.Contains(err.Error(), "permanent") {
		t.Fatalf("error = %q, want no classification in the message", err)
	}
	if !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("error = %v, want the board sentinel preserved", err)
	}
}

func TestBodyNamesTheRunAndTheStatus(t *testing.T) {
	req := request()
	req.Status = "failed"
	body := Body(req)
	for _, want := range []string{"run-1", "failed", "ws-1", "$1.5000"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}
}
