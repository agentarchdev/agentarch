package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestWriteResultMarkersFramesTheBlockWithAFreshNonce(t *testing.T) {
	result := Result{
		Summary:        "opened a draft pull request",
		Stopped:        "no_change",
		PullRequestURL: "https://github.com/agentarchdev/agentarch/pull/42",
		Branch:         "agentarch/run-run-1",
		BaseCommit:     "0123456789abcdef0123456789abcdef01234567",
		HeadCommit:     "abcdef0123456789abcdef0123456789abcdef01",
		Lessons:        []string{"L-01J9Z6K3Q8"},
	}
	var first bytes.Buffer
	writeResultMarkers(&first, result)
	lines := strings.Split(strings.TrimSuffix(first.String(), "\n"), "\n")
	if len(lines) < 4 {
		t.Fatalf("markers = %q, want a framed block", first.String())
	}
	beginNonce, ok := strings.CutPrefix(lines[0], MarkerBeginPrefix)
	if !ok || len(beginNonce) != 32 {
		t.Fatalf("begin line = %q, want %q followed by a 32-char hex nonce", lines[0], MarkerBeginPrefix)
	}
	endNonce, ok := strings.CutPrefix(lines[len(lines)-1], MarkerEndPrefix)
	if !ok || endNonce != beginNonce {
		t.Fatalf("end line = %q, want %q with nonce %q", lines[len(lines)-1], MarkerEndPrefix, beginNonce)
	}
	body := strings.Join(lines[1:len(lines)-1], "\n")
	for _, want := range []string{
		ResultPrefix + result.Summary,
		StoppedPrefix + result.Stopped,
		PullRequestPrefix + result.PullRequestURL,
		BranchPrefix + result.Branch,
		BaseCommitPrefix + result.BaseCommit,
		HeadCommitPrefix + result.HeadCommit,
		LessonsPrefix + "L-01J9Z6K3Q8",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("markers body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, MarkerBeginPrefix) || strings.Contains(body, MarkerEndPrefix) {
		t.Fatalf("markers body nests a frame:\n%s", body)
	}

	var second bytes.Buffer
	writeResultMarkers(&second, result)
	secondLines := strings.Split(strings.TrimSuffix(second.String(), "\n"), "\n")
	secondNonce, _ := strings.CutPrefix(secondLines[0], MarkerBeginPrefix)
	if secondNonce == beginNonce {
		t.Fatalf("two marker blocks reused nonce %q, want a fresh nonce each time", beginNonce)
	}
}
