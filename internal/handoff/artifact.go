package handoff

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// MaxArtifactLogBytes bounds the answer read from one run pod's log. A
	// 4,000-rune answer is well under it; the larger bound exists so the
	// completion marker survives a long single-line completion. Bytes beyond
	// it are dropped, and the comment says the log exceeded the bound.
	MaxArtifactLogBytes = 1 << 20
	// MaxArtifactTraceBytes bounds the separate head read that finds the
	// trace line. The stub runner writes it as the first line, so a long log
	// cannot push it out of the tail.
	MaxArtifactTraceBytes = 64 << 10
	// MaxArtifactAnswerRunes caps the answer posted to a card. A card comment
	// is a notification, not a transcript; the run itself holds the rest.
	MaxArtifactAnswerRunes = 4000
	// completionPrefix is the line the runner writes before the raw model
	// response. Keeping the marker lets the parser ignore ordinary log lines.
	completionPrefix = "agentarch-run: completion "
	// artifactReadBound names the tail bound in the comment, so a reader
	// knows the output exists but was too far back to read.
	artifactReadBound = "1 MiB"
)

const truncationNote = "[output truncated at 4,000 characters]"

var traceLine = regexp.MustCompile(`(?m)^agentarch-run: trace ([0-9a-fA-F]{32}) span [0-9a-fA-F]{16}\s*$`)

// Artifact is the run's own output for its card. Answer is empty when the log
// could not supply one; Absent then says why, in words a card reader can act
// on. TraceURL is present only when a trace id and LANGFUSE_URL are both
// configured.
type Artifact struct {
	Answer    string
	Truncated bool
	TraceURL  string
	Absent    string
}

// BuildArtifact extracts the final answer and the trace id from one pod log.
// It never fails: an empty log, a missing completion, or malformed JSON marks
// the artifact absent and leaves the rest of the handoff unchanged.
//
// It is the single-string form of buildArtifact, used when the same text holds
// both the trace line and the completion. The handoff reads those separately.
func BuildArtifact(log, langfuseURL string) Artifact {
	return buildArtifact(log, log, false, langfuseURL)
}

// buildArtifact extracts the answer from tail and the trace id from head. A
// truncated tail means older log bytes are unavailable, so a missing marker is
// reported as exceeding the read bound rather than as absent.
func buildArtifact(head, tail string, tailTruncated bool, langfuseURL string) Artifact {
	artifact := Artifact{}
	if url := traceURL(head, tail, langfuseURL); url != "" {
		artifact.TraceURL = url
	}
	if strings.TrimSpace(tail) == "" {
		artifact.Absent = "the run pod's log is empty"
		return artifact
	}
	answer, found := completionContent(tail)
	if !found {
		if tailTruncated {
			artifact.Absent = fmt.Sprintf(
				"the run pod's log is larger than the %s read bound, so its output could not be reached",
				artifactReadBound,
			)
			return artifact
		}
		artifact.Absent = "the completion was not found in the run pod's log"
		return artifact
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		artifact.Absent = "the completion in the run pod's log was empty"
		return artifact
	}
	artifact.Answer, artifact.Truncated = truncateAnswer(answer)
	return artifact
}

// traceURL builds the trace link from whichever read contains the trace line.
// An unset Langfuse URL omits the link rather than guessing an address.
func traceURL(head, tail, langfuseURL string) string {
	if strings.TrimSpace(langfuseURL) == "" {
		return ""
	}
	traceID := lastTraceID(head)
	if traceID == "" {
		traceID = lastTraceID(tail)
	}
	if traceID == "" {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(langfuseURL), "/") + "/trace/" + traceID
}

// completionContent returns the content of the last parseable completion in
// the log. The runner prints the response as one line after the marker.
func completionContent(log string) (string, bool) {
	var answer string
	found := false
	for _, line := range strings.Split(log, "\n") {
		rest, ok := strings.CutPrefix(line, completionPrefix)
		if !ok {
			continue
		}
		var completion struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(rest)), &completion); err != nil {
			continue
		}
		if len(completion.Choices) == 0 {
			continue
		}
		answer = completion.Choices[0].Message.Content
		found = true
	}
	return answer, found
}

func lastTraceID(log string) string {
	matches := traceLine.FindAllStringSubmatch(log, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1][1]
}

// truncateAnswer caps the answer by runes, not bytes, so a multi-byte
// character is never split. The note stays inside the fence and names the cap.
func truncateAnswer(answer string) (string, bool) {
	if utf8.RuneCountInString(answer) <= MaxArtifactAnswerRunes {
		return answer, false
	}
	runes := []rune(answer)
	return string(runes[:MaxArtifactAnswerRunes]) + "\n\n" + truncationNote, true
}

// fenceFor returns a backtick fence longer than any run in the answer. A model
// answer can itself contain a fence, and that must not close the block early.
func fenceFor(answer string) string {
	longest, current := 0, 0
	for _, r := range answer {
		if r == '`' {
			current++
			if current > longest {
				longest = current
			}
		} else {
			current = 0
		}
	}
	if longest < 2 {
		longest = 2
	}
	return strings.Repeat("`", longest+1)
}

// artifactBlock renders the collapsed block. Its summary is deliberately
// plain: the card already says which run finished.
func artifactBlock(artifact Artifact) string {
	var b strings.Builder
	b.WriteString("<details>\n<summary>Run output</summary>\n\n")
	fence := fenceFor(artifact.Answer)
	fmt.Fprintf(&b, "%stext\n%s\n%s\n", fence, artifact.Answer, fence)
	if artifact.TraceURL != "" {
		fmt.Fprintf(&b, "\nTrace: <%s>\n", artifact.TraceURL)
	}
	b.WriteString("\n</details>\n")
	return b.String()
}
