package handoff

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/credscan"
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
	// markerBeginPrefix and markerEndPrefix frame the coding wrapper's
	// result markers with a fresh nonce generated after the harness exits.
	// Only the last complete frame is trusted; unframed harness stdout in the
	// same pod log cannot forge a result or a no-change stop.
	markerBeginPrefix = "agentarch-run: markers-begin "
	markerEndPrefix   = "agentarch-run: markers-end "
	// completionPrefix is the line the runner writes before the raw model
	// response. Keeping the marker lets the parser ignore ordinary log lines.
	completionPrefix = "agentarch-run: completion "
	// resultPrefix is the coding wrapper's one-line result. It replaces the
	// shell stub's completion marker, which carries raw JSON.
	resultPrefix = "agentarch-run: result "
	// pullRequestPrefix is the line the coding wrapper prints after it opens
	// the draft pull request. Branch and base commit follow on their own
	// lines; both are optional.
	pullRequestPrefix = "agentarch-run: pull-request "
	branchPrefix      = "agentarch-run: branch "
	baseCommitPrefix  = "agentarch-run: base-commit "
	headCommitPrefix  = "agentarch-run: head-commit "
	// lessonsPrefix is the coding wrapper's traceability line, naming the
	// lesson ids whose advisory section the wrapper rendered into the task
	// file. The ids are comma-separated.
	lessonsPrefix = "agentarch-run: lessons "
	// stoppedPrefix is a follow-up's no-change stop marker. It means the
	// branch and open pull request were left unchanged.
	stoppedPrefix = "agentarch-run: stopped "
	// outcomePrefix is the wrappers' structured result marker. Success is
	// `outcome succeeded`; failure is
	// `outcome failed stage <stage> reason <bounded reason>`.
	outcomePrefix = "agentarch-run: outcome "
	// maxOutcomeReasonRunes bounds a failure reason parsed from the marker.
	maxOutcomeReasonRunes = 400
	maxOutcomeStageLength = 64
	// reportPrefix carries the bounded structured report a wrapper collected
	// from the run's report directory. The body is base64-encoded JSON so one
	// marker line stays safe in a pod log.
	reportPrefix        = "agentarch-run: report "
	maxReportMarkerSize = 64 << 10
	maxReportFieldRunes = 4000
	maxReportCheckLines = 20
	outcomeSucceeded    = "succeeded"
	outcomeFailed       = "failed"
	// Verification markers from the read-only verify runner.
	verificationPassPrefix     = "agentarch-run: verification-pass"
	verificationFailPrefix     = "agentarch-run: verification-fail"
	verificationFindingsPrefix = "agentarch-run: verification-findings "
	maxVerificationFindings    = 8192
	// artifactReadBound names the tail bound in the comment, so a reader
	// knows the output exists but was too far back to read.
	artifactReadBound = "1 MiB"
)

const truncationNote = "[output truncated at 4,000 characters]"

var traceLine = regexp.MustCompile(`(?m)^agentarch-run: trace ([0-9a-fA-F]{32}) span [0-9a-fA-F]{16}\s*$`)
var pullRequestNumber = regexp.MustCompile(`/pull/([0-9]+)`)

// PullRequest is the pull request a coding run opened. Only URL is required;
// the number is derived from it, and the branch and base commit are markers
// the wrapper prints when it knows them.
type PullRequest struct {
	URL        string `json:"url"`
	Number     int    `json:"number,omitempty"`
	Branch     string `json:"branch,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
	// HeadCommit is the commit the coding wrapper pushed, read from its
	// head-commit marker. Empty when the wrapper printed no marker.
	HeadCommit string `json:"head_commit,omitempty"`
}

// Artifact is the run's own output for its card. Answer is empty when the log
// could not supply one; Absent then says why, in words a card reader can act
// on. TraceURL is present only when a trace id and GRAFANA_URL are both
// configured.
type Artifact struct {
	Answer    string
	Truncated bool
	// TraceID is the Tempo trace id read from the pod log, empty when the
	// runner printed none. TraceURL is present only when a trace id and
	// GRAFANA_URL are both configured.
	TraceID  string
	TraceURL string
	Absent   string
	// HeadCommit is the last head-commit marker, independent of a PR marker.
	HeadCommit string
	// BaseCommit is the last base-commit marker, independent of a PR marker.
	BaseCommit string
	// PullRequest is the draft pull request a coding run opened. It is nil
	// for a shell run and for a coding run that produced none.
	PullRequest *PullRequest
	// Lessons are the lesson ids the coding wrapper printed in its traceability
	// marker, in the order printed.
	Lessons []string
	// Stopped is a follow-up's explicit stop reason, such as no_change.
	Stopped string
	// Verification is the verifier runner's pass/fail result and findings.
	Verification *Verification
	// VerificationFramed reports that the verification markers came from a
	// complete framed marker block rather than legacy unframed output.
	VerificationFramed bool
	// Outcome is the wrapper's structured success/failure outcome. Nil for
	// shell runs and older wrapper images that predate outcome markers.
	Outcome *RunOutcome
	// FailureReason is the bounded reason a failed run reported, from the
	// structured outcome marker or the wrapper's final stderr line.
	FailureReason string
	// Report is the optional structured text report the agent left in its
	// report directory (summary, checks, notes, changes, commits).
	Report *Report
}

// Report is the bounded text-only result of one run. It is the agent-facing
// report spool rendered on the card; binary artifacts and images are out of
// scope for this text-first slice.
type Report struct {
	Summary string `json:"summary,omitempty"`
	Checks  string `json:"checks,omitempty"`
	Notes   string `json:"notes,omitempty"`
	Changes string `json:"changes,omitempty"`
	Commits string `json:"commits,omitempty"`
}

// Verification is the structured result a verify run emitted.
type Verification struct {
	Result   string          `json:"result"`
	Findings json.RawMessage `json:"findings,omitempty"`
}

// RunOutcome is the structured completion outcome a wrapper emitted. Result
// is "succeeded" or "failed"; a failure names the stage and a bounded reason
// so a gate failure is distinguishable from a harness crash, guard refusal,
// scan hit, or push rejection.
type RunOutcome struct {
	Result string `json:"result"`
	Stage  string `json:"stage,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ErrorMessage formats a failure outcome for the run error field and logs.
func (o *RunOutcome) ErrorMessage() string {
	if o == nil || o.Result != outcomeFailed {
		return ""
	}
	if o.Stage == "" {
		return "run failed: " + o.Reason
	}
	return fmt.Sprintf("run failed at stage %s: %s", o.Stage, o.Reason)
}

// BuildArtifact extracts the final answer and the trace id from one pod log.
// It never fails: an empty log, a missing completion, or malformed JSON marks
// the artifact absent and leaves the rest of the handoff unchanged.
//
// It is the single-string form of buildArtifact, used when the same text holds
// both the trace line and the completion. The handoff reads those separately.
func BuildArtifact(log, grafanaURL string) Artifact {
	return buildArtifact(log, log, false, grafanaURL)
}

// buildArtifact extracts the answer from tail and the trace id from head. A
// truncated tail means older log bytes are unavailable, so a missing marker is
// reported as exceeding the read bound rather than as absent.
func buildArtifact(head, tail string, tailTruncated bool, grafanaURL string) Artifact {
	artifact := Artifact{}
	artifact.TraceID = traceIDFromLog(head, tail)
	if url := traceURL(head, tail, grafanaURL); url != "" {
		artifact.TraceURL = url
	}
	markerHead, headFramed := markerScope(head)
	markerTail, tailFramed := markerScope(tail)
	// Once a log carries a marker frame, only a complete frame is trusted for
	// wrapper markers. Unframed text is accepted only for logs that have no
	// frame at all (the shell stub and older wrapper images); an unframed head
	// must never leak markers into a framed tail.
	var markerLog string
	if tailFramed {
		markerLog = markerTail
	} else if headFramed {
		markerLog = markerHead
	} else {
		markerLog = markerHead + "\n" + markerTail
	}
	textScope := markerLog
	if !tailFramed && !headFramed {
		textScope = tail
	}
	// The pull-request marker is the durable link back to GitHub. It can be
	// present on a failed run whose checks went red, so it is read before any
	// answer handling.
	artifact.PullRequest = pullRequestFromLog(markerLog, markerLog)
	artifact.Lessons = lessonsFromLog(markerLog, "")
	artifact.Stopped = lastMarker(markerLog, stoppedPrefix)
	artifact.HeadCommit = lastMarker(markerLog, headCommitPrefix)
	artifact.BaseCommit = lastMarker(markerLog, baseCommitPrefix)
	artifact.Verification = verificationFromLog(markerLog)
	artifact.VerificationFramed = artifact.Verification != nil && (headFramed || tailFramed)
	artifact.Outcome = outcomeFromLog(markerLog)
	artifact.Report = reportFromLog(markerLog)
	if checks := checksFromLog(tail); checks != "" {
		if artifact.Report == nil {
			artifact.Report = &Report{}
		}
		if strings.TrimSpace(artifact.Report.Checks) == "" {
			artifact.Report.Checks = checks
		}
	}
	if artifact.Outcome != nil && artifact.Outcome.Result == outcomeFailed {
		artifact.FailureReason = artifact.Outcome.Reason
	} else if artifact.FailureReason = failureReasonFromLog(tail); artifact.FailureReason != "" {
		// Older wrapper images print their failure to stderr without the
		// structured outcome marker; the comment still shows the reason.
	}
	if strings.TrimSpace(tail) == "" {
		artifact.Absent = "the run pod's log is empty"
		return artifact
	}
	// A coding harness prints one result line; the shell stub prints a raw
	// completion. The result marker wins so a log carrying both is read as
	// the newer harness wrote it.
	answer, found := resultContent(textScope)
	if !found {
		answer, found = completionContent(textScope)
	}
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

// resultContent returns the last `agentarch-run: result` line, trimmed. The
// wrapper writes the line itself, so it needs no JSON decoding.
func resultContent(log string) (string, bool) {
	var result string
	found := false
	for _, line := range strings.Split(log, "\n") {
		rest, ok := strings.CutPrefix(line, resultPrefix)
		if !ok {
			continue
		}
		result = strings.TrimSpace(rest)
		found = true
	}
	return result, found
}

// pullRequestFromLog reads the pull-request URL and its optional branch and
// base-commit markers. A marker without a URL is ignored: a URL is what the
// card and the run record need.
func pullRequestFromLog(head, tail string) *PullRequest {
	url := lastMarker(tail, pullRequestPrefix)
	if url == "" {
		url = lastMarker(head, pullRequestPrefix)
	}
	if url == "" {
		return nil
	}
	pull := &PullRequest{
		URL:        url,
		Branch:     lastMarker(tail, branchPrefix),
		BaseCommit: lastMarker(head, baseCommitPrefix),
		HeadCommit: lastMarker(tail, headCommitPrefix),
	}
	if pull.BaseCommit == "" {
		pull.BaseCommit = lastMarker(tail, baseCommitPrefix)
	}
	if pull.HeadCommit == "" {
		pull.HeadCommit = lastMarker(tail, headCommitPrefix)
	}
	if pull.HeadCommit == "" {
		pull.HeadCommit = lastMarker(head, headCommitPrefix)
	}
	if match := pullRequestNumber.FindStringSubmatch(url); len(match) == 2 {
		if number, err := strconv.Atoi(match[1]); err == nil {
			pull.Number = number
		}
	}
	return pull
}

// verificationFromLog reads the last pass/fail marker and bounded findings
// from the trusted marker scope.
func verificationFromLog(log string) *Verification {
	result := ""
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if line == verificationPassPrefix {
			result = "pass"
		} else if line == verificationFailPrefix {
			result = "fail"
		}
	}
	findingsValue := lastMarker(log, verificationFindingsPrefix)
	var findings json.RawMessage
	if findingsValue != "" && len(findingsValue) <= maxVerificationFindings && json.Valid([]byte(findingsValue)) {
		findings = json.RawMessage(findingsValue)
	}
	if result == "" && len(findings) == 0 {
		return nil
	}
	return &Verification{Result: result, Findings: findings}
}

// outcomeFromLog reads the last valid outcome marker from the trusted marker
// scope. Malformed or overlong stage/reason values are ignored rather than
// passed through as text.
func outcomeFromLog(log string) *RunOutcome {
	value := lastMarker(log, outcomePrefix)
	if value == "" {
		return nil
	}
	if value == outcomeSucceeded {
		return &RunOutcome{Result: outcomeSucceeded}
	}
	rest, ok := strings.CutPrefix(value, outcomeFailed+" stage ")
	if !ok {
		return nil
	}
	stage, reason, ok := strings.Cut(rest, " reason ")
	if !ok {
		return nil
	}
	stage = strings.TrimSpace(stage)
	if !validOutcomeStage(stage) {
		return nil
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil
	}
	if utf8.RuneCountInString(reason) > maxOutcomeReasonRunes {
		runes := []rune(reason)
		reason = string(runes[:maxOutcomeReasonRunes-3]) + "..."
	}
	return &RunOutcome{Result: outcomeFailed, Stage: stage, Reason: reason}
}

// reportFromLog parses the last framed report marker. Malformed, oversized or
// empty reports are ignored; valid fields are bounded and credential-redacted
// before they can reach a card comment.
func reportFromLog(log string) *Report {
	value := lastMarker(log, reportPrefix)
	if value == "" || len(value) > maxReportMarkerSize {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(raw) > maxReportMarkerSize {
		return nil
	}
	var report Report
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil
	}
	report.Summary = boundReportText(report.Summary)
	report.Checks = boundReportText(report.Checks)
	report.Notes = boundReportText(report.Notes)
	report.Changes = boundReportText(report.Changes)
	report.Commits = boundReportText(report.Commits)
	if report == (Report{}) {
		return nil
	}
	return &report
}

// boundReportText redacts credentials and bounds one report field for the
// card comment.
func boundReportText(raw string) string {
	text := strings.TrimSpace(credscan.Redact(strings.ReplaceAll(raw, "\r\n", "\n")))
	if text == "" {
		return ""
	}
	if utf8.RuneCountInString(text) <= maxReportFieldRunes {
		return text
	}
	runes := []rune(text)
	return string(runes[:maxReportFieldRunes-3]) + "..."
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

var checksLinePattern = regexp.MustCompile(`^(AUDIT|PASS\b|FAIL\b|ok\s|\?\s|--- (FAIL|PASS|SKIP)|go (test|vet|build|fmt)|make\s|npm\s|yarn\s|pnpm\s|cargo\s|pytest\b|dotnet\s|mvn\s|gradle\s|bundle\s|python3? -m (unittest|pytest)|rake\s|mix\s)`)

// checksFromLog extracts a bounded summary of test/build lines from logs
// written by older wrapper images that predate the report marker.
func checksFromLog(log string) string {
	lines := make([]string, 0, maxReportCheckLines)
	seen := map[string]bool{}
	for _, raw := range strings.Split(log, "\n") {
		line := strings.TrimSpace(ansiEscape.ReplaceAllString(raw, ""))
		if line == "" || strings.HasPrefix(line, "agentarch-run:") || strings.HasPrefix(line, "coding harness:") {
			continue
		}
		if !checksLinePattern.MatchString(line) {
			continue
		}
		if len([]rune(line)) > 240 {
			line = string([]rune(line)[:240]) + "..."
		}
		if seen[line] {
			continue
		}
		seen[line] = true
		lines = append(lines, line)
		if len(lines) == maxReportCheckLines {
			break
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return boundReportText(strings.Join(lines, "\n"))
}

// failureReasonFromLog reads the wrapper's last stderr line when an older
// image fails before emitting the structured outcome marker. The wrapper
// prints this line after the harness exits, so the last match is its own.
func failureReasonFromLog(log string) string {
	const prefix = "coding harness: "
	reason := ""
	for _, line := range strings.Split(log, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), prefix)
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(rest); trimmed != "" {
			reason = trimmed
		}
	}
	return boundOutcomeReason(reason)
}

// boundOutcomeReason collapses whitespace and bounds a failure reason for a
// card comment, matching the marker parser's limit.
func boundOutcomeReason(raw string) string {
	reason := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if reason == "" {
		return ""
	}
	if utf8.RuneCountInString(reason) <= maxOutcomeReasonRunes {
		return reason
	}
	runes := []rune(reason)
	return string(runes[:maxOutcomeReasonRunes-3]) + "..."
}

// validOutcomeStage accepts a short lowercase stage token.
func validOutcomeStage(stage string) bool {
	if stage == "" || len(stage) > maxOutcomeStageLength {
		return false
	}
	for i, r := range stage {
		switch {
		case r >= 'a' && r <= 'z':
		case i > 0 && (r >= '0' && r <= '9' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// lessonsFromLog reads the last lessons marker and splits its comma-separated
// ids, dropping blanks and duplicates while keeping the printed order.
func lessonsFromLog(head, tail string) []string {
	value := lastMarker(tail, lessonsPrefix)
	if value == "" {
		value = lastMarker(head, lessonsPrefix)
	}
	if value == "" {
		return nil
	}
	seen := make(map[string]bool)
	var ids []string
	for _, part := range strings.Split(value, ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// markerScope returns the body of the last complete wrapper marker frame. It
// reports framed=false only when no marker frame appears at all, which keeps
// shell-stub and older coding logs readable. Any frame begin without a
// matching end returns an empty scope, so an incomplete newer frame never
// falls back to untrusted harness output.
func markerScope(log string) (string, bool) {
	if log == "" {
		return log, false
	}
	lines := strings.Split(log, "\n")
	seen := false
	complete := false
	lastBody := ""
	begin := -1
	beginNonce := ""
	for i, line := range lines {
		if nonce, ok := strings.CutPrefix(line, markerBeginPrefix); ok {
			seen = true
			begin = i
			beginNonce = strings.TrimSpace(nonce)
			continue
		}
		nonce, ok := strings.CutPrefix(line, markerEndPrefix)
		if !ok {
			continue
		}
		seen = true
		if begin >= 0 && strings.TrimSpace(nonce) == beginNonce {
			lastBody = strings.Join(lines[begin+1:i], "\n")
			complete = true
			begin = -1
			beginNonce = ""
			continue
		}
		if begin >= 0 && strings.TrimSpace(nonce) != beginNonce {
			// A mismatched end leaves the frame unclosed until a matching
			// frame begins again.
			continue
		}
	}
	if begin >= 0 {
		// A newer frame began without a matching end: never fall back to an
		// older frame's markers.
		return "", true
	}
	if complete {
		return lastBody, true
	}
	if seen {
		return "", true
	}
	return log, false
}

// lastMarker returns the last non-empty value of a `prefix value` line.
func lastMarker(log, prefix string) string {
	value := ""
	for _, line := range strings.Split(log, "\n") {
		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(rest); trimmed != "" {
			value = trimmed
		}
	}
	return value
}

// ArtifactFromLogs reads a run pod's head and tail and builds its artifact.
// It never fails: the same failures the handoff treats as a missing output
// are recorded as a reason.
func ArtifactFromLogs(ctx context.Context, logs Logs, runID string) Artifact {
	if strings.TrimSpace(runID) == "" {
		return Artifact{Absent: "the run has no id, so no pod log could be found"}
	}
	if logs == nil {
		return Artifact{Absent: "the run pod's log reader is not configured"}
	}
	readCtx, cancel := context.WithTimeout(ctx, artifactTimeout)
	defer cancel()

	pod := "run-" + runID
	tail, tailErr := logs.Tail(readCtx, pod, MaxArtifactLogBytes)
	head, headErr := logs.Head(readCtx, pod, MaxArtifactTraceBytes)
	if tailErr != nil {
		missing := Artifact{Absent: "the run pod's log could not be read"}
		if headErr == nil {
			missing.TraceURL = traceURL(head.Text, "", "")
		}
		return missing
	}
	headLog := ""
	if headErr == nil {
		headLog = head.Text
	}
	return buildArtifact(headLog, tail.Text, tail.Truncated, "")
}

// grafanaTempoDatasourceUID is the uid deploy/observability provisions for the
// Tempo datasource. A card link that named another uid would open nothing.
const grafanaTempoDatasourceUID = "tempo"

// traceURL builds the trace link from whichever read contains the trace line.
// An unset Grafana URL omits the link rather than guessing an address. The
// link opens Grafana Explore on the provisioned Tempo datasource in the
// trace-by-id query mode, which is not bounded by the dashboard time range;
// a TraceQL search would go empty once the retained trace aged past the range.
func traceURL(head, tail, grafanaURL string) string {
	if strings.TrimSpace(grafanaURL) == "" {
		return ""
	}
	traceID := traceIDFromLog(head, tail)
	if traceID == "" {
		return ""
	}
	// The range still covers the chart's 72h retention so the surrounding
	// Explore view starts on a useful window; the trace-by-id query itself
	// does not depend on it.
	left := fmt.Sprintf(
		`{"datasource":%q,"queries":[{"refId":"A","query":%q,"queryType":"traceId"}],"range":{"from":"now-72h","to":"now"}}`,
		grafanaTempoDatasourceUID, traceID,
	)
	return strings.TrimRight(strings.TrimSpace(grafanaURL), "/") + "/explore?left=" + url.QueryEscape(left)
}

// traceIDFromLog returns the trace id the runner printed, checking the head
// first so a long tail cannot hide it.
func traceIDFromLog(head, tail string) string {
	if traceID := lastTraceID(head); traceID != "" {
		return traceID
	}
	return lastTraceID(tail)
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
