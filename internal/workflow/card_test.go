package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.temporal.io/sdk/temporal"

	"github.com/agentarchdev/agentarch/internal/handoff"
)

type fakeCardReader struct {
	card Card
	err  error
	got  CardRequest
}

func (f *fakeCardReader) Read(_ context.Context, req CardRequest) (Card, error) {
	f.got = req
	return f.card, f.err
}

type fakeLogs struct {
	head handoff.LogChunk
	tail handoff.LogChunk
	err  error
}

func (f *fakeLogs) Head(context.Context, string, int64) (handoff.LogChunk, error) {
	return f.head, f.err
}

func (f *fakeLogs) Tail(context.Context, string, int64) (handoff.LogChunk, error) {
	return f.tail, f.err
}

func TestReadCardReturnsTheCard(t *testing.T) {
	reader := &fakeCardReader{card: Card{Title: "Fix it", Body: "the body", URL: "https://example/1"}}
	activities := &Activities{Cards: reader}

	card, err := activities.ReadCard(context.Background(), CardRequest{
		WorkspaceID: "ws-1", Provider: "github", Board: "1", Item: "PVTI_1",
	})
	if err != nil {
		t.Fatalf("ReadCard() unexpected error: %v", err)
	}
	if card.Body != "the body" || card.Title != "Fix it" {
		t.Fatalf("ReadCard() = %+v, want the card", card)
	}
	if reader.got.Item != "PVTI_1" || reader.got.Board != "1" {
		t.Fatalf("ReadCard() request = %+v, want the card reference", reader.got)
	}
}

func TestReadCardFailuresAreNotRetried(t *testing.T) {
	cases := map[string]struct {
		reader *fakeCardReader
		want   string
	}{
		"unreadable": {
			reader: &fakeCardReader{err: errors.New("Secret control-plane/agentarch-github-ws-1: not found")},
			want:   "read card PVTI_1",
		},
		"empty": {
			reader: &fakeCardReader{card: Card{}},
			want:   "has no body or title",
		},
		"too large": {
			reader: &fakeCardReader{card: Card{Body: strings.Repeat("x", MaxCardBytes+1)}},
			want:   "at most 65536",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			activities := &Activities{Cards: tc.reader}
			_, err := activities.ReadCard(context.Background(), CardRequest{Item: "PVTI_1"})
			if err == nil {
				t.Fatalf("ReadCard() error = nil, want a failure")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadCard() error = %v, want %q", err, tc.want)
			}
			var applicationErr *temporal.ApplicationError
			if !errors.As(err, &applicationErr) || !applicationErr.NonRetryable() {
				t.Fatalf("ReadCard() error = %v, want a non-retryable application error", err)
			}
		})
	}
}

func TestReadCardWithoutAReaderIsNotRetried(t *testing.T) {
	activities := &Activities{}
	_, err := activities.ReadCard(context.Background(), CardRequest{Item: "PVTI_1"})
	if err == nil || !strings.Contains(err.Error(), "board card reader is not configured") {
		t.Fatalf("ReadCard() error = %v, want the configuration failure", err)
	}
	var applicationErr *temporal.ApplicationError
	if !errors.As(err, &applicationErr) || !applicationErr.NonRetryable() {
		t.Fatalf("ReadCard() error = %v, want a non-retryable application error", err)
	}
}

func TestReadArtifactReturnsThePullRequest(t *testing.T) {
	logs := &fakeLogs{
		head: handoff.LogChunk{Text: "agentarch-run: base-commit abc123\n"},
		tail: handoff.LogChunk{Text: strings.Join([]string{
			"agentarch-run: branch agentarch/run-run-1",
			"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/7",
			"agentarch-run: result done",
		}, "\n")},
	}
	activities := &Activities{Logs: logs}

	artifact, err := activities.ReadArtifact(context.Background(), testRunID)
	if err != nil {
		t.Fatalf("ReadArtifact() unexpected error: %v", err)
	}
	if artifact.PullRequest == nil || artifact.PullRequest.URL != "https://github.com/agentarchdev/agentarch/pull/7" {
		t.Fatalf("ReadArtifact() pull request = %+v, want the marker", artifact.PullRequest)
	}
	if artifact.PullRequest.BaseCommit != "abc123" {
		t.Fatalf("ReadArtifact() base commit = %q, want the head marker", artifact.PullRequest.BaseCommit)
	}
}

func TestReadArtifactWithoutALogReaderSaysSo(t *testing.T) {
	artifact, err := (&Activities{}).ReadArtifact(context.Background(), testRunID)
	if err != nil {
		t.Fatalf("ReadArtifact() unexpected error: %v", err)
	}
	if !strings.Contains(artifact.Absent, "log reader is not configured") {
		t.Fatalf("ReadArtifact() = %+v, want the absent reason", artifact)
	}
}
