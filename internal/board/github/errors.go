package github

import (
	"context"
	"errors"
	"net"
	"strings"
)

// isTimeout reports whether an HTTP transport error is a client-side timeout.
// GitHub does not answer a request it timed out; the mutation may still have
// applied, so the caller maps this to board.ErrUnconfirmed.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// snippet bounds an error body so a proxy's HTML page does not flood a log or
// a run's error field.
func snippet(payload []byte) string {
	text := strings.TrimSpace(string(payload))
	if len(text) > 200 {
		return text[:200]
	}
	return text
}
