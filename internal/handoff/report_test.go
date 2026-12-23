package handoff

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func reportMarker(t *testing.T, report Report) string {
	t.Helper()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return reportPrefix + base64.StdEncoding.EncodeToString(raw)
}

func TestBuildArtifactReadsFramedReportMarker(t *testing.T) {
	report := Report{
		Summary: "Updated the FAQ and added a regression test.",
		Checks:  "go test ./...\nok  github.com/repocompanion/companion/internal/cli",
		Notes:   "The harness skipped the e2e suite because no cluster was available.",
		Changes: "docs/FAQ.md | 2 ++\n 1 file changed, 2 insertions(+)",
		Commits: "docs(faq): mention make verify",
	}
	log := framedMarkers("report-nonce", reportMarker(t, report))
	artifact := BuildArtifact(log, "")
	if artifact.Report == nil {
		t.Fatal("Report = nil, want the framed report")
	}
	if artifact.Report.Summary != report.Summary || artifact.Report.Checks != report.Checks ||
		artifact.Report.Notes != report.Notes || artifact.Report.Changes != report.Changes ||
		artifact.Report.Commits != report.Commits {
		t.Fatalf("Report = %+v, want %+v", artifact.Report, report)
	}
}

func TestBuildArtifactIgnoresMalformedReportMarker(t *testing.T) {
	for _, marker := range []string{
		reportPrefix + "not-base64!",
		reportPrefix + base64.StdEncoding.EncodeToString([]byte("not-json")),
		reportPrefix + base64.StdEncoding.EncodeToString([]byte("{}")),
	} {
		artifact := BuildArtifact(marker, "")
		if artifact.Report != nil {
			t.Fatalf("%q parsed as %+v, want ignored", marker, artifact.Report)
		}
	}
}

func TestBodyRendersAgentReportSectionsAndRedacts(t *testing.T) {
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "succeeded",
		Coding:      true,
		Artifact: Artifact{
			Answer: "implemented: add report",
			Report: &Report{
				Summary: "Updated the FAQ. <script>alert(1)</script> token sk-aaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Checks:  "go test ./...\nPASS",
				Changes: " docs/FAQ.md | 2 ++",
				Commits: "docs(faq): mention make verify",
				Notes:   "One note.",
			},
		},
	})
	for _, want := range []string{
		"### Agent report",
		"Updated the FAQ.",
		"<summary>Checks</summary>",
		"<summary>Changes</summary>",
		"<summary>Commits</summary>",
		"<summary>Agent notes</summary>",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"[redacted]",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Body() = %q, want %q", body, want)
		}
	}
	if strings.Contains(body, "sk-aaaaaaaaaaaaaaaaaaaaaaaaaaaa") || strings.Contains(body, "<script>") {
		t.Fatalf("Body() left unsafe report content: %q", body)
	}
}

func TestBuildArtifactExtractsChecksFromOlderWrapperLog(t *testing.T) {
	log := strings.Join([]string{
		"agentarch-run: calling the model",
		"go test ./...",
		"ok  github.com/repocompanion/companion/internal/cli 0.036s",
		"--- FAIL: TestRunCancellationKillsProcessGroup (5.03s)",
		"FAIL github.com/repocompanion/companion/internal/gitx 5.205s",
		"coding harness: gate failed: make verify: exit status 2",
	}, "\n")
	artifact := BuildArtifact(log, "")
	if artifact.Report == nil || artifact.Report.Checks == "" {
		t.Fatalf("Report = %+v, want fallback checks", artifact.Report)
	}
	for _, want := range []string{"go test ./...", "--- FAIL: TestRunCancellationKillsProcessGroup", "FAIL github.com"} {
		if !strings.Contains(artifact.Report.Checks, want) {
			t.Fatalf("checks = %q, want %q", artifact.Report.Checks, want)
		}
	}
	if strings.Contains(artifact.Report.Checks, "coding harness:") {
		t.Fatalf("checks = %q, should leave the failure reason to the Reason line", artifact.Report.Checks)
	}
	body := Body(Request{
		RunID:       "run-1",
		WorkspaceID: "ws-1",
		Status:      "failed",
		Coding:      true,
		Artifact:    artifact,
	})
	if !strings.Contains(body, "<summary>Checks</summary>") ||
		!strings.Contains(body, "--- FAIL: TestRunCancellationKillsProcessGroup") {
		t.Fatalf("Body() = %q, want fallback checks section", body)
	}
}
