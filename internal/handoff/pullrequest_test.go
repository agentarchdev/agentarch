package handoff

import (
	"strings"
	"testing"
)

func TestBuildArtifactReadsThePullRequestMarkers(t *testing.T) {
	log := strings.Join([]string{
		"agentarch-run: base-commit 0123456789abcdef0123456789abcdef01234567",
		"working",
		"agentarch-run: branch agentarch/run-run-1",
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/42",
		"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
		"agentarch-run: result Opened a draft pull request.",
	}, "\n")

	artifact := BuildArtifact(log, "")
	if artifact.PullRequest == nil {
		t.Fatalf("artifact.PullRequest = nil, want the marker")
	}
	pull := artifact.PullRequest
	if pull.URL != "https://github.com/agentarchdev/agentarch/pull/42" {
		t.Fatalf("URL = %q", pull.URL)
	}
	if pull.Number != 42 {
		t.Fatalf("Number = %d, want 42", pull.Number)
	}
	if pull.Branch != "agentarch/run-run-1" {
		t.Fatalf("Branch = %q", pull.Branch)
	}
	if pull.BaseCommit != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("BaseCommit = %q", pull.BaseCommit)
	}
	if pull.HeadCommit != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("HeadCommit = %q", pull.HeadCommit)
	}
	if artifact.Answer != "Opened a draft pull request." {
		t.Fatalf("Answer = %q, want the result line", artifact.Answer)
	}
}

// The result marker is the coding wrapper's own line; a log that also carries
// a legacy completion must be read as the wrapper wrote it.
func TestBuildArtifactPrefersResultOverCompletion(t *testing.T) {
	log := "agentarch-run: completion {\"stub\":true}\nagentarch-run: result the real answer\n"
	artifact := BuildArtifact(log, "")
	if artifact.Answer != "the real answer" {
		t.Fatalf("Answer = %q, want the result line", artifact.Answer)
	}
}

func TestBuildArtifactWithoutAPullRequest(t *testing.T) {
	artifact := BuildArtifact("agentarch-run: result nothing to do\n", "")
	if artifact.PullRequest != nil {
		t.Fatalf("artifact.PullRequest = %+v, want nil", artifact.PullRequest)
	}
}

func TestBodyNamesThePullRequest(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "succeeded",
		Coding:      true,
		Artifact:    Artifact{Answer: "done"},
		PullRequest: &PullRequest{URL: "https://github.com/agentarchdev/agentarch/pull/42"},
	})
	if !strings.Contains(body, "- Pull request: <https://github.com/agentarchdev/agentarch/pull/42>") {
		t.Fatalf("Body() = %q, want the pull request line", body)
	}
}

func TestBodySaysACodingRunProducedNoPullRequest(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "succeeded",
		Coding:      true,
		Artifact:    Artifact{Absent: "the completion was not found in the run pod's log"},
	})
	if !strings.Contains(body, "- Output: not attached (the run produced no pull request)") {
		t.Fatalf("Body() = %q, want the coding reason", body)
	}
}

// A shell run keeps the generic reason: it never promised a pull request.
func TestBodyKeepsTheGenericReasonForAShellRun(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "succeeded",
		Artifact:    Artifact{Absent: "the completion was not found in the run pod's log"},
	})
	if !strings.Contains(body, "the completion was not found in the run pod's log") {
		t.Fatalf("Body() = %q, want the artifact reason", body)
	}
	if strings.Contains(body, "produced no pull request") {
		t.Fatalf("Body() = %q, want no coding wording for a shell run", body)
	}
}

// A log without the head-commit marker leaves HeadCommit empty: the agent
// records no commit it did not see printed.
func TestBuildArtifactWithoutHeadCommitDoesNotFabricateOne(t *testing.T) {
	log := strings.Join([]string{
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/43",
		"agentarch-run: result Opened a draft pull request.",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.PullRequest == nil {
		t.Fatal("artifact.PullRequest = nil")
	}
	if artifact.PullRequest.HeadCommit != "" {
		t.Fatalf("HeadCommit = %q, want empty", artifact.PullRequest.HeadCommit)
	}
}
