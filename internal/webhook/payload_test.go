package webhook

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// recordedDelivery is the redacted body of delivery 652fd584-f681-11f1-9320-
// 1f9d5b1b83c6: a real GitHub `projects_v2_item` edited delivery, captured
// against the isolated stack on 2026-12-12.
const recordedDelivery = "testdata/projects_v2_item.edited.json"

func readRecordedDelivery(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile(recordedDelivery)
	if err != nil {
		t.Fatalf("read recorded delivery: %v", err)
	}
	return body
}

func TestGitHubDecodeReadsARecordedDelivery(t *testing.T) {
	body := readRecordedDelivery(t)
	now := time.Date(2026, 12, 12, 23, 11, 44, 0, time.UTC)
	result, err := GitHub{}.Decode("652fd584-f681-11f1-9320-1f9d5b1b83c6", body, now)
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	// The project number is nested in the change and arrives as a JSON number.
	if result.Provider != ProviderGitHub || result.Project != "1" {
		t.Fatalf("result = %+v, want github project 1", result)
	}
	// The item, not the issue behind it. A later read or move addresses the
	// item node, so the issue node must never stand in for it.
	if result.Item != "PVTI_lADOFfO3v84BvnESzhQ6cL8" {
		t.Fatalf("item = %q, want the project item PVTI_lADOFfO3v84BvnESzhQ6cL8", result.Item)
	}
	var shape struct {
		ProjectsV2Item struct {
			NodeID        string `json:"node_id"`
			ContentNodeID string `json:"content_node_id"`
		} `json:"projects_v2_item"`
	}
	if err := json.Unmarshal(body, &shape); err != nil {
		t.Fatalf("unmarshal recorded delivery: %v", err)
	}
	if shape.ProjectsV2Item.ContentNodeID == "" ||
		shape.ProjectsV2Item.ContentNodeID == shape.ProjectsV2Item.NodeID {
		t.Fatalf("recorded delivery content_node_id = %q, node_id = %q: the fixture must keep them different",
			shape.ProjectsV2Item.ContentNodeID, shape.ProjectsV2Item.NodeID)
	}
	// The field and the option ids are what a stage policy matches on.
	var payload Payload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal recorded delivery: %v", err)
	}
	change := payload.Changes.FieldValue
	if change.FieldName != "Status" {
		t.Fatalf("field = %q, want Status", change.FieldName)
	}
	if change.From.ID != "f75ad846" || change.From.Name != "Todo" {
		t.Fatalf("from = %+v, want f75ad846 Todo", change.From)
	}
	if change.To.ID != "47fc9ee4" || change.To.Name != "In Progress" {
		t.Fatalf("to = %+v, want 47fc9ee4 In Progress", change.To)
	}
	event := result.Event
	if event.DeliveryID != "652fd584-f681-11f1-9320-1f9d5b1b83c6" || event.Kind != "column_changed" {
		t.Fatalf("event = %+v, want a column change for the recorded delivery", event)
	}
	if event.From != "Todo" || event.To != "In Progress" {
		t.Fatalf("columns = %q -> %q, want Todo -> In Progress", event.From, event.To)
	}
	if event.Actor != "octocat" {
		t.Fatalf("actor = %q, want the redacted sender", event.Actor)
	}
	if !event.OccurredAt.Equal(now) {
		t.Fatalf("occurred_at = %v, want %v", event.OccurredAt, now)
	}
}

func TestGitHubDecodeKeepsTheItemWhenTheContentNodeDiffers(t *testing.T) {
	// A payload that carries both nodes: the issue id must not win.
	body := strings.Replace(string(readRecordedDelivery(t)),
		`"content_type": "Issue",`,
		`"content_type": "Issue", "content": {"node_id": "I_kwDOWQ8iTc8AAAABn3ZTvQ"},`, 1)
	result, err := GitHub{}.Decode("d", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	if result.Item != "PVTI_lADOFfO3v84BvnESzhQ6cL8" {
		t.Fatalf("item = %q, want the project item, not the issue node", result.Item)
	}
}

func TestGitHubDecodeAcceptsAStringProjectNumber(t *testing.T) {
	body := strings.Replace(string(readRecordedDelivery(t)), `"project_number": 1,`, `"project_number": "1",`, 1)
	result, err := GitHub{}.Decode("d", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	if result.Project != "1" {
		t.Fatalf("project = %q, want 1", result.Project)
	}
}

func TestNumericStringRejectsANonNumber(t *testing.T) {
	var number NumericString
	if err := json.Unmarshal([]byte(`"1"`), &number); err != nil {
		t.Fatalf("unmarshal a quoted number: %v", err)
	}
	if number != "1" {
		t.Fatalf("number = %q, want 1", number)
	}
	if err := json.Unmarshal([]byte(`true`), &number); err == nil {
		t.Fatal("unmarshal a boolean was accepted")
	}
}

func TestVerifyAcceptsAValidSignature(t *testing.T) {
	secret := []byte("s3cret")
	body := []byte(`{"action":"edited"}`)
	if err := Verify(secret, Sign(secret, body), body); err != nil {
		t.Fatalf("Verify() unexpected error: %v", err)
	}
}

func TestVerifyRejectsWhatItCannotTrust(t *testing.T) {
	secret := []byte("s3cret")
	body := []byte(`{"action":"edited"}`)
	valid := Sign(secret, body)

	tests := []struct {
		name   string
		secret []byte
		header string
		body   []byte
	}{
		{name: "missing header", secret: secret, header: "", body: body},
		{name: "no prefix", secret: secret, header: strings.TrimPrefix(valid, "sha256="), body: body},
		{name: "sha1 prefix", secret: secret, header: "sha1=abcd", body: body},
		{name: "not hex", secret: secret, header: "sha256=zzzz", body: body},
		{name: "short digest", secret: secret, header: "sha256=abcd", body: body},
		{name: "body changed", secret: secret, header: valid, body: []byte(`{"action":"edited"} `)},
		{name: "wrong secret", secret: []byte("other"), header: valid, body: body},
		{name: "no secret", secret: nil, header: valid, body: body},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Verify(tt.secret, tt.header, tt.body)
			if err == nil {
				t.Fatal("Verify() accepted an untrusted delivery")
			}
			if tt.secret != nil && !errors.Is(err, ErrSignature) {
				t.Fatalf("Verify() = %v, want ErrSignature", err)
			}
		})
	}
}

const editedPayload = `{
  "action": "edited",
  "project_number": "7",
  "projects_v2_item": {
    "node_id": "PVTI_1",
    "content": {"node_id": "I_1"}
  },
  "changes": {
    "field_value": {
      "field_name": "Status",
      "from": "Backlog",
      "to": {"id": "OPT_dev", "name": "development"}
    }
  },
  "sender": {"login": "alice"}
}`

func TestGitHubDecodeReadsAColumnChange(t *testing.T) {
	now := time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC)
	result, err := GitHub{}.Decode("delivery-1", []byte(editedPayload), now)
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	if result.Provider != ProviderGitHub || result.Project != "7" {
		t.Fatalf("result = %+v, want github project 7", result)
	}
	// The project item, not the issue behind it: a later board read or move
	// addresses the item node.
	if result.Item != "PVTI_1" {
		t.Fatalf("item = %q, want the project item PVTI_1", result.Item)
	}
	event := result.Event
	if event.DeliveryID != "delivery-1" || event.Kind != "column_changed" {
		t.Fatalf("event = %+v, want a column change for delivery-1", event)
	}
	if event.From != "Backlog" || event.To != "development" {
		t.Fatalf("columns = %q -> %q, want Backlog -> development", event.From, event.To)
	}
	if event.Actor != "alice" {
		t.Fatalf("actor = %q, want alice", event.Actor)
	}
	if !event.OccurredAt.Equal(now) {
		t.Fatalf("occurred_at = %v, want %v", event.OccurredAt, now)
	}
}

func TestGitHubDecodeAcceptsAStringColumn(t *testing.T) {
	body := strings.Replace(editedPayload,
		`{"id": "OPT_dev", "name": "development"}`, `"development"`, 1)
	result, err := GitHub{}.Decode("d", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	if result.Event.To != "development" {
		t.Fatalf("to = %q, want development", result.Event.To)
	}
}

func TestGitHubDecodeFallsBackToTheContentNode(t *testing.T) {
	body := strings.Replace(editedPayload, `"node_id": "PVTI_1",`, "", 1)
	result, err := GitHub{}.Decode("d", []byte(body), time.Now())
	if err != nil {
		t.Fatalf("Decode() unexpected error: %v", err)
	}
	if result.Item != "I_1" {
		t.Fatalf("item = %q, want the content node I_1", result.Item)
	}
}

// GitHub sends an item event for every change to a card, not just a column
// change, and the created and deleted shapes carry no project number at all.
// Those deliveries are accepted and ignored; answering them as malformed marks
// a healthy hook as failing in the repository's delivery log. The live proof on
// 2026-12-14 saw exactly that: `created` answered 400 and `edited` 202 on the
// same hook.
func TestGitHubDecodeIgnoresAnItemEventThatIsNotAColumnChange(t *testing.T) {
	body := `{"action":"created","projects_v2_item":{"node_id":"PVTI_1",` +
		`"content":{"node_id":"I_1"}},"sender":{"login":"bolacha","type":"User"}}`
	_, err := (GitHub{}).Decode("d-created", []byte(body), time.Now())
	if !errors.Is(err, ErrNotAColumnChange) {
		t.Fatalf("Decode(created) = %v, want ErrNotAColumnChange so the hook answers 202", err)
	}
}

func TestGitHubDecodeRefusesWhatItCannotRoute(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name string
		id   string
		body string
		want error
	}{
		{name: "no delivery id", id: " ", body: editedPayload},
		{name: "no project", id: "d", body: strings.Replace(editedPayload, `"project_number": "7",`, "", 1)},
		{name: "no item", id: "d", body: strings.NewReplacer(
			`"node_id": "PVTI_1",`, "",
			`{"node_id": "I_1"}`, `{}`,
		).Replace(editedPayload)},
		{name: "not json", id: "d", body: `{`},
		{name: "other action", id: "d", body: strings.Replace(editedPayload,
			`"action": "edited"`, `"action": "created"`, 1)},
		{name: "other field", id: "d", body: strings.Replace(editedPayload,
			`"field_name": "Status"`, `"field_name": "Assignees"`, 1)},
		{name: "no target", id: "d", body: strings.Replace(editedPayload,
			`"to": {"id": "OPT_dev", "name": "development"}`, `"to": null`, 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := (GitHub{}).Decode(tt.id, []byte(tt.body), now); err == nil {
				t.Fatal("Decode() accepted a delivery it cannot act on")
			}
		})
	}
}
