package webhook

import (
	"errors"
	"testing"
	"time"
)

func TestDecodeIssueReadsOpenedAndLabeledDeliveries(t *testing.T) {
	body := []byte(`{"action":"labeled","issue":{"node_id":"I_1","number":12,"title":" Fix ","body":"Detail","html_url":"https://example.invalid/o/r/issues/12","labels":[{"name":"agentarch"}]},"repository":{"full_name":"o/r"},"sender":{"login":"alice","type":"User","id":7}}`)
	result, err := DecodeIssue("d-1", body, time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("DecodeIssue: %v", err)
	}
	if result.Action != "labeled" || result.IssueNodeID != "I_1" || result.Number != 12 ||
		result.Title != "Fix" || result.Repository != "o/r" || result.Sender.Login != "alice" ||
		len(result.Labels) != 1 || result.PayloadDigest == "" {
		t.Fatalf("result = %+v", result)
	}
	ignored := []byte(`{"action":"closed","issue":{"node_id":"I_1","number":12,"title":"Fix"},"repository":{"full_name":"o/r"},"sender":{"login":"alice","type":"User"}}`)
	if _, err := DecodeIssue("d-2", ignored, time.Now()); !errors.Is(err, ErrIssueIgnored) {
		t.Fatalf("closed error = %v, want ErrIssueIgnored", err)
	}
	malformed := []byte(`{"action":"opened","issue":{"node_id":"I_1"},"repository":{"full_name":"o/r"}}`)
	if _, err := DecodeIssue("d-3", malformed, time.Now()); err == nil {
		t.Fatal("malformed opened payload was accepted")
	}
}
