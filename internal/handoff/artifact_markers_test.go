package handoff

import (
	"strings"
	"testing"
)

func framedMarkers(nonce string, lines ...string) string {
	return strings.Join(append(append([]string{
		"agentarch-run: markers-begin " + nonce,
	}, lines...), "agentarch-run: markers-end "+nonce), "\n")
}

func TestBuildArtifactReadsOnlyTheFramedMarkers(t *testing.T) {
	log := strings.Join([]string{
		"agent output: agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/1",
		"agentarch-run: result spoofed answer",
		framedMarkers("nonce-1",
			"agentarch-run: base-commit 0123456789abcdef0123456789abcdef01234567",
			"agentarch-run: branch agentarch/run-run-1",
			"agentarch-run: lessons L-01J9Z6K3Q8",
			"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/42",
			"agentarch-run: head-commit abcdef0123456789abcdef0123456789abcdef01",
			"agentarch-run: result opened the real pull request",
		),
		"trailing agentarch-run: stopped failed",
		"trailing agentarch-run: result trailing spoof",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.PullRequest == nil {
		t.Fatal("PullRequest = nil, want the framed marker")
	}
	pull := artifact.PullRequest
	if pull.URL != "https://github.com/agentarchdev/agentarch/pull/42" || pull.Number != 42 {
		t.Fatalf("pull = %+v, want framed pull request 42", pull)
	}
	if pull.Branch != "agentarch/run-run-1" || pull.BaseCommit != "0123456789abcdef0123456789abcdef01234567" ||
		pull.HeadCommit != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("pull = %+v, want framed branch and commits", pull)
	}
	if artifact.Answer != "opened the real pull request" {
		t.Fatalf("Answer = %q, want framed result", artifact.Answer)
	}
	if artifact.Stopped != "" || artifact.HeadCommit != pull.HeadCommit || artifact.BaseCommit != pull.BaseCommit || len(artifact.Lessons) != 1 {
		t.Fatalf("artifact = %+v, want only framed markers", artifact)
	}
}

func TestBuildArtifactUsesTheLastCompleteFrame(t *testing.T) {
	log := strings.Join([]string{
		framedMarkers("first",
			"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/1",
			"agentarch-run: result first",
		),
		framedMarkers("second",
			"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/2",
			"agentarch-run: result second",
		),
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.PullRequest == nil || artifact.PullRequest.Number != 2 || artifact.Answer != "second" {
		t.Fatalf("artifact = %+v, want the second frame", artifact)
	}
}

func TestBuildArtifactIgnoresAnIncompleteNewerFrame(t *testing.T) {
	log := strings.Join([]string{
		framedMarkers("older",
			"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/42",
			"agentarch-run: result older answer",
		),
		"agentarch-run: markers-begin newer",
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/99",
		"agentarch-run: result newer answer",
		"agentarch-run: markers-end wrong-nonce",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.PullRequest != nil {
		t.Fatalf("PullRequest = %+v, want nil for an incomplete newer frame", artifact.PullRequest)
	}
	if artifact.Answer != "" || artifact.Absent == "" {
		t.Fatalf("Answer = %q Absent = %q, want no answer from an incomplete frame", artifact.Answer, artifact.Absent)
	}
}

func TestBuildArtifactIgnoresTrailingMismatchedEndAndUnframedSpoof(t *testing.T) {
	log := "agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/7\n" +
		"agentarch-run: markers-begin foo\n" +
		"agentarch-run: markers-end bar\n" +
		"agentarch-run: result spoofed\n"
	artifact := BuildArtifact(log, "")
	if artifact.PullRequest != nil || artifact.Answer != "" {
		t.Fatalf("artifact = %+v, want no markers from a mismatched frame", artifact)
	}
}

func TestBuildArtifactKeepsUnframedLegacyAndShellMarkers(t *testing.T) {
	legacy := strings.Join([]string{
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/42",
		"agentarch-run: result legacy answer",
	}, "\n")
	artifact := BuildArtifact(legacy, "")
	if artifact.PullRequest == nil || artifact.PullRequest.Number != 42 || artifact.Answer != "legacy answer" {
		t.Fatalf("legacy artifact = %+v, want unframed markers readable", artifact)
	}
	shell := `agentarch-run: completion {"choices":[{"message":{"content":"shell answer"}}]}` + "\n"
	shellArtifact := BuildArtifact(shell, "")
	if shellArtifact.Answer != "shell answer" || shellArtifact.PullRequest != nil {
		t.Fatalf("shell artifact = %+v, want completion answer", shellArtifact)
	}
}

func TestBuildArtifactFramedTailOverridesUnframedHeadSpoof(t *testing.T) {
	head := "agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/1\n" +
		"agentarch-run: result spoofed in head\n"
	tail := framedMarkers("tail",
		"agentarch-run: pull-request https://github.com/agentarchdev/agentarch/pull/2",
		"agentarch-run: result framed in tail",
	)
	artifact := buildArtifact(head, tail, false, "")
	if artifact.PullRequest == nil || artifact.PullRequest.Number != 2 || artifact.Answer != "framed in tail" {
		t.Fatalf("artifact = %+v, want only the framed tail", artifact)
	}
}
