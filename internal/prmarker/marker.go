// Package prmarker builds the bounded comment markers the pull-request
// feedback loop writes to a card and to the linked pull request.
//
// A marker is the idempotence key for one comment: both writers read existing
// comments and skip posting when the marker is already present. Markers are
// therefore scoped so a redelivery or activity retry produces the same marker,
// while a distinct delivery or terminal follow-up outcome produces a distinct
// one and never collides with an earlier transient skip, start or stop.
package prmarker

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxMarkerRunes bounds one marker. It matches prcomment.MaxMarkerRunes; the
// prcomment client rejects a longer marker.
const MaxMarkerRunes = 240

const (
	prefixStarted = "pr-fix:"
	prefixSkipped = "pr-fix-skip:"
	prefixStopped = "pr-fix-stop:"
)

// Key identifies one repository, pull request and head commit.
func Key(repo string, number int, head string) string {
	return strings.ToLower(strings.TrimSpace(repo)) + "#" + fmt.Sprintf("%d", number) + "#" + strings.ToLower(strings.TrimSpace(head))
}

// Token is the deterministic 12-character scope token for one delivery or
// run id: the first six SHA-256 bytes, or "manual" when the id is empty.
func Token(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "manual"
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:6])
}

// Started is the marker for a started follow-up update.
func Started(key string) string {
	return marker(prefixStarted, key, "")
}

// Skipped is the marker for one transient skip delivery.
func Skipped(key, deliveryID string) string {
	return marker(prefixSkipped, key, ":"+Token(deliveryID))
}

// CardStopped is the marker for one terminal card skip delivery.
func CardStopped(key, deliveryID string) string {
	return marker(prefixStopped, key, ":"+Token(deliveryID))
}

// RunStopped is the marker for one terminal follow-up run stop.
func RunStopped(key, runID string) string {
	return marker(prefixStopped, key, ":run:"+Token(runID))
}

// marker keeps every marker within MaxMarkerRunes. In practice the key is
// already bounded (GitHub repository, pull number and commit id), but a long
// key is replaced by its SHA-256 digest so the marker stays bounded and
// deterministic without changing the prefix or suffix that scope it.
func marker(prefix, key, suffix string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	out := prefix + key + suffix
	if utf8.RuneCountInString(out) <= MaxMarkerRunes {
		return out
	}
	sum := sha256.Sum256([]byte(key))
	return prefix + hex.EncodeToString(sum[:]) + suffix
}
