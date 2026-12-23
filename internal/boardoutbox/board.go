package boardoutbox

import (
	"context"
	"errors"

	"github.com/agentarchdev/agentarch/internal/board"
)

// QueuedBoard wraps a board adapter so moves and comments go through the
// durable outbox while reads stay direct and authoritative. Every mutation is
// still confirmed by the adapter's read-back before the job completes.
type QueuedBoard struct {
	queue     Queue
	workspace string
	provider  string
	inner     board.Board
}

// Wrap returns inner with its writes queued. A nil queue returns inner so the
// deployment can opt out without changing the callers.
func Wrap(queue Queue, workspace, provider string, inner board.Board) board.Board {
	if queue == nil || inner == nil {
		return inner
	}
	return &QueuedBoard{queue: queue, workspace: workspace, provider: provider, inner: inner}
}

var _ board.Board = (*QueuedBoard)(nil)
var _ board.CardReader = (*QueuedBoard)(nil)
var _ board.ColumnReader = (*QueuedBoard)(nil)
var _ board.IssueWriter = (*QueuedBoard)(nil)

func (b *QueuedBoard) Read(ctx context.Context, ref board.ItemRef) (board.Item, error) {
	return b.inner.Read(ctx, ref)
}

func (b *QueuedBoard) Move(ctx context.Context, ref board.ItemRef, column string) error {
	id, err := b.queue.EnqueueMove(ctx, b.workspace, b.provider, ref, column)
	if err != nil {
		return err
	}
	return b.queue.Wait(ctx, id)
}

func (b *QueuedBoard) Comment(ctx context.Context, ref board.ItemRef, body, marker string) error {
	id, err := b.queue.EnqueueComment(ctx, b.workspace, b.provider, ref, body, marker)
	if err != nil {
		return err
	}
	return b.queue.Wait(ctx, id)
}

func (b *QueuedBoard) ReadCard(ctx context.Context, ref board.ItemRef) (board.Card, error) {
	reader, ok := b.inner.(board.CardReader)
	if !ok {
		return board.Card{}, errors.New("board outbox: the board cannot read card content")
	}
	return reader.ReadCard(ctx, ref)
}

func (b *QueuedBoard) ResolveColumns(ctx context.Context, ref board.ItemRef, names []string) (map[string]string, error) {
	reader, ok := b.inner.(board.ColumnReader)
	if !ok {
		return nil, errors.New("board outbox: the board cannot resolve columns")
	}
	return reader.ResolveColumns(ctx, ref, names)
}

func (b *QueuedBoard) CreateIssue(ctx context.Context, parent board.ItemRef, draft board.IssueDraft) (board.IssueRef, error) {
	writer, ok := b.inner.(board.IssueWriter)
	if !ok {
		return board.IssueRef{}, errors.New("board outbox: the board cannot create issues")
	}
	return writer.CreateIssue(ctx, parent, draft)
}

func (b *QueuedBoard) AddItemToProject(ctx context.Context, parent board.ItemRef, issue board.IssueRef) (board.ItemRef, error) {
	writer, ok := b.inner.(board.IssueWriter)
	if !ok {
		return board.ItemRef{}, errors.New("board outbox: the board cannot add project items")
	}
	return writer.AddItemToProject(ctx, parent, issue)
}

func (b *QueuedBoard) LinkParent(ctx context.Context, parent board.ItemRef, child board.IssueRef) error {
	writer, ok := b.inner.(board.IssueWriter)
	if !ok {
		return errors.New("board outbox: the board cannot link issues")
	}
	return writer.LinkParent(ctx, parent, child)
}

func (b *QueuedBoard) FindChild(ctx context.Context, parent board.ItemRef, marker string) (board.Child, bool, error) {
	writer, ok := b.inner.(board.IssueWriter)
	if !ok {
		return board.Child{}, false, errors.New("board outbox: the board cannot find child issues")
	}
	return writer.FindChild(ctx, parent, marker)
}
