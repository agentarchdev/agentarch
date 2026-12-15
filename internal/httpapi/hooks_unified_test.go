package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

func unifiedHookDo(t *testing.T, handler http.Handler, secret, event, deliveryID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return unifiedHookDoSynthetic(t, handler, secret, event, deliveryID, body, body)
}

func unifiedHookDoSynthetic(
	t *testing.T, handler http.Handler, secret, event, deliveryID, body, signedBody string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest("POST", "/v1/hooks/github", strings.NewReader(body))
	if secret != "" {
		request.Header.Set(webhook.SignatureHeader, webhook.Sign([]byte(secret), []byte(signedBody)))
	}
	if event != "" {
		request.Header.Set(webhook.EventHeader, event)
	}
	if deliveryID != "" {
		request.Header.Set(webhook.DeliveryHeader, deliveryID)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestUnifiedHookDispatchesPullEventsWithOnlyTheAppSecret(t *testing.T) {
	tests := []struct {
		name        string
		event       string
		fixture     string
		wantID      string
		disposition string
	}{
		{
			name:        "submitted review",
			event:       webhook.EventPullRequestReview,
			fixture:     "pull_request_review.submitted.json",
			wantID:      rejection.ID(rejection.SourcePullRequestReview, pullReviewKey),
			disposition: rejection.DispositionReviewChangesRequested,
		},
		{
			name:        "closed unmerged pull request",
			event:       webhook.EventPullRequest,
			fixture:     "pull_request.closed.json",
			wantID:      rejection.ID(rejection.SourcePullRequest, pullPRKey),
			disposition: rejection.DispositionPRClosedUnmerged,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
				d.HookSecret = []byte(hookSecret)
				d.PullHookSecret = nil
			})
			response := unifiedHookDo(t, h.handler, hookSecret, tt.event, "delivery-unified",
				readPullJSON(t, tt.fixture))
			if response.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
			}
			signals := rejections.recordedSignals()
			if len(signals) != 1 {
				t.Fatalf("signals = %+v, want one", signals)
			}
			signal := signals[0]
			if signal.RejectionID != tt.wantID || signal.Disposition != tt.disposition ||
				signal.DeliveryID != "delivery-unified" || signal.RunID != pullRunID {
				t.Fatalf("signal = %+v, want id %s disposition %s", signal, tt.wantID, tt.disposition)
			}
			if calls := starter.lesson(); len(calls) != 1 || calls[0] != "lesson-"+tt.wantID {
				t.Fatalf("lesson starts = %v, want [lesson-%s]", calls, tt.wantID)
			}
			if calls := starter.retire(); len(calls) != 0 {
				t.Fatalf("retire starts = %v, want none", calls)
			}
		})
	}
}

func TestUnifiedHookRejectsWrongSignatureAndTamperedPullBody(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = nil
	})
	body := readPullJSON(t, "pull_request_review.submitted.json")
	for _, tt := range []struct {
		name       string
		secret     string
		body       string
		signedBody string
	}{
		{name: "no signature", body: body, signedBody: body},
		{name: "wrong secret", secret: "other-secret", body: body, signedBody: body},
		{name: "body changed after signing", secret: hookSecret, body: body + " ", signedBody: body},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := unifiedHookDoSynthetic(t, h.handler, tt.secret, webhook.EventPullRequestReview,
				"delivery-unsigned", tt.body, tt.signedBody)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", response.Code)
			}
		})
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("unsigned delivery wrote state: signals=%d lessons=%v",
			rejections.signalCount(), starter.lesson())
	}
	if strings.Contains(h.logs.String(), hookSecret) {
		t.Fatal("logs leaked the webhook secret")
	}
}

func TestUnifiedHookCapsTheBodyAtOneMiB(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = nil
	})
	body := strings.Repeat("x", (1<<20)+1)
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventPullRequestReview, "delivery-big", body)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "1 MiB") {
		t.Fatalf("status = %d body = %s, want 400 1 MiB", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("oversized delivery wrote state: signals=%d lessons=%v",
			rejections.signalCount(), starter.lesson())
	}
}

func TestUnifiedHookRequiresItsOwnSecret(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = nil
		d.PullHookSecret = []byte(pullSecret)
	})
	response := unifiedHookDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-unconfigured",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "webhook is not configured") {
		t.Fatalf("body = %s, want webhook not configured", response.Body.String())
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("unconfigured hook did work: signals=%d lessons=%v",
			rejections.signalCount(), starter.lesson())
	}
}

func TestDedicatedPullHookRequiresItsOwnSecretEvenWhenTheAppSecretIsSet(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = nil
	})
	response := pullDo(t, h.handler, hookSecret, webhook.EventPullRequestReview, "delivery-unconfigured",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "pull webhook is not configured") {
		t.Fatalf("body = %s, want pull webhook not configured", response.Body.String())
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("unconfigured hook did work: signals=%d lessons=%v",
			rejections.signalCount(), starter.lesson())
	}
}

func TestDedicatedPullHookStillUsesItsOwnSecretAndPath(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = []byte(pullSecret)
	})
	body := readPullJSON(t, "pull_request_review.submitted.json")
	wrong := pullDo(t, h.handler, hookSecret, webhook.EventPullRequestReview, "delivery-wrong-secret", body)
	if wrong.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret status = %d, want 401", wrong.Code)
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("wrong secret wrote state: signals=%d lessons=%v",
			rejections.signalCount(), starter.lesson())
	}
	ok := pullDo(t, h.handler, pullSecret, webhook.EventPullRequestReview, "delivery-dedicated", body)
	if ok.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", ok.Code, ok.Body.String())
	}
	if rejections.signalCount() != 1 {
		t.Fatalf("signals = %d, want one", rejections.signalCount())
	}
	wantID := rejection.ID(rejection.SourcePullRequestReview, pullReviewKey)
	if calls := starter.lesson(); len(calls) != 1 || calls[0] != "lesson-"+wantID {
		t.Fatalf("lesson starts = %v, want [lesson-%s]", calls, wantID)
	}
}

func TestUnifiedHookAcceptsOtherVerifiedEventsWithoutDispatch(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = nil
		// The body is a valid pull event carrying a different event name. It
		// must be accepted and never decoded by either intake.
	})
	body := readPullJSON(t, "pull_request_review.submitted.json")
	for _, event := range []string{"ping", "installation", "issues"} {
		response := unifiedHookDo(t, h.handler, hookSecret, event, "delivery-"+event, body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("%s status = %d, want 202: %s", event, response.Code, response.Body.String())
		}
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 || len(starter.retire()) != 0 {
		t.Fatalf("other events wrote state: signals=%d lessons=%v retires=%v",
			rejections.signalCount(), starter.lesson(), starter.retire())
	}
}

func TestUnifiedHookPreservesMissingDeliveryIDForPullEvents(t *testing.T) {
	h, rejections, starter := pullHarness(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.PullHookSecret = nil
	})
	response := unifiedHookDo(t, h.handler, hookSecret, webhook.EventPullRequestReview, "",
		readPullJSON(t, "pull_request_review.submitted.json"))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	if rejections.signalCount() != 0 || len(starter.lesson()) != 0 {
		t.Fatalf("missing delivery id wrote state: signals=%d lessons=%v",
			rejections.signalCount(), starter.lesson())
	}
}
