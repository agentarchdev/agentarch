package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// maxReportFieldRunes bounds each report field carried from the run's report
// directory to the platform. The platform repeats the same cap when rendering.
const maxReportFieldRunes = 4000

// maxReportFileBytes bounds one file read from the report directory.
const maxReportFileBytes = 64 << 10

// Report is the text-only agent report collected from the run's report
// directory. It is printed as one framed marker the platform parses.
type Report struct {
	Summary string `json:"summary,omitempty"`
	Checks  string `json:"checks,omitempty"`
	Notes   string `json:"notes,omitempty"`
	Changes string `json:"changes,omitempty"`
	Commits string `json:"commits,omitempty"`
}

func (r *Report) empty() bool {
	return r == nil || (strings.TrimSpace(r.Summary) == "" &&
		strings.TrimSpace(r.Checks) == "" &&
		strings.TrimSpace(r.Notes) == "" &&
		strings.TrimSpace(r.Changes) == "" &&
		strings.TrimSpace(r.Commits) == "")
}

// collectReportFiles reads summary.md, checks.md and notes.md from dir. It is
// best effort: missing or unreadable files leave the field empty.
func collectReportFiles(dir string) *Report {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	report := &Report{
		Summary: boundReportText(readReportFile(filepath.Join(dir, "summary.md"))),
		Checks:  boundReportText(readReportFile(filepath.Join(dir, "checks.md"))),
		Notes:   boundReportText(readReportFile(filepath.Join(dir, "notes.md"))),
	}
	if report.empty() {
		return nil
	}
	return report
}

func readReportFile(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxReportFileBytes+1))
	if err != nil {
		return ""
	}
	if len(raw) > maxReportFileBytes {
		raw = raw[:maxReportFileBytes]
	}
	return string(raw)
}

func boundReportText(raw string) string {
	text := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if text == "" {
		return ""
	}
	if utf8.RuneCountInString(text) <= maxReportFieldRunes {
		return text
	}
	runes := []rune(text)
	return string(runes[:maxReportFieldRunes-3]) + "..."
}

// collectReport merges the report files with the pushed diff summary and
// commit subjects.
func collectReport(ctx context.Context, cfg Config, baseCommit string) *Report {
	report := collectReportFiles(cfg.ReportDir)
	if report == nil {
		report = &Report{}
	}
	if strings.TrimSpace(baseCommit) != "" && strings.TrimSpace(cfg.RepoDir) != "" {
		if out, err := runGit(ctx, cfg, cfg.RepoDir, "diff", "--stat", baseCommit+"..HEAD"); err == nil {
			report.Changes = boundReportText(string(out))
		}
		if out, err := runGit(ctx, cfg, cfg.RepoDir, "log", "--format=%s", baseCommit+"..HEAD"); err == nil {
			report.Commits = boundReportText(string(out))
		}
	}
	if report.empty() {
		return nil
	}
	return report
}

// encodeReportMarker returns the marker payload for a report, or "" when the
// report is empty.
func encodeReportMarker(report *Report) string {
	if report.empty() {
		return ""
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(raw)
}
