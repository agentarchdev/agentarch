package handoff

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// MaxArtifactLogBytes bounds what the handoff keeps from one run pod's
	// log. The trace line and the completion are the last lines the stub
	// runner writes, so a tail is enough.
	MaxArtifactLogBytes = 16 << 10
	// MaxArtifactAnswerRunes caps the answer posted to a card. A card comment
	// is a notification, not a transcript; the run itself holds the rest.
	MaxArtifactAnswerRunes = 4000
	// completionPrefix is the line the runner writes before the raw model
	// response. Keeping the marker lets the parser ignore ordinary log lines.
	completionPrefix = "agento-run: completion "
)

const truncationNote = "[output truncated at 4,000 characters]"

var traceLine = regexp.MustCompile(`(?m)^agento-run: trace ([0-9a-fA-F]{32}) span [0-9a-fA-F]{16}\s*$`)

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
func BuildArtifact(log, langfuseURL string) Artifact {
	artifact := Artifact{}
	if traceID := lastTraceID(log); traceID != "" && strings.TrimSpace(langfuseURL) != "" {
		artifact.TraceURL = strings.TrimRight(strings.TrimSpace(langfuseURL), "/") + "/trace/" + traceID
	}
	if strings.TrimSpace(log) == "" {
		artifact.Absent = "the run pod's log is empty"
		return artifact
	}
	answer, found := completionContent(log)
	if !found {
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
