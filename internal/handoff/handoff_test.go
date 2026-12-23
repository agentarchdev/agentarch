package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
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

// fakeCredentials reads only the Secret half, which is all a run with a pinned
// mapping needs.
type fakeCredentials struct {
	creds boardconfig.Credentials
	err   error
	got   string
	calls int
}

func (f *fakeCredentials) Credentials(_ context.Context, workspaceID string) (boardconfig.Credentials, error) {
	f.calls++
	f.got = workspaceID
	return f.creds, f.err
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
		Name: "agentarch-board-ws-1",
		Config: boardconfig.Config{
			ProjectNumber: "7",
			SuccessColumn: "Review",
			FailureColumn: "Blocked",
		},
		Credentials: boardconfig.Credentials{Token: "static"},
	}
}

// pinnedRequest is a run created after board settings were pinned.
func pinnedRequest() Request {
	req := request()
	req.Mapping = &Mapping{ProjectNumber: "7", SuccessColumn: "Review", FailureColumn: "Blocked"}
	return req
}

// A pinned mapping is used as-is: the ConfigMap is not consulted, so a merge
// that changed it cannot move this card elsewhere.
func TestHandoffUsesThePinnedMapping(t *testing.T) {
	provider := &fakeProvider{ws: boardconfig.Workspace{
		Config: boardconfig.Config{ProjectNumber: "8", SuccessColumn: "Done", FailureColumn: "Stuck"},
	}}
	secrets := &fakeCredentials{creds: boardconfig.Credentials{Token: "secret"}}
	b := &fakeBoard{item: board.Item{Column: "In Progress"}}
	svc := &Service{
		Configs: provider,
		Secrets: secrets,
		Tokens:  &fakeTokens{token: "tok"},
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
	}

	outcome, err := svc.Handoff(context.Background(), pinnedRequest())
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if outcome.Column != "Review" || len(b.moves) != 1 || b.moves[0] != "Review" {
		t.Fatalf("outcome = %+v moves = %v, want the pinned Review column", outcome, b.moves)
	}
	if provider.got != "" {
		t.Fatalf("resolved the deprecated ConfigMap for %q, want the pinned mapping", provider.got)
	}
	if secrets.got != "ws-1" {
		t.Fatalf("read Secret for %q, want ws-1", secrets.got)
	}
}

// A run with no pinned mapping uses the ConfigMap for one release and warns
// once per workspace, not once per run.
func TestHandoffFallsBackAndWarnsOnce(t *testing.T) {
	provider := &fakeProvider{ws: workspace()}
	var logs bytes.Buffer
	svc := &Service{
		Configs:  provider,
		Tokens:   &fakeTokens{token: "tok"},
		NewBoard: func(boardconfig.Workspace, string) board.Board { return &fakeBoard{} },
		Logger:   slog.New(slog.NewTextHandler(&logs, nil)),
	}

	for i := 0; i < 2; i++ {
		if _, err := svc.Handoff(context.Background(), request()); err != nil {
			t.Fatalf("handoff %d: %v", i, err)
		}
	}
	if got := strings.Count(logs.String(), "deprecated ConfigMap"); got != 1 {
		t.Fatalf("deprecation lines = %d, want one per workspace; log:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "ws-1") {
		t.Fatalf("log does not name the workspace:\n%s", logs.String())
	}
}

// A missing board Secret names the Secret and the project number instead of a
// bare Kubernetes read error.
func TestHandoffMissingSecretNamesTheSecretAndProject(t *testing.T) {
	secrets := &fakeCredentials{err: fmt.Errorf(
		"%w: Secret control-plane/agentarch-board-ws-1: not found", boardconfig.ErrNotConfigured)}
	svc := &Service{
		Secrets:   secrets,
		Tokens:    &fakeTokens{token: "tok"},
		Namespace: "control-plane",
		NewBoard:  func(boardconfig.Workspace, string) board.Board { return &fakeBoard{} },
	}

	_, err := svc.Handoff(context.Background(), pinnedRequest())
	if err == nil {
		t.Fatal("handoff succeeded, want an error")
	}
	for _, want := range []string{
		`resolve workspace "ws-1"`,
		"board Secret control-plane/agentarch-board-ws-1",
		"project 7",
		"could not be read",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
	if !errors.Is(err, ErrPermanent) {
		t.Fatalf("error = %v, want a permanent classification", err)
	}
}

// A Secret read that failed for another reason keeps the sentence and stays
// retryable.
func TestHandoffSecretReadFailureStaysRetryable(t *testing.T) {
	secrets := &fakeCredentials{err: errors.New("the server is currently unable to handle the request")}
	svc := &Service{
		Secrets:   secrets,
		Tokens:    &fakeTokens{token: "tok"},
		Namespace: "control-plane",
		NewBoard:  func(boardconfig.Workspace, string) board.Board { return &fakeBoard{} },
	}

	_, err := svc.Handoff(context.Background(), pinnedRequest())
	if err == nil {
		t.Fatal("handoff succeeded, want an error")
	}
	if errors.Is(err, ErrPermanent) {
		t.Fatalf("error = %v, want a retryable classification", err)
	}
	if !strings.Contains(err.Error(), "board Secret control-plane/agentarch-board-ws-1") {
		t.Fatalf("error = %q, want the Secret named", err)
	}
}

// A card the token cannot see is the first signal that the App installation is
// scoped to another project; the run's error says which Secret and project to
// check.
func TestHandoffCannotSeeProjectNamesTheSecretAndProject(t *testing.T) {
	for _, sentinel := range []error{board.ErrItemAbsent, board.ErrAccessDenied} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			b := &fakeBoard{readErr: fmt.Errorf("read: %w", sentinel)}
			svc := &Service{
				Secrets:   &fakeCredentials{creds: boardconfig.Credentials{Token: "secret"}},
				Tokens:    &fakeTokens{token: "tok"},
				Namespace: "control-plane",
				NewBoard:  func(boardconfig.Workspace, string) board.Board { return b },
			}

			_, err := svc.Handoff(context.Background(), pinnedRequest())
			if err == nil {
				t.Fatal("handoff succeeded, want an error")
			}
			for _, want := range []string{
				"cannot read card PVTI_1",
				"board Secret control-plane/agentarch-board-ws-1",
				"the token cannot see project 7",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want %q", err, want)
				}
			}
			if !errors.Is(err, ErrPermanent) {
				t.Fatalf("error = %v, want a permanent classification", err)
			}
		})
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
	if b.markers[0] != "agentarch-handoff:run-1" {
		t.Fatalf("marker = %q, want the handoff marker", b.markers[0])
	}
	if !strings.Contains(b.comments[0], "<!-- agentarch-handoff:run-1 -->") {
		t.Fatalf("comment = %q, want the hidden handoff marker", b.comments[0])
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

// pinnedService wires a handoff for a run that carries its mapping, so only the
// Secret is read.
func pinnedService(b *fakeBoard) *Service {
	return &Service{
		Configs: &fakeProvider{ws: workspace()},
		Secrets: &fakeCredentials{creds: boardconfig.Credentials{Token: "secret"}},
		Tokens:  &fakeTokens{token: "tok"},
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
	}
}

// A person's move outranks a run's: a card that left the column its run started
// in was moved by a person while the run was live, so the handoff records what
// it would have done and moves nothing. This is also what keeps the platform
// from dragging a card back out of the review a person put it in.
func TestHandoffKeepsACardAPersonMovedWhileTheRunWasLive(t *testing.T) {
	b := &fakeBoard{item: board.Item{Ref: request().Ref, Column: "Todo"}}
	req := pinnedRequest()
	req.StartedColumn = "In Progress"

	outcome, err := pinnedService(b).Handoff(context.Background(), req)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if !outcome.Kept || outcome.Moved {
		t.Fatalf("outcome = %+v, want the move kept", outcome)
	}
	if outcome.Found != "Todo" {
		t.Fatalf("found = %q, want the column the person moved the card to", outcome.Found)
	}
	if len(b.moves) != 0 {
		t.Fatalf("moves = %v, want a person's move to win", b.moves)
	}
	if len(b.comments) != 1 {
		t.Fatalf("comments = %d, want the run to still report", len(b.comments))
	}
	body := b.comments[0]
	if !strings.Contains(body, "`Todo`") || !strings.Contains(body, "moved nothing") {
		t.Fatalf("comment does not say the run moved nothing:\n%s", body)
	}
}

// A card still in the column its run started in is the run's to move, and the
// outcome says what the handoff found.
func TestHandoffMovesACardStillInItsStartedColumn(t *testing.T) {
	b := &fakeBoard{item: board.Item{Ref: request().Ref, Column: "In Progress"}}
	req := pinnedRequest()
	req.StartedColumn = "In Progress"

	outcome, err := pinnedService(b).Handoff(context.Background(), req)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if outcome.Kept || !outcome.Moved {
		t.Fatalf("outcome = %+v, want the run to move its own card", outcome)
	}
	if outcome.Found != "In Progress" {
		t.Fatalf("found = %q, want the started column", outcome.Found)
	}
	if len(b.moves) != 1 || b.moves[0] != "Review" {
		t.Fatalf("moves = %v, want one move to Review", b.moves)
	}
}

// A run that serves no card stage - a public create, or a run whose card is not
// the one it reports to - carries no started column, and the handoff moves the
// card it was given when that card sits in a column the workspace does not
// mark as a human stage.
func TestHandoffMovesWhenTheRunCarriesNoStartedColumn(t *testing.T) {
	b := &fakeBoard{item: board.Item{Ref: request().Ref, Column: "In Progress"}}
	req := pinnedRequest()
	req.HumanColumns = []string{"Review"}

	outcome, err := pinnedService(b).Handoff(context.Background(), req)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if outcome.Kept || !outcome.Moved {
		t.Fatalf("outcome = %+v, want the move", outcome)
	}
	if len(b.moves) != 1 || b.moves[0] != "Review" {
		t.Fatalf("moves = %v, want one move to Review", b.moves)
	}
}

// A card sitting at a human stage column is never the platform's to move: a
// run with no started column (a public create, a child run) leaves it where it
// is whatever column its status would land it in, and the comment says so.
// This is what closes the move out of a gate column for every run, not only for
// a run a card started.
func TestHandoffKeepsACardSittingAtAHumanColumn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  string
		mapping Mapping
	}{
		{
			name:   "a failed run would move it to the failure column",
			status: "failed",
			// A failure lands on Blocked, which is not a human column.
			mapping: Mapping{ProjectNumber: "7", SuccessColumn: "Review", FailureColumn: "Blocked"},
		},
		{
			name:   "a succeeded run would move it to the success column",
			status: "succeeded",
			// A success lands on Done, a column nobody marked as a stage.
			mapping: Mapping{ProjectNumber: "7", SuccessColumn: "Done", FailureColumn: "Blocked"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBoard{item: board.Item{Ref: request().Ref, Column: "Review"}}
			req := request()
			req.Status = tc.status
			req.Mapping = &tc.mapping
			req.HumanColumns = []string{"In Progress", "Review"}

			outcome, err := pinnedService(b).Handoff(context.Background(), req)
			if err != nil {
				t.Fatalf("handoff: %v", err)
			}
			if !outcome.Kept || !outcome.KeptAtHuman || outcome.Moved {
				t.Fatalf("outcome = %+v, want the card kept at the human column", outcome)
			}
			if outcome.Found != "Review" {
				t.Fatalf("found = %q, want Review", outcome.Found)
			}
			if len(b.moves) != 0 {
				t.Fatalf("moves = %v, want no move out of a human stage", b.moves)
			}
			if len(b.comments) != 1 {
				t.Fatalf("comments = %d, want the run to still report", len(b.comments))
			}
			body := b.comments[0]
			if !strings.Contains(body, "`Review`") || !strings.Contains(body, "a human stage") ||
				!strings.Contains(body, "moved nothing") {
				t.Fatalf("comment does not say the card sits at a human stage:\n%s", body)
			}
		})
	}
}

// A squad published while the run was live can turn the run's own stage into a
// human one. The card there is still not the run's to move out of.
func TestHandoffKeepsItsOwnStageWhenItHasBecomeAHumanColumn(t *testing.T) {
	b := &fakeBoard{item: board.Item{Ref: request().Ref, Column: "Review"}}
	req := pinnedRequest()
	req.Status = "failed"
	req.StartedColumn = "Review"
	req.HumanColumns = []string{"Review"}

	outcome, err := pinnedService(b).Handoff(context.Background(), req)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if !outcome.Kept || !outcome.KeptAtHuman || outcome.Moved {
		t.Fatalf("outcome = %+v, want the card kept at the human column", outcome)
	}
	if len(b.moves) != 0 {
		t.Fatalf("moves = %v, want no move out of a human stage", b.moves)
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
		"%w: ConfigMap agentarch-board-ws-1 has no \"success_column\"", boardconfig.ErrNotConfigured,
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
		"board config: ConfigMap control-plane/agentarch-board-ws-1: the server is currently unable to handle the request",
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

type fakeLogs struct {
	log        string
	err        error
	headErr    error
	tailLines  int
	headPods   []string
	tailPods   []string
	headLimits []int64
	tailLimits []int64
}

func (f *fakeLogs) Head(_ context.Context, pod string, limit int64) (LogChunk, error) {
	f.headPods = append(f.headPods, pod)
	f.headLimits = append(f.headLimits, limit)
	if f.headErr != nil {
		return LogChunk{}, f.headErr
	}
	text, truncated, err := headText(strings.NewReader(f.log), limit)
	return LogChunk{Text: text, Truncated: truncated}, err
}

func (f *fakeLogs) Tail(_ context.Context, pod string, limit int64) (LogChunk, error) {
	f.tailPods = append(f.tailPods, pod)
	f.tailLimits = append(f.tailLimits, limit)
	if f.err != nil {
		return LogChunk{}, f.err
	}
	text := f.log
	if f.tailLines > 0 {
		text = lastLines(text, f.tailLines)
	}
	tail, truncated, err := tailText(strings.NewReader(text), limit)
	return LogChunk{Text: tail, Truncated: truncated}, err
}

// lastLines mimics the API's tailLines parameter: only those lines reach the
// caller, so a trace line written first is genuinely out of the tail read.
func lastLines(text string, count int) string {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) <= count {
		return text
	}
	return strings.Join(lines[len(lines)-count:], "\n") + "\n"
}

func TestHandoffPostsTheRunOutput(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	logs := &fakeLogs{log: stubLog}
	svc.Logs = logs
	svc.GrafanaURL = "http://localhost:3000"

	if _, err := svc.Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if len(b.comments) != 1 {
		t.Fatalf("comments = %d, want 1", len(b.comments))
	}
	body := b.comments[0]
	for _, want := range []string{
		"<details>",
		"<summary>Run output</summary>",
		"```text",
		"agentarch is running locally",
		"http://localhost:3000/explore?left=",
		"- Run: `run-1`",
		"- Workspace: `ws-1`",
		"- Budget: $1.5000",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment = %q, want %q", body, want)
		}
	}
	if len(logs.headPods) != 1 || logs.headPods[0] != "run-run-1" {
		t.Fatalf("head pods = %v, want run-run-1", logs.headPods)
	}
	if logs.headLimits[0] != MaxArtifactTraceBytes {
		t.Fatalf("head limit = %d, want %d", logs.headLimits[0], MaxArtifactTraceBytes)
	}
	if len(logs.tailPods) != 1 || logs.tailPods[0] != "run-run-1" {
		t.Fatalf("tail pods = %v, want run-run-1", logs.tailPods)
	}
	if logs.tailLimits[0] != MaxArtifactLogBytes {
		t.Fatalf("tail limit = %d, want %d", logs.tailLimits[0], MaxArtifactLogBytes)
	}
}

// A completion larger than the old 16 KiB tail is one JSON line. It must still
// be posted, cut at the answer cap, rather than reported as missing.
func TestHandoffPostsALongAnswerTruncatedThroughTheReadPath(t *testing.T) {
	long := strings.Repeat("long answer ", 2000)
	payload, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]string{"content": long}}},
	})
	if err != nil {
		t.Fatalf("marshal completion: %v", err)
	}
	log := "agentarch-run: trace e01994ca4ecbe48460b72b371920cce1 span 389cbe726b684fe3\n" +
		"agentarch-run: completion " + string(payload) + "\n" +
		"agentarch-run-completion: ok\n"

	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	svc.Logs = &fakeLogs{log: log, tailLines: 200}
	svc.GrafanaURL = "http://localhost:3000"

	if _, err := svc.Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	body := b.comments[0]
	if !strings.Contains(body, truncationNote) {
		t.Fatalf("comment does not carry %q: %q", truncationNote, body)
	}
	if strings.Contains(body, "not attached") || strings.Contains(body, "completion was not found") {
		t.Fatalf("comment claims the completion is missing: %q", body)
	}
	if !strings.Contains(body, "long answer") {
		t.Fatalf("comment does not carry the answer: %q", body)
	}
	if !strings.Contains(body, "http://localhost:3000/explore?left=") {
		t.Fatalf("comment does not carry the trace link: %q", body)
	}
}

// The trace line is first in the log. A tail-only read loses it after 200
// lines, so the separate head read must supply the link.
func TestHandoffFindsTheTraceLineBeyondTheTailWindow(t *testing.T) {
	var log strings.Builder
	log.WriteString("agentarch-run: trace e01994ca4ecbe48460b72b371920cce1 span 389cbe726b684fe3\n")
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&log, "filler line %d\n", i)
	}
	log.WriteString(`agentarch-run: completion {"choices":[{"message":{"content":"after many lines"}}]}` + "\n")

	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	svc.Logs = &fakeLogs{log: log.String(), tailLines: 200}
	svc.GrafanaURL = "http://localhost:3000"

	if _, err := svc.Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	body := b.comments[0]
	if !strings.Contains(body, "after many lines") {
		t.Fatalf("comment does not carry the answer: %q", body)
	}
	if !strings.Contains(body, "http://localhost:3000/explore?left=") {
		t.Fatalf("comment does not carry the trace link: %q", body)
	}
}

// When the completion is older than the bounded tail, the comment must say
// the log exceeded the bound, not claim the completion was never there.
func TestHandoffReportsALogLargerThanTheReadBound(t *testing.T) {
	log := `agentarch-run: completion {"choices":[{"message":{"content":"unreachable"}}]}` + "\n" +
		strings.Repeat("x", MaxArtifactLogBytes+1024) + "\n"

	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	svc.Logs = &fakeLogs{log: log, tailLines: 200}

	if _, err := svc.Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	body := b.comments[0]
	for _, want := range []string{"- Output: not attached", "larger than the 1 MiB read bound"} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment = %q, want %q", body, want)
		}
	}
	if strings.Contains(body, "completion was not found") {
		t.Fatalf("comment wrongly claims the completion is absent: %q", body)
	}
}

func TestHandoffReportsAGenuinelyMissingCompletion(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	svc.Logs = &fakeLogs{log: "agentarch-run: calling the model\nagentarch-run-completion: ok\n"}

	if _, err := svc.Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	body := b.comments[0]
	if !strings.Contains(body, "completion was not found in the run pod's log") {
		t.Fatalf("comment = %q, want the missing completion named", body)
	}
	if strings.Contains(body, "larger than the 1 MiB read bound") {
		t.Fatalf("comment wrongly claims the log exceeded the bound: %q", body)
	}
}

func TestHandoffOmitsTheTraceLinkWithoutGrafana(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	svc.Logs = &fakeLogs{log: stubLog}

	if _, err := svc.Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	body := b.comments[0]
	if !strings.Contains(body, "agentarch is running locally") {
		t.Fatalf("comment = %q, want the answer", body)
	}
	if strings.Contains(body, "Trace: <") || strings.Contains(body, "/trace/") {
		t.Fatalf("comment = %q, want no trace link without GRAFANA_URL", body)
	}
}

func TestHandoffStillCommentsWhenTheLogCannotBeRead(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	svc.Logs = &fakeLogs{err: errors.New("pods/log is forbidden"), headErr: errors.New("pods/log is forbidden")}

	outcome, err := svc.Handoff(context.Background(), request())
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if !outcome.Commented {
		t.Fatal("Commented = false, want the existing comment posted")
	}
	body := b.comments[0]
	for _, want := range []string{
		"- Run: `run-1`",
		"- Budget: $1.5000",
		"- Output: not attached",
		"log could not be read",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("comment = %q, want %q", body, want)
		}
	}
}

func TestHandoffStillCommentsWhenTheLogIsEmpty(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "Review"}}
	svc := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b)
	svc.Logs = &fakeLogs{log: " \n\t\n"}

	if _, err := svc.Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if body := b.comments[0]; !strings.Contains(body, "log is empty") {
		t.Fatalf("comment = %q, want the empty log named", body)
	}
}

func TestHandoffStillCommentsWithoutALogReader(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "Review"}}

	if _, err := service(&fakeProvider{ws: workspace()}, &fakeTokens{token: "tok"}, b).
		Handoff(context.Background(), request()); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if body := b.comments[0]; !strings.Contains(body, "log reader is not configured") {
		t.Fatalf("comment = %q, want the missing reader named", body)
	}
}

func TestBodyFencesAndTruncatesALongAnswer(t *testing.T) {
	long := strings.Repeat("x", MaxArtifactAnswerRunes+100)
	req := request()
	req.Artifact = BuildArtifact(`agentarch-run: completion {"choices":[{"message":{"content":"`+long+`"}}]}`, "")

	body := Body(req)
	for _, want := range []string{"<details>", "```text", truncationNote, "</details>"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}
}

func TestBodyRecordsTheAbsenceAndTheTraceLink(t *testing.T) {
	req := request()
	req.Artifact = Artifact{
		Absent:   "the run pod's log could not be read",
		TraceURL: "http://localhost:3000/trace/abc",
	}

	body := Body(req)
	for _, want := range []string{
		"- Output: not attached (the run pod's log could not be read)",
		"- Trace: <http://localhost:3000/trace/abc>",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}
	if strings.Contains(body, "<details>") {
		t.Fatalf("body = %q, want no empty output block", body)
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

// A draft issue has no issue to comment on, so the handoff refuses it before
// the move and names the workaround. Failing at the comment would move the
// card and then report an error that says nothing about the cause.
func TestHandoffRefusesADraftIssueBeforeMovingTheCard(t *testing.T) {
	b := &fakeBoard{item: board.Item{Column: "Blocked", Draft: true}}
	svc := &Service{
		Secrets: &fakeCredentials{creds: boardconfig.Credentials{Token: "secret"}},
		Tokens:  &fakeTokens{token: "tok"},
		NewBoard: func(boardconfig.Workspace, string) board.Board {
			return b
		},
	}

	_, err := svc.Handoff(context.Background(), pinnedRequest())
	if err == nil {
		t.Fatal("handoff accepted a draft issue")
	}
	if !errors.Is(err, ErrPermanent) {
		t.Fatalf("error = %v, want a permanent error", err)
	}
	for _, want := range []string{"project draft issue", "create the card as an issue"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to contain %q", err, want)
		}
	}
	if len(b.moves) != 0 {
		t.Fatalf("moves = %v, want the card left where the board has it", b.moves)
	}
	if len(b.comments) != 0 {
		t.Fatalf("comments = %v, want no comment attempt", b.comments)
	}
}
