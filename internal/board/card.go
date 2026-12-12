package board

import "context"

// Card is the read-only content a coding run implements. Body is untrusted:
// it is written by whoever can create a card.
type Card struct {
	Title string
	Body  string
	URL   string
}

// CardReader reads one card's content. It is a separate seam from Board so a
// caller that only needs the title and body does not get move and comment.
type CardReader interface {
	ReadCard(ctx context.Context, ref ItemRef) (Card, error)
}
