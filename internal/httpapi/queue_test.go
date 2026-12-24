package httpapi_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type limitStore struct {
	*runs.MemoryStore
	max int
}

func (s *limitStore) Create(
	ctx context.Context,
	r runs.Run,
	idempotencyKey, requestHash string,
	mint func(context.Context) (string, error),
) (runs.Creation, error) {
	all, err := s.MemoryStore.All(ctx)
	if err != nil {
		return runs.Creation{}, err
	}
	live := 0
	for _, stored := range all {
		if stored.WorkspaceID == r.WorkspaceID &&
			(stored.Status == runs.StatusPending || stored.Status == runs.StatusRunning ||
				stored.Status == runs.StatusWaitingForApproval) {
			live++
		}
	}
	if live >= s.max {
		return runs.Creation{}, &runs.ConcurrencyLimitError{
			Scope: runs.ConcurrencyScopeWorkspace, Live: live, Limit: s.max, Kind: r.Definition.Kind,
		}
	}
	return s.MemoryStore.Create(ctx, r, idempotencyKey, requestHash, mint)
}

func TestCreateRunQueuesOverConcurrencyCapAndCanBeCanceled(t *testing.T) {
	var limited *limitStore
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		limited = &limitStore{MemoryStore: d.Store.(*runs.MemoryStore), max: 1}
		d.Store = limited
		d.Projection = limited
	})
	h.factory.setPolicy(&factory.Policy{Concurrency: &factory.ConcurrencyPolicy{MaxRuns: 1}})

	first := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-limit-first")
	if first.Code != http.StatusCreated {
		t.Fatalf("first create status = %d, want 201; body %s", first.Code, first.Body.String())
	}

	second := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-limit-second")
	if second.Code != http.StatusAccepted {
		t.Fatalf("queued create status = %d, want 202; body %s", second.Code, second.Body.String())
	}
	queued := decode(t, second)
	if queued["status"] != "queued" || queued["key"] != nil {
		t.Fatalf("queued create body = %v, want status queued without key", queued)
	}
	if second.Header().Get("Location") != "/v1/runs/"+queued["id"].(string) {
		t.Fatalf("Location = %q, want the queued run", second.Header().Get("Location"))
	}
	if starts := h.workflow.started(); len(starts) != 1 {
		t.Fatalf("workflow starts = %d, want only the first run", len(starts))
	}
	generated, _, _ := h.keys.stats()
	if generated != 1 {
		t.Fatalf("keys generated = %d, want only the first run", generated)
	}

	replay := h.do(t, "POST", "/v1/runs", userToken, validBody, "idem-limit-second")
	if replay.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d, want 202; body %s", replay.Code, replay.Body.String())
	}
	if got := decode(t, replay); got["id"] != queued["id"] || got["status"] != "queued" {
		t.Fatalf("replay body = %v, want original queued run", got)
	}
	if generated, _, _ := h.keys.stats(); generated != 1 {
		t.Fatalf("keys generated after replay = %d, want 1", generated)
	}

	runID := queued["id"].(string)
	revoke := h.do(t, "POST", "/v1/internal/runs/"+runID+"/revoke", internalToken, "", "")
	if revoke.Code != http.StatusConflict {
		t.Fatalf("revoke queued status = %d, want 409; body %s", revoke.Code, revoke.Body.String())
	}

	cancel := h.do(t, "POST", "/v1/runs/"+runID+"/cancel", userToken, "", "")
	if cancel.Code != http.StatusAccepted {
		t.Fatalf("cancel queued status = %d, want 202; body %s", cancel.Code, cancel.Body.String())
	}
	if got := decode(t, cancel); got["status"] != "canceled" {
		t.Fatalf("cancel body status = %v, want canceled", got["status"])
	}
	if cancels := h.workflow.canceled(); len(cancels) != 0 {
		t.Fatalf("temporal cancels = %v, want none for a queued run", cancels)
	}
	read := h.do(t, "GET", "/v1/runs/"+runID, userToken, "", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET canceled queued status = %d, want 200; body %s", read.Code, read.Body.String())
	}
	if got := decode(t, read); got["status"] != "canceled" {
		t.Fatalf("GET canceled queued body = %v, want canceled", got)
	}
	stored, err := h.store.Get(context.Background(), runID)
	if err != nil || stored.Status != runs.StatusCanceled || stored.UpdatedAt.IsZero() ||
		time.Since(stored.UpdatedAt) > time.Minute {
		t.Fatalf("stored queued run = %+v, %v", stored, err)
	}
}
