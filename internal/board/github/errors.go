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

// permissionErrorMessage reports whether a GraphQL error names a missing scope
// or permission. GitHub returns a 200 with such an error envelope where a REST
// call would return 403; treating it as ErrAccessDenied keeps the CLI's hint
// truthful instead of labelling the refusal an unconfirmed mutation.
func permissionErrorMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, marker := range []string{
		"resource not accessible",
		"not accessible by",
		"insufficient",
		"permission",
		"must have",
		"scope",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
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
