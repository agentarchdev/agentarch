package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectReportFilesReadsAndBounds(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "summary.md"), []byte("  Added a regression test.\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "checks.md"), []byte("go test ./...\nPASS\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte(strings.Repeat("x", maxReportFieldRunes+100)), 0o600); err != nil {
		t.Fatal(err)
	}

	report := collectReportFiles(dir)
	if report == nil {
		t.Fatal("collectReportFiles() = nil, want report")
	}
	if report.Summary != "Added a regression test." || report.Checks != "go test ./...\nPASS" {
		t.Fatalf("report = %+v", report)
	}
	if got := len([]rune(report.Notes)); got != maxReportFieldRunes {
		t.Fatalf("notes length = %d, want %d", got, maxReportFieldRunes)
	}
	if !strings.HasSuffix(report.Notes, "...") {
		t.Fatalf("notes = %q, want truncation ellipsis", report.Notes[len(report.Notes)-10:])
	}
}

func TestReportMarkerIsFramedBase64JSON(t *testing.T) {
	report := &Report{Summary: "summary", Checks: "go test ./...", Notes: "notes"}
	var out bytes.Buffer
	writeResultMarkers(&out, Result{Summary: "done", Report: report})
	var encoded string
	for _, line := range strings.Split(out.String(), "\n") {
		if value, ok := strings.CutPrefix(line, ReportPrefix); ok {
			encoded = value
		}
	}
	if encoded == "" {
		t.Fatalf("markers = %q, want report marker", out.String())
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("report marker is not base64: %v", err)
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("report marker JSON: %v", err)
	}
	if got.Summary != report.Summary || got.Checks != report.Checks || got.Notes != report.Notes {
		t.Fatalf("report = %+v, want %+v", got, report)
	}
}

func TestFailureMarkersCarryReport(t *testing.T) {
	var out bytes.Buffer
	writeFailureMarkers(&out, StageGate, "gate failed", &Report{Notes: "kept going"})
	if !strings.Contains(out.String(), ReportPrefix) {
		t.Fatalf("failure markers = %q, want report marker", out.String())
	}
}

func TestConfigAndTaskExposeReportDirectory(t *testing.T) {
	env := lessonTestEnv("")
	env["HOME"] = "/home/agent"
	cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, nil)
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.ReportDir != "/home/agent/agentarch-report" {
		t.Fatalf("ReportDir = %q, want default under HOME", cfg.ReportDir)
	}
	env["AGENTARCH_REPORT_DIR"] = "/tmp/custom-report"
	cfg, err = ConfigFromEnv(func(name string) string { return env[name] }, nil)
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.ReportDir != "/tmp/custom-report" {
		t.Fatalf("ReportDir = %q, want env override", cfg.ReportDir)
	}
	cfg.WorkDir = t.TempDir()
	cfg.Instructions = "Follow the rules."
	cfg.CardTitle = "Card"
	path, err := writeTaskFile(cfg)
	if err != nil {
		t.Fatalf("writeTaskFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "/tmp/custom-report/summary.md") {
		t.Fatalf("task file does not name the report directory:\n%s", raw)
	}
	envs := harnessEnv(cfg, "")
	found := false
	for _, entry := range envs {
		if entry == "AGENTARCH_REPORT_DIR=/tmp/custom-report" {
			found = true
		}
	}
	if !found {
		t.Fatalf("harness env missing AGENTARCH_REPORT_DIR: %v", envs)
	}
}
