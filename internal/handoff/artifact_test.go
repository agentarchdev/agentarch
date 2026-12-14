package handoff

import (
	"net/url"
	"strings"
	"testing"
)

// assertGrafanaTraceURL checks the link opens Grafana Explore on the
// provisioned Tempo datasource in trace-by-id mode, which is not bounded by
// the Explore time range.
func assertGrafanaTraceURL(t *testing.T, got, base, traceID string) {
	t.Helper()
	prefix := base + "/explore?left="
	if !strings.HasPrefix(got, prefix) {
		t.Fatalf("TraceURL = %q, want prefix %q", got, prefix)
	}
	left, err := url.QueryUnescape(strings.TrimPrefix(got, prefix))
	if err != nil {
		t.Fatalf("TraceURL left state is not URL-encoded: %v", err)
	}
	for _, want := range []string{
		`"datasource":"tempo"`,
		`"queryType":"traceId"`,
		`"query":"` + traceID + `"`,
		`"from":"now-72h"`,
	} {
		if !strings.Contains(left, want) {
			t.Fatalf("TraceURL state = %q, want %q", left, want)
		}
	}
}

const stubLog = `agentarch-run: trace e01994ca4ecbe48460b72b371920cce1 span 389cbe726b684fe3
agentarch-run: calling http://agentgateway.agentgateway-system.svc/v1/chat/completions
agentarch-run: completion {"id":"a44ad560-3e0f-4068-98ba-c18db5435b6d","created":1797091162,"model":"deepseek-chat","object":"chat.completion","system_fingerprint":"bc19ba97cbe016479903222bb1578db6","choices":[{"finish_reason":"stop","index":0,"message":{"content":"agentarch is running locally","role":"assistant"},"provider_specific_fields":{},"logprobs":null}],"usage":{"completion_tokens":5,"prompt_tokens":13,"total_tokens":18,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":13}}
agentarch-run-completion: ok
agentarch-run-span: {"partialSuccess":{}}
`

func TestBuildArtifactTakesTheTraceFromTheHead(t *testing.T) {
	head := "agentarch-run: trace e01994ca4ecbe48460b72b371920cce1 span 389cbe726b684fe3\n"
	tail := `agentarch-run: completion {"choices":[{"message":{"content":"done"}}]}`
	artifact := buildArtifact(head, tail, false, "http://localhost:3000")
	assertGrafanaTraceURL(t, artifact.TraceURL, "http://localhost:3000", "e01994ca4ecbe48460b72b371920cce1")
	if artifact.TraceID != "e01994ca4ecbe48460b72b371920cce1" {
		t.Fatalf("TraceID = %q, want the id from the log", artifact.TraceID)
	}
	if artifact.Answer != "done" {
		t.Fatalf("Answer = %q, want done", artifact.Answer)
	}
}

func TestBuildArtifactReportsATruncatedTailWithoutACompletion(t *testing.T) {
	artifact := buildArtifact("", "tail without the marker", true, "http://localhost:3000")
	if !strings.Contains(artifact.Absent, "larger than the 1 MiB read bound") {
		t.Fatalf("Absent = %q, want the read bound named", artifact.Absent)
	}
	if strings.Contains(artifact.Absent, "completion was not found") {
		t.Fatalf("Absent = %q, want no claim that the completion is absent", artifact.Absent)
	}
}

func TestBuildArtifactFromTheStubLog(t *testing.T) {
	artifact := BuildArtifact(stubLog, "http://localhost:3000/")
	if artifact.Answer != "agentarch is running locally" {
		t.Fatalf("Answer = %q, want the completion content", artifact.Answer)
	}
	if artifact.Truncated {
		t.Fatal("Truncated = true, want false for a short answer")
	}
	want := "http://localhost:3000/explore?left="
	if !strings.HasPrefix(artifact.TraceURL, want) {
		t.Fatalf("TraceURL = %q, want prefix %q", artifact.TraceURL, want)
	}
	assertGrafanaTraceURL(t, artifact.TraceURL, "http://localhost:3000", "e01994ca4ecbe48460b72b371920cce1")
	if artifact.Absent != "" {
		t.Fatalf("Absent = %q, want empty", artifact.Absent)
	}
}

func TestBuildArtifactWithoutACompletionMarker(t *testing.T) {
	log := "agentarch-run: trace e01994ca4ecbe48460b72b371920cce1 span 389cbe726b684fe3\n" +
		"agentarch-run: calling http://gateway/chat/completions\n"
	artifact := BuildArtifact(log, "http://localhost:3000")
	if artifact.Answer != "" {
		t.Fatalf("Answer = %q, want none", artifact.Answer)
	}
	if !strings.Contains(artifact.Absent, "completion was not found") {
		t.Fatalf("Absent = %q, want the missing completion named", artifact.Absent)
	}
	if artifact.TraceURL == "" {
		t.Fatal("TraceURL is empty, want the link even without an answer")
	}
}

func TestBuildArtifactWithoutATrace(t *testing.T) {
	log := `agentarch-run: completion {"choices":[{"message":{"content":"done"}}]}`
	artifact := BuildArtifact(log, "http://localhost:3000")
	if artifact.TraceURL != "" {
		t.Fatalf("TraceURL = %q, want none without a trace line", artifact.TraceURL)
	}
	if artifact.Answer != "done" {
		t.Fatalf("Answer = %q, want done", artifact.Answer)
	}
}

func TestBuildArtifactOmitsTheTraceWithoutAGrafanaURL(t *testing.T) {
	artifact := BuildArtifact(stubLog, "")
	if artifact.TraceURL != "" {
		t.Fatalf("TraceURL = %q, want none without GRAFANA_URL", artifact.TraceURL)
	}
	if artifact.Answer == "" {
		t.Fatal("Answer is empty, want the completion")
	}
}

func TestBuildArtifactReportsAnEmptyLog(t *testing.T) {
	for _, log := range []string{"", " \n\t\n"} {
		artifact := BuildArtifact(log, "http://localhost:3000")
		if artifact.Answer != "" {
			t.Fatalf("Answer = %q, want none for %q", artifact.Answer, log)
		}
		if !strings.Contains(artifact.Absent, "log is empty") {
			t.Fatalf("Absent = %q, want the empty log named", artifact.Absent)
		}
	}
}

func TestBuildArtifactIgnoresAMalformedCompletion(t *testing.T) {
	log := "agentarch-run: completion {\"choices\": [not json}\n"
	artifact := BuildArtifact(log, "")
	if artifact.Answer != "" {
		t.Fatalf("Answer = %q, want none", artifact.Answer)
	}
	if !strings.Contains(artifact.Absent, "completion was not found") {
		t.Fatalf("Absent = %q, want the missing completion named", artifact.Absent)
	}
}

func TestBuildArtifactReportsAnEmptyCompletion(t *testing.T) {
	log := `agentarch-run: completion {"choices":[{"message":{"content":""}}]}`
	artifact := BuildArtifact(log, "")
	if !strings.Contains(artifact.Absent, "completion in the run pod's log was empty") {
		t.Fatalf("Absent = %q, want the empty completion named", artifact.Absent)
	}
}

func TestTruncateAnswerKeepsTheCapAndMarker(t *testing.T) {
	answer := strings.Repeat("a", MaxArtifactAnswerRunes+25)
	got, truncated := truncateAnswer(answer)
	if !truncated {
		t.Fatal("truncateAnswer() = false, want true")
	}
	if !strings.HasSuffix(got, truncationNote) {
		t.Fatalf("answer does not end with the truncation note: %q", got)
	}
	body := strings.TrimSuffix(got, "\n\n"+truncationNote)
	if runes := []rune(body); len(runes) != MaxArtifactAnswerRunes {
		t.Fatalf("truncated body = %d runes, want %d", len(runes), MaxArtifactAnswerRunes)
	}
}

func TestTruncateAnswerDoesNotSplitAMultiByteCharacter(t *testing.T) {
	answer := strings.Repeat("é", MaxArtifactAnswerRunes+1)
	got, truncated := truncateAnswer(answer)
	if !truncated {
		t.Fatal("truncateAnswer() = false, want true")
	}
	if !strings.HasPrefix(got, strings.Repeat("é", MaxArtifactAnswerRunes)) {
		t.Fatal("truncated answer split or dropped a multi-byte character")
	}
	if strings.ContainsRune(got, '\uFFFD') {
		t.Fatal("truncated answer contains a replacement character")
	}
}

func TestFenceForModelBackticks(t *testing.T) {
	if got := fenceFor("plain answer"); got != "```" {
		t.Fatalf("fenceFor(plain) = %q, want three backticks", got)
	}
	if got := fenceFor("before ``` after"); got != "````" {
		t.Fatalf("fenceFor(with fence) = %q, want four backticks", got)
	}
}
