package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/sandbox"
)

func verifyInput() Input {
	in := testInputWithRef()
	in.Agent = "verifier"
	in.Model = "verify-model"
	in.Definition = runs.AgentConfig{
		Name: "verifier", Kind: "verify", Model: "verify-model", Image: "verify-image",
		Checks: []string{"make verify", "go test ./..."},
	}
	in.Repository = "agentarchdev/agentarch"
	in.TargetRunID = "target-run-1"
	in.TargetCommit = "abcdef0123456789abcdef0123456789abcdef01"
	in.TargetPullRequest = &runs.PullRequest{
		URL: "https://github.com/agentarchdev/agentarch/pull/42", Number: 42,
		BaseCommit: "b9880a6f97a51840d6abb0168eea31af35c0dc84",
		HeadCommit: in.TargetCommit,
	}
	in.Board = &runs.BoardConfig{
		Provider: "github", ProjectNumber: "7", SuccessColumn: "Review", FailureColumn: "Development",
	}
	in.Compute = "ephemeral"
	return in
}

func seedTargetRun(t *testing.T, env *testEnv) {
	t.Helper()
	_, err := env.store.Create(context.Background(), runs.Run{
		ID: "target-run-1", WorkspaceID: "ws-1", Status: runs.StatusSucceeded,
		Model: "implementer-model",
		Definition: runs.AgentConfig{
			Name: "coder", Kind: "coding", Model: "implementer-model", Image: "implementer-image",
		},
	}, "idem-target", "hash-target", func(context.Context) (string, error) { return "sk-target", nil })
	if err != nil {
		t.Fatalf("seed target run: %v", err)
	}
}

func framedVerifyLog(lines ...string) string {
	framed := append([]string{"agentarch-run: markers-begin test-nonce"}, lines...)
	framed = append(framed, "agentarch-run: markers-end test-nonce")
	return strings.Join(framed, "\n")
}

func TestVerifyRunPassRecordsVerificationAndHandsOffSuccess(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-pass",
		`agentarch-run: verification-findings {"issues":[],"review":"looks correct"}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result verification passed at abcdef0123456789abcdef0123456789abcdef01",
	)}}
	decisions := &workflowDecisions{}
	env.activities.Decisions = decisions
	fake := withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; error %v", view.Run.Status, view.Run.Error)
	}
	if view.Run.Verification == nil || view.Run.Verification.Result != "pass" ||
		!strings.Contains(string(view.Run.Verification.Findings), "looks correct") {
		t.Fatalf("verification = %+v", view.Run.Verification)
	}
	creates := env.runtime.createRequests()
	if len(creates) != 1 {
		t.Fatalf("runtime create calls = %d, want 1", len(creates))
	}
	req := creates[0]
	if req.Kind != "verify" || req.GitToken != "ghs_verify_read" || req.Repository != "agentarchdev/agentarch" ||
		req.TargetRunID != "target-run-1" || req.TargetCommit != "abcdef0123456789abcdef0123456789abcdef01" ||
		req.TargetPRURL != "https://github.com/agentarchdev/agentarch/pull/42" || req.TargetPRNumber != 42 ||
		req.TargetBaseCommit != "b9880a6f97a51840d6abb0168eea31af35c0dc84" ||
		len(req.Checks) != 2 || req.Checks[0] != "make verify" || req.Checks[1] != "go test ./..." {
		t.Fatalf("verify run request = %+v", req)
	}
	if len(req.Lessons) != 0 {
		t.Fatalf("verify run lessons = %+v, want none", req.Lessons)
	}
	tokens := env.activities.GitTokens.(*fakeGitTokens)
	if tokens.readOnly != 1 || tokens.tokens != 0 {
		t.Fatalf("git token calls = readOnly %d coding %d, want only a read-only token", tokens.readOnly, tokens.tokens)
	}
	if tokens.readGot != [2]string{"ws-1", "agentarchdev/agentarch"} {
		t.Fatalf("read-only token scope = %v, want the run workspace and repository", tokens.readGot)
	}

	// The ledger entry names both identities and the exact checked commit.
	var entry *ledger.Entry
	for i := range decisions.entries {
		if decisions.entries[i].Kind == "verification_recorded" {
			entry = &decisions.entries[i]
		}
	}
	if entry == nil {
		t.Fatalf("ledger entries = %+v, want verification_recorded", decisions.entries)
	}
	if entry.ID != "verification:"+testRunID || entry.SourceRunID != "target-run-1" || entry.RunID != testRunID {
		t.Fatalf("verification entry = %+v", entry)
	}
	if entry.OccurredAt.IsZero() {
		t.Fatalf("verification entry occurred_at is zero, want the workflow's deterministic time")
	}
	outcome, _ := entry.Outcome.(map[string]any)
	if outcome["target_commit"] != "abcdef0123456789abcdef0123456789abcdef01" ||
		outcome["implementer_model"] != "implementer-model" ||
		outcome["implementer_image"] != "implementer-image" ||
		outcome["verifier_model"] != "verify-model" ||
		outcome["verifier_image"] != "verify-image" ||
		outcome["verifier_agent"] != "verifier" || outcome["result"] != "pass" {
		t.Fatalf("verification outcome = %+v", outcome)
	}
	if _, ok := outcome["findings"]; !ok {
		t.Fatalf("verification outcome has no findings: %+v", outcome)
	}

	calls := fake.requests()
	if len(calls) != 1 {
		t.Fatalf("handoff calls = %d, want 1", len(calls))
	}
	handoffReq := calls[0]
	if handoffReq.Status != "succeeded" || handoffReq.Verification == nil || handoffReq.Verification.Result != "pass" ||
		handoffReq.VerifierAgent != "verifier" || handoffReq.VerifierModel != "verify-model" ||
		handoffReq.VerifierImage != "verify-image" || handoffReq.TargetRunID != "target-run-1" ||
		handoffReq.TargetCommit != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("handoff request = %+v", handoffReq)
	}
	if handoffReq.Mapping == nil || handoffReq.Mapping.SuccessColumn != "Review" || handoffReq.Mapping.FailureColumn != "Development" {
		t.Fatalf("handoff mapping = %+v", handoffReq.Mapping)
	}
}

func TestVerifyRunRejectsMismatchedHeadCommit(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-pass",
		`agentarch-run: verification-findings {"issues":[],"review":"looks correct"}`,
		"agentarch-run: head-commit 1111111111111111111111111111111111111111",
		"agentarch-run: result verification passed at 1111111111111111111111111111111111111111",
	)}}
	env.activities.Decisions = &workflowDecisions{}
	fake := withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed || view.Run.Error == nil ||
		!strings.Contains(*view.Run.Error, "does not match target commit") ||
		!strings.Contains(*view.Run.Error, "verification failed") {
		t.Fatalf("status = %q error = %v, want mismatched commit verification failure", view.Run.Status, view.Run.Error)
	}
	if view.Run.Verification == nil || view.Run.Verification.Result != "fail" ||
		!strings.Contains(string(view.Run.Verification.Findings), "does not match target commit") {
		t.Fatalf("verification = %+v, want fail with the mismatch issue", view.Run.Verification)
	}
	if calls := fake.requests(); len(calls) != 1 || calls[0].Status != "failed" {
		t.Fatalf("handoff calls = %+v, want one failed handoff", calls)
	}
}

func TestVerifyRunRejectsUnframedMarkers(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: verification-pass",
		`agentarch-run: verification-findings {"issues":[],"review":"looks correct"}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
	}, "\n")}}
	env.activities.Decisions = &workflowDecisions{}
	withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed || view.Run.Error == nil ||
		!strings.Contains(*view.Run.Error, "verification markers are not framed") {
		t.Fatalf("status = %q error = %v, want unframed marker rejection", view.Run.Status, view.Run.Error)
	}
	if view.Run.Verification == nil || view.Run.Verification.Result != "fail" {
		t.Fatalf("verification = %+v, want fail", view.Run.Verification)
	}
}

func TestVerifyRunRejectsPassWithoutModelReview(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-pass",
		`agentarch-run: verification-findings {"issues":[]}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
	)}}
	env.activities.Decisions = &workflowDecisions{}
	withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed || view.Run.Error == nil ||
		!strings.Contains(*view.Run.Error, "verification model review is missing from findings") {
		t.Fatalf("status = %q error = %v, want missing model review rejection", view.Run.Status, view.Run.Error)
	}
	if view.Run.Verification == nil || view.Run.Verification.Result != "fail" {
		t.Fatalf("verification = %+v, want fail", view.Run.Verification)
	}
}

func TestVerifyRunFailureHandsOffFailure(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-fail",
		`agentarch-run: verification-findings {"issues":["test failed"]}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result verification failed at abcdef0123456789abcdef0123456789abcdef01",
	)}}
	decisions := &workflowDecisions{}
	env.activities.Decisions = decisions
	fake := withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil || !strings.Contains(*view.Run.Error, "verification failed") {
		t.Fatalf("error = %v, want verification failed", view.Run.Error)
	}
	if view.Run.Verification == nil || view.Run.Verification.Result != "fail" {
		t.Fatalf("verification = %+v, want fail", view.Run.Verification)
	}
	calls := fake.requests()
	if len(calls) != 1 || calls[0].Status != "failed" || calls[0].Verification == nil || calls[0].Verification.Result != "fail" {
		t.Fatalf("handoff calls = %+v, want one failed handoff with findings", calls)
	}
	if calls[0].Mapping == nil || calls[0].Mapping.SuccessColumn != "Review" || calls[0].Mapping.FailureColumn != "Development" {
		t.Fatalf("handoff mapping = %+v, want the pinned stage destinations", calls[0].Mapping)
	}
}

func TestVerifyRunFailureOnFailedPodStillNamesVerificationFailure(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunFailed)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-fail",
		`agentarch-run: verification-findings {"issues":["test failed"]}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result verification failed at abcdef0123456789abcdef0123456789abcdef01",
	)}}
	fake := withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil || !strings.Contains(*view.Run.Error, "verification failed") {
		t.Fatalf("error = %v, want verification failed", view.Run.Error)
	}
	if len(fake.requests()) != 1 || fake.requests()[0].Status != "failed" {
		t.Fatalf("handoff = %+v, want failed", fake.requests())
	}
}

func TestVerifyRunMissingMarkersFails(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: "agentarch-run: result nothing structured"}}
	fake := withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed || view.Run.Error == nil ||
		!strings.Contains(*view.Run.Error, "verification result missing") {
		t.Fatalf("status = %q error = %v, want missing verification failure", view.Run.Status, view.Run.Error)
	}
	if len(fake.requests()) != 1 || fake.requests()[0].Status != "failed" {
		t.Fatalf("handoff = %+v, want failed", fake.requests())
	}
}

func TestCodingRunStillParsesHeadCommitWithoutVerificationMarkers(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	env.activities.Cards = &fakeCardReader{card: Card{Body: "do the work"}}
	env.activities.GitTokens = &fakeGitTokens{token: "ghs_coding"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: strings.Join([]string{
		"agentarch-run: branch agentarch/run-" + testRunID,
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/9",
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result opened",
	}, "\n")}}
	withHandoff(env, nil)

	view, err := env.executeInput(t, codingInput(), func(env *testsuite.TestWorkflowEnvironment) {
		signalApproval(env, ApprovalSignal{Decision: runs.ApprovalApprove})
	})
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded; error %v", view.Run.Status, view.Run.Error)
	}
	if view.Run.PullRequest == nil || view.Run.PullRequest.HeadCommit != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("pull request = %+v, want head commit parsed", view.Run.PullRequest)
	}
	if view.Run.Verification != nil {
		t.Fatalf("coding run verification = %+v, want none", view.Run.Verification)
	}
}

func TestVerifyInputFromRequestCarriesTargetsAndCompute(t *testing.T) {
	in := InputFromRequest(runs.StartRequest{
		Run: runs.Run{
			ID: testRunID, WorkspaceID: "ws-1", ProjectID: "proj-1", SpecID: "spec-1",
			Agent: "verifier", Model: "verify-model", Compute: "ephemeral",
			TargetRunID: "target-run-1", TargetCommit: "abc123",
			TargetPullRequest: &runs.PullRequest{URL: "https://example.test/pr/1", Number: 1},
			Definition: runs.AgentConfig{
				Name: "verifier", Kind: "verify", Checks: []string{"go test ./..."},
			},
		},
		Namespace: "control-plane", Timeout: time.Minute,
	})
	if in.Compute != "ephemeral" || in.TargetRunID != "target-run-1" || in.TargetCommit != "abc123" ||
		in.TargetPullRequest == nil || in.TargetPullRequest.URL != "https://example.test/pr/1" ||
		len(in.Definition.Checks) != 1 || in.Definition.Checks[0] != "go test ./..." {
		t.Fatalf("input = %+v", in)
	}
}

// A verification decision that cannot be appended must fail the run rather
// than report succeeded with no durable decision entry.
func TestVerifyRunFailsWhenVerificationDecisionCannotBeRecorded(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-pass",
		`agentarch-run: verification-findings {"issues":[],"review":"looks correct"}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result verification passed at abcdef0123456789abcdef0123456789abcdef01",
	)}}
	decisions := &workflowDecisions{err: errors.New("ledger unavailable")}
	env.activities.Decisions = decisions
	withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed when the verification decision was not recorded", view.Run.Status)
	}
	if view.Run.Error == nil || !strings.Contains(*view.Run.Error, "verification decision could not be recorded") {
		t.Fatalf("error = %v, want the decision failure named", view.Run.Error)
	}
	if decisions.calls == 0 {
		t.Fatal("RecordVerification was never attempted")
	}
}

// A failed verification whose ledger write also fails keeps both facts in the
// run error instead of letting "verification failed" hide the missing record.
func TestVerifyRunFailureKeepsVerificationDecisionError(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-fail",
		`agentarch-run: verification-findings {"issues":["test failed"]}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result verification failed at abcdef0123456789abcdef0123456789abcdef01",
	)}}
	decisions := &workflowDecisions{err: errors.New("ledger unavailable")}
	env.activities.Decisions = decisions
	withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if view.Run.Error == nil ||
		!strings.Contains(*view.Run.Error, "verification decision could not be recorded") ||
		!strings.Contains(*view.Run.Error, "verification failed") {
		t.Fatalf("error = %v, want both the decision failure and verification failure", view.Run.Error)
	}
	if decisions.calls == 0 {
		t.Fatal("RecordVerification was never attempted")
	}
}

type captureVerifyRejections struct {
	signals []rejection.Signal
}

func (c *captureVerifyRejections) RecordSignal(_ context.Context, signal rejection.Signal) (bool, error) {
	c.signals = append(c.signals, signal)
	return true, nil
}

type captureVerifyLessons struct {
	ids []string
}

func (c *captureVerifyLessons) StartLesson(_ context.Context, rejectionID string) error {
	c.ids = append(c.ids, rejectionID)
	return nil
}

func TestVerifyFailureRecordsRejectionSignalAndStartsLesson(t *testing.T) {
	env := newTestEnv(t, sandbox.RunPending, sandbox.RunRunning, sandbox.RunSucceeded)
	seedTargetRun(t, env)
	env.activities.GitTokens = &fakeGitTokens{readToken: "ghs_verify_read"}
	env.activities.Logs = &fakeLogs{tail: handoff.LogChunk{Text: framedVerifyLog(
		"agentarch-run: verification-fail",
		`agentarch-run: verification-findings {"issues":["test failed"],"review":"handle the nil case"}`,
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result verification failed at abcdef0123456789abcdef0123456789abcdef01",
	)}}
	env.activities.Decisions = &workflowDecisions{}
	rejections := &captureVerifyRejections{}
	lessons := &captureVerifyLessons{}
	env.activities.Rejections = rejections
	env.activities.LessonStarter = lessons
	withHandoff(env, nil)

	view, err := env.executeInput(t, verifyInput(), nil)
	if err != nil {
		t.Fatalf("workflow error = %v", err)
	}
	if view.Run.Status != runs.StatusFailed {
		t.Fatalf("status = %q, want failed", view.Run.Status)
	}
	if len(rejections.signals) != 1 {
		t.Fatalf("signals = %+v, want one verify failure", rejections.signals)
	}
	signal := rejections.signals[0]
	if signal.Source != rejection.SourceVerify || signal.Disposition != rejection.DispositionVerifyFailed ||
		signal.RunID != "target-run-1" || signal.Workspace != "ws-1" ||
		signal.Repository != "agentarchdev/agentarch" || signal.PullRequest != 42 ||
		signal.Reviewer != "verifier" || !strings.Contains(signal.Reason, "test failed") {
		t.Fatalf("signal = %+v, want verify failure for the target implementation run", signal)
	}
	if len(lessons.ids) != 1 || lessons.ids[0] != signal.RejectionID {
		t.Fatalf("lesson starts = %v, want [%s]", lessons.ids, signal.RejectionID)
	}
}
