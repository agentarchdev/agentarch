package board

import (
	"errors"
	"fmt"
	"testing"
)

// The sentinels are the contract adapters and the workflow share. Wrapping
// them must leave errors.Is working and must not make one sentinel match
// another.
func TestSentinelsSurviveWrapping(t *testing.T) {
	sentinels := []error{ErrUnconfirmed, ErrColumnAbsent, ErrItemAbsent}

	for _, sentinel := range sentinels {
		wrapped := fmt.Errorf("move item: %w", sentinel)
		if !errors.Is(wrapped, sentinel) {
			t.Fatalf("errors.Is(%v, %v) = false, want true", wrapped, sentinel)
		}
		for _, other := range sentinels {
			if other != sentinel && errors.Is(wrapped, other) {
				t.Fatalf("errors.Is(%v, %v) = true, want false", wrapped, other)
			}
		}
	}
}
