package webhook

import (
	"errors"
	"strings"
	"testing"
	"time"
)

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
