package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v3"
)

type fixtureLessonFile struct {
	ID      string `yaml:"id"`
	Text    string `yaml:"text"`
	Sources []struct {
		ReviewedBy string `yaml:"reviewed_by"`
	} `yaml:"sources"`
}

func loadGoldenLessons(t *testing.T, dir string) []Lesson {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no fixture lessons in %s", dir)
	}
	lessons := make([]Lesson, 0, len(paths))
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var decoded fixtureLessonFile
		if err := yaml.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		reviewedBy := ""
		if len(decoded.Sources) > 0 {
			reviewedBy = decoded.Sources[0].ReviewedBy
		}
		lessons = append(lessons, Lesson{ID: decoded.ID, ReviewedBy: reviewedBy, Text: decoded.Text})
	}
	sort.Slice(lessons, func(i, j int) bool { return lessons[i].ID < lessons[j].ID })
	return lessons
}

// stripLessonsSection removes the advisory block so the remaining task file
// can be compared across arms.
func stripLessonsSection(task string) string {
	start := strings.Index(task, lessonsSectionHeading)
	if start < 0 {
		return task
	}
	request := strings.Index(task[start:], "## Request (untrusted card text)")
	if request < 0 {
		return task
	}
	return task[:start] + task[start+request:]
}

func TestTaskFilesForGoldenArmsDifferOnlyInLessonsBlock(t *testing.T) {
	root := filepath.Join("..", "..", "..", "scripts", "acceptance", "golden")
	on := loadGoldenLessons(t, filepath.Join(root, "lessons", "on"))
	negative := loadGoldenLessons(t, filepath.Join(root, "lessons", "negative"))
	base := Config{
		RunID:        "golden-task-file-test",
		Agent:        "implementation",
		Repository:   "golden/fixture",
		Instructions: "Work in the fixture Go module. Keep changes small and focused.",
		CardTitle:    "Fix the boundary case",
		CardBody:     "The helper returns the wrong value at the boundary. Fix it and add a regression test.",
	}
	write := func(lessons []Lesson) string {
		dir := t.TempDir()
		cfg := base
		cfg.WorkDir = dir
		cfg.Lessons = lessons
		path, err := writeTaskFile(cfg)
		if err != nil {
			t.Fatalf("writeTaskFile() = %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	off := write(nil)
	onTask := write(on)
	negativeTask := write(negative)
	if off == onTask || off == negativeTask || onTask == negativeTask {
		t.Fatal("off, on and negative task files must differ")
	}
	if strings.Contains(off, lessonsSectionHeading) {
		t.Fatal("the off task file must not contain a lessons section")
	}
	if !strings.Contains(onTask, lessonsSectionHeading) || !strings.Contains(negativeTask, lessonsSectionHeading) {
		t.Fatal("the on and negative task files must contain the lessons section")
	}
	if got, want := stripLessonsSection(onTask), off; got != want {
		t.Fatalf("on task file differs outside the lessons block:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if got, want := stripLessonsSection(negativeTask), off; got != want {
		t.Fatalf("negative task file differs outside the lessons block:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	for _, item := range on {
		if !strings.Contains(onTask, item.ID+": "+item.Text) && !strings.Contains(onTask, item.ID+" (reviewed by "+item.ReviewedBy+"): "+item.Text) {
			t.Fatalf("on task file is missing lesson %s", item.ID)
		}
	}
	for _, item := range negative {
		if !strings.Contains(negativeTask, item.ID) {
			t.Fatalf("negative task file is missing lesson %s", item.ID)
		}
	}
	// The ids in the task file are the ones the wrapper will report in its
	// marker, so the two arms cannot be confused by the renderer.
	for _, item := range on {
		if strings.Contains(negativeTask, item.ID) {
			t.Fatalf("negative task file leaked an on-arm lesson id %s", item.ID)
		}
	}
}
