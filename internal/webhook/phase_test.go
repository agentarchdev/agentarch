package webhook

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDecodeIssueCommentReadsTheCreatedFixture(t *testing.T) {
	body, err := os.ReadFile("testdata/issue_comment.created.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	result, err := DecodeIssueComment("delivery-comment", body, now)
	if err != nil {
		t.Fatalf("DecodeIssueComment() unexpected error: %v", err)
	}
	if result.Provider != ProviderGitHub {
		t.Fatalf("provider = %q", result.Provider)
	}
	event := result.Event
	if event.Kind != "issue_comment" || event.Event != "issue_comment" || event.Action != "created" {
		t.Fatalf("event identity = %+v", event)
	}
	if event.DeliveryID != "delivery-comment" || event.IssueNodeID != "I_kwDOExampleIssue1" ||
		event.Repository != "agentarchdev/agentarch" || event.CommentID != "987654321" ||
		event.CommentBody != "/answer q-1 option-a because it is safer" {
		t.Fatalf("event fields = %+v", event)
	}
	if event.Actor != "alice" || event.ActorType != "User" || event.ActorID != "12345" ||
		event.ContentNodeID != event.IssueNodeID {
		t.Fatalf("event actor/content = %+v", event)
	}
	if len(event.PayloadDigest) != 64 || !event.OccurredAt.Equal(now) {
		t.Fatalf("event digest/time = %q %v", event.PayloadDigest, event.OccurredAt)
	}
}

func TestDecodeIssueCommentIgnoresNonCreatedActions(t *testing.T) {
	body := strings.Replace(string(mustFixture(t)), `"action": "created"`, `"action": "edited"`, 1)
	if _, err := DecodeIssueComment("d", []byte(body), time.Now()); !errors.Is(err, ErrIssueCommentIgnored) {
		t.Fatalf("DecodeIssueComment(edited) error = %v, want ErrIssueCommentIgnored", err)
	}
}

func TestDecodeIssueCommentRejectsMalformedRequiredFields(t *testing.T) {
	for _, tt := range []struct {
		name string
		old  string
		new  string
	}{
		{name: "missing issue node", old: `"node_id": "I_kwDOExampleIssue1"`, new: `"node_id": ""`},
		{name: "missing comment id", old: `"id": 987654321`, new: `"id": ""`},
		{name: "missing repository", old: `"full_name": "agentarchdev/agentarch"`, new: `"full_name": ""`},
		{name: "missing sender login", old: `"login": "alice"`, new: `"login": ""`},
		{name: "missing sender type", old: `"type": "User"`, new: `"type": ""`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := strings.Replace(string(mustFixture(t)), tt.old, tt.new, 1)
			if body == string(mustFixture(t)) {
				t.Fatal("mutation did not change the fixture")
			}
			if _, err := DecodeIssueComment("d", []byte(body), time.Now()); err == nil {
				t.Fatal("DecodeIssueComment() accepted a malformed delivery")
			}
		})
	}
}

func mustFixture(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/issue_comment.created.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return body
}

func TestBoardDecodePreservesContentNodeIDSibling(t *testing.T) {
	body := readRecordedDelivery(t)
	result, err := GitHub{}.Decode("d", body, time.Now())
	if err != nil {
		t.Fatalf("Decode(): %v", err)
	}
	if result.Event.ContentNodeID == "" || result.Event.ContentNodeID == result.Item {
		t.Fatalf("content_node_id = %q, item = %q: want the issue node preserved separately",
			result.Event.ContentNodeID, result.Item)
	}
	if result.Event.Event != EventProjectsV2Item || result.Event.Action != "edited" ||
		result.Event.PayloadDigest == "" {
		t.Fatalf("event metadata = %+v", result.Event)
	}
}

func TestParseCommentGrammarAndBounds(t *testing.T) {
	if _, ok := ParseComment("hello /answer q-1 a"); ok {
		t.Fatal("a non-command comment was parsed as a command")
	}
	if _, ok := ParseComment("/answerfoo q-1 a"); ok {
		t.Fatal("/answerfoo was parsed as a command")
	}
	command, ok := ParseComment("  /answer q-1 option-a   because   it is safer  ")
	if !ok || !command.Valid || command.QuestionID != "q-1" || command.OptionID != "option-a" ||
		command.Reason != "because it is safer" {
		t.Fatalf("ParseComment(valid) = %+v %v", command, ok)
	}
	if command, ok := ParseComment("/answer q-1"); !ok || command.Valid || command.Problem == "" {
		t.Fatalf("ParseComment(missing option) = %+v %v, want invalid command", command, ok)
	}
	if command, ok := ParseComment("/answer q-1 bad/option"); !ok || command.Valid {
		t.Fatalf("ParseComment(unsafe option) = %+v %v, want invalid", command, ok)
	}
	long := "/answer q-1 a " + strings.Repeat("r", 1000)
	command, ok = ParseComment(long)
	if !ok || !command.Valid || len([]rune(command.Reason)) > 500 {
		t.Fatalf("ParseComment(long reason) len=%d valid=%v ok=%v", len([]rune(command.Reason)), command.Valid, ok)
	}
}
