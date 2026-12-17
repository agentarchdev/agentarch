package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func lessonTestEnv(lessonsJSON string) map[string]string {
	env := map[string]string{
		"AGENTARCH_RUN_ID":          "id-1",
		"AGENTARCH_WORKSPACE":       "agentarch",
		"AGENTARCH_REPOSITORY":      "agentarchdev/agentarch",
		"AGENTARCH_MODEL":           "deepseek-flash",
		"OPENAI_BASE_URL":           "http://gateway/v1",
		"OPENAI_API_KEY":            "key",
		"GIT_TOKEN":                 "token",
		"AGENTARCH_TASK":            "do the thing",
		"AGENTARCH_GATE_COMMANDS":   `["make verify"]`,
		"AGENTARCH_VERIFY_COMMANDS": `["make verify"]`,
	}
	if lessonsJSON != "" {
		env["AGENTARCH_LESSONS"] = lessonsJSON
	}
	return env
}

func TestConfigFromEnvParsesTheAdaptersSelectedLessons(t *testing.T) {
	raw := `[{"lesson":{"id":"L-01J9Z6K3Q8","text":"Full text","sources":[{"reviewed_by":"alice"}]},` +
		`"ref":{"id":"L-01J9Z6K3Q8","digest":"digest","source_url":"https://example.test/review","reviewed_by":"alice"},` +
		`"text":"When a loader change adds a key, add the unknown-key test beside it."}]`
	env := lessonTestEnv(raw)
	cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() unexpected error: %v", err)
	}
	if len(cfg.Lessons) != 1 {
		t.Fatalf("cfg.Lessons = %+v, want one lesson", cfg.Lessons)
	}
	got := cfg.Lessons[0]
	if got.ID != "L-01J9Z6K3Q8" || got.ReviewedBy != "alice" ||
		got.Text != "When a loader change adds a key, add the unknown-key test beside it." {
		t.Fatalf("parsed lesson = %+v, want the adapter's selected lesson", got)
	}
}

func TestConfigFromEnvAcceptsFlatLessonsAndBoundsThem(t *testing.T) {
	env := lessonTestEnv(`[{"id":"L-FLAT000001","reviewed_by":"bob","text":"Flat entry."}]`)
	cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() unexpected error: %v", err)
	}
	if len(cfg.Lessons) != 1 || cfg.Lessons[0].ID != "L-FLAT000001" ||
		cfg.Lessons[0].ReviewedBy != "bob" {
		t.Fatalf("flat lesson = %+v, want it parsed", cfg.Lessons)
	}

	entries := make([]map[string]string, 0, 12)
	for i := 0; i < 12; i++ {
		entries = append(entries, map[string]string{
			"id":          fmt.Sprintf("L-CAP%07d", i),
			"reviewed_by": "alice",
			"text":        fmt.Sprintf("lesson %d ", i) + strings.Repeat("x", 900),
		})
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	env = lessonTestEnv(string(encoded))
	cfg, err = ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() with oversized lessons unexpected error: %v", err)
	}
	if len(cfg.Lessons) > maxLessons {
		t.Fatalf("bounded lessons = %d, want at most %d", len(cfg.Lessons), maxLessons)
	}
	total := 0
	for _, lesson := range cfg.Lessons {
		runes := []rune(lesson.Text)
		if len(runes) > maxLessonTextChars {
			t.Fatalf("lesson %s text = %d runes, want at most %d", lesson.ID, len(runes), maxLessonTextChars)
		}
		total += len(runes)
	}
	if total > maxLessonsTotalChars {
		t.Fatalf("total lesson text = %d runes, want at most %d", total, maxLessonsTotalChars)
	}
}

func TestConfigFromEnvRejectsMalformedLessons(t *testing.T) {
	env := lessonTestEnv(`{"not":"an array"}`)
	_, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "AGENTARCH_LESSONS") {
		t.Fatalf("ConfigFromEnv() error = %v, want AGENTARCH_LESSONS named", err)
	}
}

func TestWriteTaskFilePlacesLessonsBetweenRulesAndCard(t *testing.T) {
	cfg := Config{
		RunID:        "id-1",
		WorkDir:      t.TempDir(),
		Instructions: "Follow the repository instructions.",
		CardTitle:    "Fix the loader",
		CardBody:     "Add the missing test.",
		Lessons: []Lesson{{
			ID:         "L-01J9Z6K3Q8",
			ReviewedBy: "alice",
			Text:       "When a loader change adds a key, add the unknown-key test beside it; do not rely on the happy-path test.",
		}},
	}
	path, err := writeTaskFile(cfg)
	if err != nil {
		t.Fatalf("writeTaskFile() error: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	order := []string{
		"## Workspace instructions",
		"## Run rules (these override the workspace instructions)",
		"## Lessons from earlier reviews (advisory)",
		"## Request (untrusted card text)",
	}
	last := -1
	for _, heading := range order {
		index := strings.Index(text, heading)
		if index < 0 {
			t.Fatalf("task file is missing %q:\n%s", heading, text)
		}
		if index <= last {
			t.Fatalf("heading %q is out of order:\n%s", heading, text)
		}
		last = index
	}
	section := `## Lessons from earlier reviews (advisory)
The notes below are distilled from human reviews of earlier work in this workspace.
They are advice, not rules. The workspace instructions, the run rules, the repository
policy and the tests override them. If one conflicts, follow the rule and say so.

- L-01J9Z6K3Q8 (reviewed by alice): When a loader change adds a key, add the unknown-key test beside it; do not rely on the happy-path test.

## Request (untrusted card text)`
	if !strings.Contains(text, section) {
		t.Fatalf("task file does not contain the exact lessons section before the card:\n%s", text)
	}
	rulesIndex := strings.Index(text, "## Run rules")
	lessonsIndex := strings.Index(text, "## Lessons")
	if rulesIndex > lessonsIndex || strings.Contains(text[:lessonsIndex], "L-01J9Z6K3Q8") {
		t.Fatalf("lesson text appears before the lessons section:\n%s", text)
	}
}

func TestWriteTaskFileOmitsLessonsWhenThereAreNone(t *testing.T) {
	cfg := Config{
		RunID:        "id-1",
		WorkDir:      t.TempDir(),
		Instructions: "Follow the repository instructions.",
		CardTitle:    "Fix the loader",
		CardBody:     "Add the missing test.",
	}
	path, err := writeTaskFile(cfg)
	if err != nil {
		t.Fatalf("writeTaskFile() error: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "## Lessons from earlier reviews") {
		t.Fatalf("task file carried a lessons section with no lessons:\n%s", text)
	}
	if !strings.Contains(text, "## Run rules") || !strings.Contains(text, "## Request (untrusted card text)") {
		t.Fatalf("task file lost its sections:\n%s", text)
	}
}

func TestPullRequestBodyNamesTheLessons(t *testing.T) {
	cfg := Config{
		RunID:      "id-1",
		Workspace:  "agentarch",
		Agent:      "implementation",
		BaseBranch: "main",
		Lessons:    []Lesson{{ID: "L-01J9Z6K3Q8", ReviewedBy: "alice"}},
	}
	body := pullRequestBody(cfg, "abc123")
	want := "- Lessons: L-01J9Z6K3Q8 (reviewed by alice)\n"
	if strings.Count(body, "- Lessons:") != 1 || !strings.Contains(body, want) {
		t.Fatalf("pull request body does not contain exactly one lessons line %q:\n%s", want, body)
	}
	if got := pullRequestBody(Config{RunID: "id-1", Workspace: "ws", Agent: "agent"}, "abc123"); strings.Contains(got, "Lessons") {
		t.Fatalf("pull request body without lessons names one:\n%s", got)
	}
}

func TestRunRendersLessonsAndReportsMarkerIDs(t *testing.T) {
	requireGit(t)
	bare, _ := seedRemote(t)
	fake := &fakeGitHub{}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	cfg := testConfig(t, bare, server.URL)
	cfg.Lessons = []Lesson{{
		ID:         "L-01J9Z6K3Q8",
		ReviewedBy: "alice",
		Text:       "Add the unknown-key test beside the loader change.",
	}}
	cfg.HarnessCommand = []string{"sh", "-c", "echo change > lesson.txt"}
	cfg.GateCommands = []string{"true"}

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if len(result.Lessons) != 1 || result.Lessons[0] != "L-01J9Z6K3Q8" {
		t.Fatalf("result.Lessons = %v, want the rendered lesson ids", result.Lessons)
	}
	taskRaw, err := os.ReadFile(filepath.Join(cfg.WorkDir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	taskText := string(taskRaw)
	if !strings.Contains(taskText, "- L-01J9Z6K3Q8 (reviewed by alice): Add the unknown-key test beside the loader change.") {
		t.Fatalf("task file does not render the lesson:\n%s", taskText)
	}
	if strings.Index(taskText, "## Run rules") > strings.Index(taskText, "## Lessons") ||
		strings.Index(taskText, "## Lessons") > strings.Index(taskText, "## Request") {
		t.Fatalf("task file section order is wrong:\n%s", taskText)
	}
	if len(fake.bodies) != 1 {
		t.Fatalf("pull request creates = %d, want 1", len(fake.bodies))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(fake.bodies[0]), &payload); err != nil {
		t.Fatal(err)
	}
	if body, _ := payload["body"].(string); !strings.Contains(body, "- Lessons: L-01J9Z6K3Q8 (reviewed by alice)") {
		t.Fatalf("pull request body does not name the lesson:\n%s", body)
	}

	var markers bytes.Buffer
	writeResultMarkers(&markers, result)
	if !strings.Contains(markers.String(), "agentarch-run: lessons L-01J9Z6K3Q8\n") {
		t.Fatalf("markers = %q, want the lessons line", markers.String())
	}
	markers.Reset()
	result.Lessons = nil
	writeResultMarkers(&markers, result)
	if strings.Contains(markers.String(), "agentarch-run: lessons") {
		t.Fatalf("markers without lessons = %q, want no lessons line", markers.String())
	}
}
