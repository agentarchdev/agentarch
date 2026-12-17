package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/auth"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

const (
	testBuildBaseRepo   = "ghcr.io/agentarchdev/agentarch/harness-base"
	testBuildBaseDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testBuildBaseRef    = testBuildBaseRepo + "@" + testBuildBaseDigest
	testBuildCommit     = "8af1200a1b2c3d4e5f60718293a4b5c6d7e8f901"
	testBuildRepo       = "agentarchdev/agentarch-config"
)

func testBuildRecipe(name string) []byte {
	return []byte("name: " + name + "\nbase: " + testBuildBaseRef + "\nsetup:\n  - echo hello\n")
}

type runtimeReader struct {
	files map[string][]byte
}

func (r *runtimeReader) ReadRecipe(_ context.Context, _, _, path string) ([]byte, error) {
	raw, ok := r.files[path]
	if !ok {
		return nil, &runtimebuild.RecipeReadError{Kind: "recipe_not_found", Detail: "recipe not found"}
	}
	return raw, nil
}

func (r *runtimeReader) DefaultBranch(context.Context, string) (string, error) {
	return "main", nil
}

func (r *runtimeReader) BranchHead(context.Context, string, string) (string, error) {
	return testBuildCommit, nil
}

func (r *runtimeReader) ListRecipes(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func (r *runtimeReader) PathExists(context.Context, string, string, string) (bool, error) {
	return false, nil
}

type fakeBuilder struct{}

func (fakeBuilder) Dispatch(context.Context, runtimebuild.Build) (runtimebuild.WorkflowRun, error) {
	return runtimebuild.WorkflowRun{}, errors.New("not called")
}
func (fakeBuilder) FindRun(context.Context, string) (runtimebuild.WorkflowRun, bool, error) {
	return runtimebuild.WorkflowRun{}, false, nil
}
func (fakeBuilder) GetRun(context.Context, int64) (runtimebuild.WorkflowRun, error) {
	return runtimebuild.WorkflowRun{}, errors.New("not called")
}
func (fakeBuilder) ListJobs(context.Context, int64) ([]runtimebuild.WorkflowJob, error) {
	return nil, nil
}
func (fakeBuilder) ListArtifacts(context.Context, int64) ([]runtimebuild.WorkflowArtifact, error) {
	return nil, nil
}
func (fakeBuilder) DownloadArtifact(context.Context, runtimebuild.WorkflowArtifact, int) ([]byte, error) {
	return nil, errors.New("not called")
}
func (fakeBuilder) GetJobLog(context.Context, int64, int) (string, error) { return "", nil }
func (fakeBuilder) CancelRun(context.Context, int64) error                { return nil }

type runtimeIdentityVerifier struct {
	principal principal.Principal
}

func (v runtimeIdentityVerifier) Verify(*http.Request) error { return nil }
func (v runtimeIdentityVerifier) VerifyIdentity(r *http.Request) (principal.Principal, error) {
	if r.Header.Get("Authorization") == "Bearer user-token" {
		return v.principal, nil
	}
	return principal.Principal{}, errors.New("bad token")
}

func testRuntimeBuildConfig(allowed []string) runtimebuild.Config {
	return runtimebuild.Config{
		Enabled:           true,
		Registry:          "ghcr.io",
		ImagePrefix:       "agentarchdev/agentarch/runtimes",
		HarnessBase:       testBuildBaseRef,
		ConfigRepository:  testBuildRepo,
		AllowedRegistries: []string{"ghcr.io"},
		AllowedPrincipals: allowed,
		Concurrency:       1,
		BuildTimeout:      45 * time.Minute,
		PollInterval:      10 * time.Second,
	}.Normalize()
}

func newRuntimeBuildHarness(t *testing.T, allowed []string) (*harness, *runtimebuild.Service) {
	t.Helper()
	return newRuntimeBuildHarnessWithConfig(t, testRuntimeBuildConfig(allowed))
}

func newRuntimeBuildHarnessWithConfig(t *testing.T, cfg runtimebuild.Config) (*harness, *runtimebuild.Service) {
	t.Helper()
	store := runtimebuild.NewMemoryStore()
	reader := &runtimeReader{files: map[string][]byte{
		"runtimes/workbench.yaml": testBuildRecipe("workbench"),
		"runtimes/other.yaml":     testBuildRecipe("other"),
	}}
	svc := runtimebuild.NewService(
		cfg, store, reader, fakeBuilder{},
		&runtimebuild.PinProposer{}, "test-owner",
	)
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.RuntimeBuilds = svc
		d.UserAuth = runtimeIdentityVerifier{principal: principal.Authenticated("alice-subject", "alice", "", "")}
	})
	return h, svc
}

func validRuntimeBuildBody(runtime string) string {
	return `{"repository":"` + testBuildRepo + `","commit":"` + testBuildCommit +
		`","runtime":"` + runtime + `"}`
}

func assertProblem(t *testing.T, rec interface {
	Result() *http.Response
}, wantStatus int) {
	t.Helper()
	resp := rec.Result()
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d", resp.StatusCode, wantStatus)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("Content-Type = %q, want application/problem+json", ct)
	}
}

func TestRuntimeBuildCreateReplayConflictAndLocation(t *testing.T) {
	h, _ := newRuntimeBuildHarness(t, []string{"alice"})

	first := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-1")
	if first.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body %s", first.Code, first.Body.String())
	}
	var created runtimebuild.Build
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.ID == "" || !strings.HasPrefix(created.ID, "rb_") {
		t.Fatalf("id = %q, want rb_ prefix", created.ID)
	}
	if created.Status != runtimebuild.StatusQueued || created.Stage != runtimebuild.StageQueued {
		t.Fatalf("status/stage = %q/%q, want queued/queued", created.Status, created.Stage)
	}
	if got := first.Header().Get("Location"); got != "/v1/runtime-builds/"+created.ID {
		t.Fatalf("Location = %q, want build URI", got)
	}
	if created.Recipe.Repository != testBuildRepo || created.Recipe.Commit != testBuildCommit ||
		created.Recipe.Path != "runtimes/workbench.yaml" || created.Recipe.Name != "workbench" {
		t.Fatalf("recipe = %+v", created.Recipe)
	}
	if len(created.Platforms.Requested) != 2 || created.Platforms.Requested[0] != "linux/amd64" ||
		created.Platforms.Requested[1] != "linux/arm64" {
		t.Fatalf("platforms = %v, want default multi-arch", created.Platforms.Requested)
	}
	if created.Trigger != runtimebuild.TriggerRequest {
		t.Fatalf("trigger = %q", created.Trigger)
	}
	if created.RequestedBy.Subject != "alice-subject" || created.RequestedBy.Login != "alice" {
		t.Fatalf("requested_by = %+v", created.RequestedBy)
	}
	if _, leaked := decode(t, first)["recipe_yaml"]; leaked {
		t.Fatalf("response exposed recipe_yaml")
	}

	replay := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-1")
	if replay.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d, want 202; body %s", replay.Code, replay.Body.String())
	}
	if got := decode(t, replay)["id"]; got != created.ID {
		t.Fatalf("replay id = %v, want %s", got, created.ID)
	}

	conflict := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("other"), "idem-1")
	assertProblem(t, conflict, http.StatusConflict)

	// The same content under a different key returns the existing build
	// instead of spending a second build.
	duplicate := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-2")
	if duplicate.Code != http.StatusAccepted {
		t.Fatalf("content-duplicate status = %d, want 202; body %s", duplicate.Code, duplicate.Body.String())
	}
	if got := decode(t, duplicate)["id"]; got != created.ID {
		t.Fatalf("content-duplicate id = %v, want %s", got, created.ID)
	}

	// Different build content for the same runtime while the first is active
	// conflicts.
	active := h.do(t, "POST", "/v1/runtime-builds", userToken,
		`{"commit":"`+testBuildCommit+`","runtime":"workbench","platforms":["linux/amd64"]}`, "idem-3")
	assertProblem(t, active, http.StatusConflict)
}

func TestRuntimeBuildCreateValidationAndTrigger(t *testing.T) {
	h, _ := newRuntimeBuildHarness(t, []string{"*"})

	missingKey := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "")
	assertProblem(t, missingKey, http.StatusUnprocessableEntity)

	trigger := h.do(t, "POST", "/v1/runtime-builds", userToken,
		`{"commit":"`+testBuildCommit+`","runtime":"workbench","trigger":"base_update"}`, "idem-trigger")
	assertProblem(t, trigger, http.StatusUnprocessableEntity)
	if !strings.Contains(trigger.Body.String(), "trigger is server-controlled") {
		t.Fatalf("trigger refusal body = %s", trigger.Body.String())
	}
	unknown := h.do(t, "POST", "/v1/runtime-builds", userToken,
		`{"commit":"`+testBuildCommit+`","runtime":"workbench","images":[]}`, "idem-unknown")
	assertProblem(t, unknown, http.StatusUnprocessableEntity)
	nested := h.do(t, "POST", "/v1/runtime-builds", userToken,
		`{"commit":"`+testBuildCommit+`","runtime":"workbench","recipe_path":"runtimes/nested/workbench.yaml"}`, "idem-nested")
	assertProblem(t, nested, http.StatusUnprocessableEntity)
	missing := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("missing"), "idem-missing")
	assertProblem(t, missing, http.StatusUnprocessableEntity)
	if !strings.Contains(missing.Body.String(), "recipe_not_found") {
		t.Fatalf("missing recipe body = %s", missing.Body.String())
	}
	tooLong := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"),
		strings.Repeat("k", 256))
	assertProblem(t, tooLong, http.StatusUnprocessableEntity)
}

func TestRuntimeBuildAuthorizationAllowList(t *testing.T) {
	h, _ := newRuntimeBuildHarness(t, []string{"alice"})
	rec := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-a")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("listed principal status = %d, want 202; body %s", rec.Code, rec.Body.String())
	}

	denied, _ := newRuntimeBuildHarness(t, []string{"bob"})
	rec = denied.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-b")
	assertProblem(t, rec, http.StatusForbidden)
	rec = denied.do(t, "POST", "/v1/runtime-builds/unknown/cancel", userToken, "", "")
	assertProblem(t, rec, http.StatusForbidden)
	// Pin retry and read routes enforce the same allow-list.
	rec = denied.do(t, "POST", "/v1/runtime-builds/unknown/pin", userToken, "", "")
	assertProblem(t, rec, http.StatusForbidden)
	rec = denied.do(t, "GET", "/v1/runtime-builds/unknown", userToken, "", "")
	assertProblem(t, rec, http.StatusForbidden)
	rec = denied.do(t, "GET", "/v1/runtime-builds", userToken, "", "")
	assertProblem(t, rec, http.StatusForbidden)

	// An empty list fails closed outside the dev bearer. The identity verifier
	// presents a real principal, so even an empty allow-list refuses it.
	closed, _ := newRuntimeBuildHarness(t, nil)
	rec = closed.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-c")
	assertProblem(t, rec, http.StatusForbidden)
}

func TestRuntimeBuildGetListFiltersAndCursor(t *testing.T) {
	h, _ := newRuntimeBuildHarness(t, []string{"*"})
	first := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-1")
	if first.Code != http.StatusAccepted {
		t.Fatalf("create status = %d: %s", first.Code, first.Body.String())
	}
	id := decode(t, first)["id"].(string)
	second := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("other"), "idem-2")
	if second.Code != http.StatusAccepted {
		t.Fatalf("second create status = %d: %s", second.Code, second.Body.String())
	}

	rec := h.do(t, "GET", "/v1/runtime-builds/"+id, userToken, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d: %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["id"] != id {
		t.Fatalf("get returned wrong build")
	}
	notFound := h.do(t, "GET", "/v1/runtime-builds/rb_missing", userToken, "", "")
	assertProblem(t, notFound, http.StatusNotFound)

	list := h.do(t, "GET", "/v1/runtime-builds?runtime=workbench&status=queued&limit=10", userToken, "", "")
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", list.Code, list.Body.String())
	}
	var body struct {
		Items      []runtimebuild.Build `json:"items"`
		NextCursor string               `json:"next_cursor"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(body.Items) != 1 || body.Items[0].ID != id {
		t.Fatalf("filtered items = %+v", body.Items)
	}

	paged := h.do(t, "GET", "/v1/runtime-builds?limit=1", userToken, "", "")
	if paged.Code != http.StatusOK {
		t.Fatalf("paged status = %d: %s", paged.Code, paged.Body.String())
	}
	var page struct {
		Items      []runtimebuild.Build `json:"items"`
		NextCursor string               `json:"next_cursor"`
	}
	if err := json.Unmarshal(paged.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("page = %+v, want one item and a cursor", page)
	}
	next := h.do(t, "GET", "/v1/runtime-builds?limit=1&cursor="+page.NextCursor, userToken, "", "")
	if next.Code != http.StatusOK {
		t.Fatalf("next page status = %d: %s", next.Code, next.Body.String())
	}
	if len(decode(t, next)["items"].([]any)) != 1 {
		t.Fatalf("next page items = %s", next.Body.String())
	}
	badCursor := h.do(t, "GET", "/v1/runtime-builds?cursor=not-a-cursor", userToken, "", "")
	assertProblem(t, badCursor, http.StatusUnprocessableEntity)
	badLimit := h.do(t, "GET", "/v1/runtime-builds?limit=zero", userToken, "", "")
	assertProblem(t, badLimit, http.StatusUnprocessableEntity)
}

func TestRuntimeBuildCancelPinAndInternalRoutes(t *testing.T) {
	h, _ := newRuntimeBuildHarness(t, []string{"*"})
	created := h.do(t, "POST", "/v1/runtime-builds", userToken, validRuntimeBuildBody("workbench"), "idem-1")
	if created.Code != http.StatusAccepted {
		t.Fatalf("create status = %d: %s", created.Code, created.Body.String())
	}
	id := decode(t, created)["id"].(string)

	// Pin retry on a queued build is a conflict, not a rebuild.
	pin := h.do(t, "POST", "/v1/runtime-builds/"+id+"/pin", userToken, "", "")
	assertProblem(t, pin, http.StatusConflict)

	cancel := h.do(t, "POST", "/v1/runtime-builds/"+id+"/cancel", userToken, "", "")
	if cancel.Code != http.StatusOK {
		t.Fatalf("cancel status = %d: %s", cancel.Code, cancel.Body.String())
	}
	if decode(t, cancel)["status"] != runtimebuild.StatusCanceled {
		t.Fatalf("cancel body = %s", cancel.Body.String())
	}
	again := h.do(t, "POST", "/v1/runtime-builds/"+id+"/cancel", userToken, "", "")
	assertProblem(t, again, http.StatusConflict)
	missing := h.do(t, "POST", "/v1/runtime-builds/rb_missing/cancel", userToken, "", "")
	assertProblem(t, missing, http.StatusNotFound)

	// Internal routes reject the user bearer and accept the internal token.
	base := h.do(t, "POST", "/v1/internal/runtime-builds/base-updates", userToken, `{"dry_run":true}`, "")
	if base.Code != http.StatusUnauthorized {
		t.Fatalf("base update with user token = %d, want 401", base.Code)
	}
	base = h.do(t, "POST", "/v1/internal/runtime-builds/base-updates", internalToken, `{"dry_run":true}`, "")
	if base.Code != http.StatusOK {
		t.Fatalf("base update status = %d: %s", base.Code, base.Body.String())
	}
	if decode(t, base)["changed"] != true {
		t.Fatalf("base update body = %s", base.Body.String())
	}
	poll := h.do(t, "POST", "/v1/internal/runtime-builds/rb_missing/poll", internalToken, "", "")
	assertProblem(t, poll, http.StatusNotFound)
}

func TestRuntimeBuildDisabledServiceReturns503(t *testing.T) {
	const disabledMessage = "runtime builder is not enabled in this deployment"
	for _, tc := range []struct {
		name string
		h    *harness
	}{
		{"nil service", newHarness(t)},
		{"disabled non-nil service", func() *harness {
			cfg := testRuntimeBuildConfig([]string{"*"})
			cfg.Enabled = false
			h, _ := newRuntimeBuildHarnessWithConfig(t, cfg)
			return h
		}()},
		{"provider none effective disabled", func() *harness {
			cfg := testRuntimeBuildConfig([]string{"*"})
			cfg.Enabled = true
			cfg.Provider = runtimebuild.ProviderNone
			h, _ := newRuntimeBuildHarnessWithConfig(t, cfg)
			return h
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.h
			for _, route := range []struct {
				method string
				path   string
			}{
				{"POST", "/v1/runtime-builds"},
				{"GET", "/v1/runtime-builds"},
				{"GET", "/v1/runtime-builds/rb_x"},
				{"POST", "/v1/runtime-builds/rb_x/cancel"},
				{"POST", "/v1/runtime-builds/rb_x/pin"},
				{"POST", "/v1/internal/runtime-builds/base-updates"},
				{"POST", "/v1/internal/runtime-builds/rb_x/poll"},
			} {
				token := userToken
				if strings.HasPrefix(route.path, "/v1/internal/") {
					token = internalToken
				}
				rec := h.do(t, route.method, route.path, token, "", "idem")
				assertProblem(t, rec, http.StatusServiceUnavailable)
				body := decode(t, rec)
				if body["detail"] != disabledMessage {
					t.Fatalf("%s %s detail = %v, want %q; body %s", route.method, route.path, body["detail"], disabledMessage, rec.Body.String())
				}
				if body["status"] != float64(http.StatusServiceUnavailable) {
					t.Fatalf("%s %s problem status = %v; body %s", route.method, route.path, body["status"], rec.Body.String())
				}
				if _, hasTitle := body["title"]; !hasTitle {
					t.Fatalf("%s %s problem has no title: %s", route.method, route.path, rec.Body.String())
				}
			}

			// Authentication still runs before the disabled-route check.
			for _, path := range []string{"/v1/runtime-builds", "/v1/runtime-builds/rb_x"} {
				rec := h.do(t, "GET", path, "", "", "")
				assertProblem(t, rec, http.StatusUnauthorized)
			}
			createUnauth := h.do(t, "POST", "/v1/runtime-builds", "", validRuntimeBuildBody("workbench"), "idem")
			assertProblem(t, createUnauth, http.StatusUnauthorized)
			for _, route := range []struct {
				method string
				path   string
			}{
				{"POST", "/v1/internal/runtime-builds/base-updates"},
				{"POST", "/v1/internal/runtime-builds/rb_x/poll"},
			} {
				rec := h.do(t, route.method, route.path, userToken, "", "")
				assertProblem(t, rec, http.StatusUnauthorized)
				rec = h.do(t, route.method, route.path, "", "", "")
				assertProblem(t, rec, http.StatusUnauthorized)
			}
		})
	}
}

func TestRuntimeBuildInternalPollRequiresWorkerProcess(t *testing.T) {
	h, svc := newRuntimeBuildHarness(t, []string{"*"})
	svc.Worker = false
	rec := h.do(t, "POST", "/v1/internal/runtime-builds/rb_missing/poll", internalToken, "", "")
	assertProblem(t, rec, http.StatusServiceUnavailable)
}

// Ensure the test verifier satisfies the same seam requireAuth uses.
var _ auth.IdentityVerifier = runtimeIdentityVerifier{}
