package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/scripts/acceptance/golden/eval"
)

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

func envLookup(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok {
			out[name] = value
		}
	}
	return out
}

func compareWrapperEnvs(a, b map[string]string, ignore ...string) error {
	skip := make(map[string]bool, len(ignore))
	for _, name := range ignore {
		skip[name] = true
	}
	names := make(map[string]bool, len(a)+len(b))
	for name := range a {
		names[name] = true
	}
	for name := range b {
		names[name] = true
	}
	for name := range names {
		if skip[name] {
			continue
		}
		if a[name] != b[name] {
			return fmt.Errorf("%s: %q vs %q", name, a[name], b[name])
		}
	}
	return nil
}

// TestRunnerGeneratedTaskFilesForAllArmsDifferOnlyInLessonsBlock renders the
// real wrapper task file from every runner-generated run spec. It replaces the
// old constant-RunID test, so an arm-bearing or per-arm wrapper id would fail.
func TestRunnerGeneratedTaskFilesForAllArmsDifferOnlyInLessonsBlock(t *testing.T) {
	root := filepath.Join("..", "..", "..", "scripts", "acceptance", "golden")
	bundle, err := eval.LoadBundle(root)
	if err != nil {
		t.Fatalf("LoadBundle(): %v", err)
	}
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatalf("Expand(): %v", err)
	}
	if len(plan.Runs) != 320 {
		t.Fatalf("planned runs = %d, want 320", len(plan.Runs))
	}
	opaque := regexp.MustCompile(`^golden-[0-9a-f]{16}$`)
	forbiddenFragments := []string{"-off-", "-on-", "-negative-", "arm=off", "arm=on", "arm=negative", "golden-G-", "-r01", "-r05"}

	type rendered struct {
		spec     eval.RunSpec
		task     string
		env      map[string]string
		wrapper  string
		hasBlock bool
	}
	byRun := make(map[string]rendered, len(plan.Runs))
	for index, spec := range plan.Runs {
		githubBase := fmt.Sprintf("http://127.0.0.1:%d", 41000+index)
		rawEnv, err := eval.RunEnv(bundle, spec, fmt.Sprintf("fake-key-%d", index), githubBase)
		if err != nil {
			t.Fatalf("RunEnv(%s): %v", spec.RunID, err)
		}
		env := envLookup(rawEnv)
		cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
		if err != nil {
			t.Fatalf("ConfigFromEnv(%s, %s): %v", spec.CardID, spec.Arm, err)
		}
		if cfg.RunID != spec.WrapperRunID {
			t.Fatalf("wrapper RunID = %q, spec wrapper = %q", cfg.RunID, spec.WrapperRunID)
		}
		if !opaque.MatchString(cfg.RunID) {
			t.Fatalf("wrapper RunID %q is not opaque", cfg.RunID)
		}
		for _, forbidden := range append([]string{spec.CardID, spec.Arm}, forbiddenFragments...) {
			if forbidden == "" {
				continue
			}
			if strings.Contains(cfg.RunID, forbidden) || strings.Contains(cfg.BranchName(), forbidden) {
				t.Fatalf("wrapper id/branch leaks %q: id=%q branch=%q", forbidden, cfg.RunID, cfg.BranchName())
			}
		}
		cfg.WorkDir = t.TempDir()
		taskPath, err := writeTaskFile(cfg)
		if err != nil {
			t.Fatalf("writeTaskFile(%s, %s): %v", spec.CardID, spec.Arm, err)
		}
		taskRaw, err := os.ReadFile(taskPath)
		if err != nil {
			t.Fatal(err)
		}
		task := string(taskRaw)
		if strings.Contains(task, "golden-G-") || strings.Contains(task, spec.RunID) {
			t.Fatalf("task file for %s/%s contains a readable or host-side run id", spec.CardID, spec.Arm)
		}
		for _, entry := range rawEnv {
			if strings.Contains(entry, spec.RunID) {
				t.Fatalf("wrapper env for %s/%s contains the host-side run id in %q", spec.CardID, spec.Arm, entry)
			}
		}
		if !strings.Contains(task, "on branch `agentarch/run-"+spec.WrapperRunID+"`") {
			t.Fatalf("task file for %s/%s does not use the opaque wrapper branch: %s", spec.CardID, spec.Arm, task)
		}
		byRun[spec.RunID] = rendered{
			spec: spec, task: task, env: env, wrapper: cfg.RunID,
			hasBlock: strings.Contains(task, lessonsSectionHeading),
		}
	}

	// Group by card and repetition so off/on/negative are compared pairwise.
	groups := make(map[string]map[string]rendered)
	for _, item := range byRun {
		key := fmt.Sprintf("%s#%d", item.spec.CardID, item.spec.Repetition)
		if groups[key] == nil {
			groups[key] = make(map[string]rendered)
		}
		groups[key][item.spec.Arm] = item
	}
	onLessons := bundle.Lessons["on"]
	negativeLessons := bundle.Lessons["negative"]
	checkedPairs := 0
	for key, arms := range groups {
		off, ok := arms["off"]
		if !ok {
			t.Fatalf("%s has no off arm", key)
		}
		if off.hasBlock {
			t.Fatalf("%s off task file contains a lessons section", key)
		}
		if len(arms) != 2 && len(arms) != 3 {
			t.Fatalf("%s has %d arms, want 2 or 3", key, len(arms))
		}
		for arm, item := range arms {
			if arm == "off" {
				continue
			}
			checkedPairs++
			if item.spec.WrapperRunID != off.spec.WrapperRunID || item.wrapper != off.wrapper {
				t.Fatalf("%s arm %s wrapper id %q differs from off %q", key, arm, item.wrapper, off.wrapper)
			}
			if !item.hasBlock {
				t.Fatalf("%s arm %s task file is missing the lessons section", key, arm)
			}
			if got := stripLessonsSection(item.task); got != off.task {
				t.Fatalf("%s arm %s task file differs from off outside the lessons block:\n--- got ---\n%s\n--- want ---\n%s", key, arm, got, off.task)
			}
			if err := compareWrapperEnvs(off.env, item.env, "OPENAI_API_KEY", "AGENTARCH_GITHUB_API", "AGENTARCH_LESSONS"); err != nil {
				t.Fatalf("%s off/%s wrapper env differs beyond key, local GitHub port and lessons: %v", key, arm, err)
			}
			if item.env["AGENTARCH_RUN_ID"] != off.env["AGENTARCH_RUN_ID"] {
				t.Fatalf("%s off/%s AGENTARCH_RUN_ID differs: %q vs %q", key, arm, off.env["AGENTARCH_RUN_ID"], item.env["AGENTARCH_RUN_ID"])
			}
			if arm == "on" {
				for _, lesson := range onLessons {
					if !strings.Contains(item.task, lesson.ID) {
						t.Fatalf("%s on task file missing lesson %s", key, lesson.ID)
					}
				}
				for _, lesson := range negativeLessons {
					if strings.Contains(item.task, lesson.ID) {
						t.Fatalf("%s on task file leaked negative lesson %s", key, lesson.ID)
					}
				}
			}
			if arm == "negative" {
				for _, lesson := range negativeLessons {
					if !strings.Contains(item.task, lesson.ID) {
						t.Fatalf("%s negative task file missing lesson %s", key, lesson.ID)
					}
				}
				for _, lesson := range onLessons {
					if strings.Contains(item.task, lesson.ID) {
						t.Fatalf("%s negative task file leaked on lesson %s", key, lesson.ID)
					}
				}
			}
		}
	}
	if checkedPairs == 0 {
		t.Fatal("no arm pairs were checked")
	}
}
