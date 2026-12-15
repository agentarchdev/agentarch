package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

type fakeIssueCards struct {
	link  cardclaim.IssueLink
	found bool
	err   error
}

func (f *fakeIssueCards) LookupIssue(_ context.Context, _ string) (cardclaim.IssueLink, bool, error) {
	return f.link, f.found, f.err
}

const commentPayload = `{
  "action": "created",
  "issue": {"node_id": "I_1", "number": 42},
  "comment": {"id": 99, "body": "/answer q-1 a because safer"},
  "repository": {"full_name": "agentarchdev/agentarch"},
  "sender": {"login": "alice", "type": "User", "id": 123}
}`

func commentHookDo(t *testing.T, handler http.Handler, event, deliveryID, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest("POST", "/v1/hooks/github", strings.NewReader(body))
	request.Header.Set(webhook.SignatureHeader, webhook.Sign([]byte(hookSecret), []byte(body)))
	request.Header.Set(webhook.DeliveryHeader, deliveryID)
	request.Header.Set(webhook.EventHeader, event)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func commentHarness(t *testing.T, lookup *fakeIssueCards, mutate func(*httpapi.Deps)) (*harness, *fakeStarter, *fakeDeliveries) {
	t.Helper()
	starter := &fakeStarter{}
	deliveries := &fakeDeliveries{}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.BoardRoutes = routedIndex(t)
		d.CardStarter = starter
		d.Deliveries = deliveries
		if lookup != nil {
			d.IssueCards = lookup
		} else {
			d.IssueCards = nil
		}
		if mutate != nil {
			mutate(d)
		}
	})
	return h, starter, deliveries
}

func mappedIssue() *fakeIssueCards {
	return &fakeIssueCards{
		found: true,
		link: cardclaim.IssueLink{
			IssueNodeID: "I_1",
			CardKey:     "card-ws-a-7-PVTI_1",
			Provider:    "github",
			Project:     "7",
			Item:        "PVTI_1",
		},
	}
}

func TestCommentHookRoutesSignedCommandToMappedCard(t *testing.T) {
	h, starter, _ := commentHarness(t, mappedIssue(), nil)
	response := commentHookDo(t, h.handler, webhook.EventIssueComment, "delivery-comment", commentPayload)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if starter.count() != 1 {
		t.Fatalf("signalled %d, want one", starter.count())
	}
	input := starter.inputs[0]
	if input.Card.Workspace != "ws-a" || input.Card.Project != "7" || input.Card.Item != "PVTI_1" {
		t.Fatalf("card = %+v", input.Card)
	}
	event := starter.events[0]
	if event.Kind != cardworkflow.EventIssueComment || event.IssueNodeID != "I_1" ||
		event.CommentID != "99" || event.CommentBody != "/answer q-1 a because safer" ||
		event.Repository != "agentarchdev/agentarch" || event.DeliveryID != "delivery-comment" {
		t.Fatalf("event = %+v", event)
	}
	if event.Principal.Kind != principal.KindMember || event.Principal.ID != "alice" ||
		event.Principal.Resolution != principal.ResolutionMemberLogin {
		t.Fatalf("comment principal = %+v, want member alice", event.Principal)
	}
}

func TestCommentHookIgnoresNonCommandsUnknownIssuesAndNonCreatedActions(t *testing.T) {
	t.Run("non-command", func(t *testing.T) {
		h, starter, _ := commentHarness(t, mappedIssue(), nil)
		body := strings.Replace(commentPayload, `/answer q-1 a because safer`, `just chatting`, 1)
		response := commentHookDo(t, h.handler, webhook.EventIssueComment, "d", body)
		if response.Code != http.StatusAccepted || starter.count() != 0 {
			t.Fatalf("status=%d signals=%d, want 202 none", response.Code, starter.count())
		}
	})
	t.Run("unknown issue", func(t *testing.T) {
		h, starter, _ := commentHarness(t, &fakeIssueCards{}, nil)
		response := commentHookDo(t, h.handler, webhook.EventIssueComment, "d", commentPayload)
		if response.Code != http.StatusAccepted || starter.count() != 0 {
			t.Fatalf("status=%d signals=%d, want 202 none", response.Code, starter.count())
		}
	})
	t.Run("unrouted board", func(t *testing.T) {
		lookup := mappedIssue()
		lookup.link.Project = "99"
		lookup.link.CardKey = "card-ws-a-99-PVTI_1"
		h, starter, _ := commentHarness(t, lookup, nil)
		response := commentHookDo(t, h.handler, webhook.EventIssueComment, "d", commentPayload)
		if response.Code != http.StatusAccepted || starter.count() != 0 {
			t.Fatalf("status=%d signals=%d, want 202 none", response.Code, starter.count())
		}
	})
	t.Run("non-created action", func(t *testing.T) {
		h, starter, _ := commentHarness(t, mappedIssue(), nil)
		body := strings.Replace(commentPayload, `"action": "created"`, `"action": "edited"`, 1)
		response := commentHookDo(t, h.handler, webhook.EventIssueComment, "d", body)
		if response.Code != http.StatusAccepted || starter.count() != 0 {
			t.Fatalf("status=%d signals=%d, want 202 none", response.Code, starter.count())
		}
	})
	t.Run("other event", func(t *testing.T) {
		h, starter, _ := commentHarness(t, mappedIssue(), nil)
		response := commentHookDo(t, h.handler, "issues", "d", commentPayload)
		if response.Code != http.StatusAccepted || starter.count() != 0 {
			t.Fatalf("status=%d signals=%d, want 202 none", response.Code, starter.count())
		}
	})
}

func TestCommentHookMissingResolverAndMalformedBody(t *testing.T) {
	h, starter, _ := commentHarness(t, nil, nil)
	response := commentHookDo(t, h.handler, webhook.EventIssueComment, "d", commentPayload)
	if response.Code != http.StatusServiceUnavailable || starter.count() != 0 {
		t.Fatalf("status=%d signals=%d, want 503 none", response.Code, starter.count())
	}

	h2, starter2, _ := commentHarness(t, mappedIssue(), nil)
	malformed := strings.Replace(commentPayload, `"node_id": "I_1"`, `"node_id": ""`, 1)
	response = commentHookDo(t, h2.handler, webhook.EventIssueComment, "d2", malformed)
	if response.Code != http.StatusBadRequest || starter2.count() != 0 {
		t.Fatalf("malformed status=%d signals=%d, want 400 none", response.Code, starter2.count())
	}
}

func TestCommentHookLookupFailureAndDuplicateDelivery(t *testing.T) {
	lookup := mappedIssue()
	lookup.err = errors.New("database down")
	h, starter, _ := commentHarness(t, lookup, nil)
	response := commentHookDo(t, h.handler, webhook.EventIssueComment, "d", commentPayload)
	if response.Code != http.StatusInternalServerError || starter.count() != 0 {
		t.Fatalf("lookup failure status=%d signals=%d, want 500 none", response.Code, starter.count())
	}

	h2, starter2, deliveries := commentHarness(t, mappedIssue(), nil)
	if _, err := deliveries.Record(context.Background(), "d-dup"); err != nil {
		t.Fatalf("Record(): %v", err)
	}
	response = commentHookDo(t, h2.handler, webhook.EventIssueComment, "d-dup", commentPayload)
	if response.Code != http.StatusAccepted || starter2.count() != 0 {
		t.Fatalf("duplicate status=%d signals=%d, want 202 none", response.Code, starter2.count())
	}
}

func TestBoardHookPinsResolvedPrincipalOnTheEvent(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	response := hookDo(t, h.handler, hookSecret, "delivery-member", hookPayload)
	if response.Code != http.StatusAccepted || starter.count() != 1 {
		t.Fatalf("status=%d signals=%d", response.Code, starter.count())
	}
	p := starter.events[0].Principal
	if p.Kind != principal.KindMember || p.ID != "alice" || p.Resolution != principal.ResolutionMemberLogin {
		t.Fatalf("board principal = %+v, want member alice", p)
	}
	if starter.inputs[0].Members.IsZero() {
		t.Fatal("card input did not carry the pinned member directory")
	}

	// An unmapped user is workspace-attributed, a bot is a service actor.
	unknown := `{"action":"edited","project_number":"7","projects_v2_item":{"node_id":"PVTI_1"},` +
		`"changes":{"field_value":{"field_name":"Status","from":"Backlog","to":"development"}},` +
		`"sender":{"login":"carol","type":"User"}}`
	h2, starter2, _ := hookHarness(t, nil)
	response = hookDo(t, h2.handler, hookSecret, "delivery-unknown", unknown)
	if response.Code != http.StatusAccepted || starter2.count() != 1 {
		t.Fatalf("unknown status=%d signals=%d", response.Code, starter2.count())
	}
	if p := starter2.events[0].Principal; p.Kind != principal.KindWorkspace || p.ID != "ws-a" ||
		p.Resolution != principal.ResolutionUnknownUser {
		t.Fatalf("unknown principal = %+v", p)
	}

	bot := strings.Replace(unknown, `"login":"carol","type":"User"`, `"login":"deploy[bot]","type":"Bot"`, 1)
	h3, starter3, _ := hookHarness(t, nil)
	response = hookDo(t, h3.handler, hookSecret, "delivery-bot", bot)
	if response.Code != http.StatusAccepted || starter3.count() != 1 {
		t.Fatalf("bot status=%d signals=%d", response.Code, starter3.count())
	}
	if p := starter3.events[0].Principal; p.Kind != principal.KindService || p.ID != "bot:deploy[bot]" ||
		p.Resolution != principal.ResolutionNonUserActor {
		t.Fatalf("bot principal = %+v", p)
	}
}
