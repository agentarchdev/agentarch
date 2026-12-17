package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSkillsVolume lays out the mounted ConfigMap as the platform publishes
// it: one index.json and content-addressed blobs, not a directory per skill.
func writeSkillsVolume(t *testing.T, skills map[string]map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	type entry struct {
		Digest string            `json:"digest"`
		Files  map[string]string `json:"files"`
	}
	index := struct {
		Skills map[string]entry `json:"skills"`
	}{Skills: make(map[string]entry, len(skills))}
	key := 0
	for name, files := range skills {
		entry := entry{Digest: "d-" + name, Files: make(map[string]string, len(files))}
		for path, content := range files {
			contentKey := "f" + string(rune('0'+key))
			key++
			entry.Files[path] = contentKey
			if err := os.WriteFile(filepath.Join(dir, contentKey), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		index.Skills[name] = entry
	}
	encoded, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMaterializeSkillsBuildsOnlyTheSelectedSkill(t *testing.T) {
	volume := writeSkillsVolume(t, map[string]map[string]string{
		"verify-platform-change": {
			"SKILL.md":         "Run the gate.\n",
			"scripts/check.sh": "echo ok\n",
		},
		"unselected": {"SKILL.md": "not for this run\n"},
	})
	work := t.TempDir()
	cfg := Config{
		WorkDir:    work,
		SkillsDir:  volume,
		SkillNames: []string{"verify-platform-change"},
	}

	root, err := MaterializeSkills(cfg)
	if err != nil {
		t.Fatalf("MaterializeSkills() unexpected error: %v", err)
	}
	wantRoot := filepath.Join(work, "skills")
	if root != wantRoot {
		t.Fatalf("root = %q, want %q", root, wantRoot)
	}
	content, err := os.ReadFile(filepath.Join(root, "verify-platform-change", "SKILL.md"))
	if err != nil || string(content) != "Run the gate.\n" {
		t.Fatalf("SKILL.md = %q, %v; want the blob content", content, err)
	}
	script, err := os.ReadFile(filepath.Join(root, "verify-platform-change", "scripts", "check.sh"))
	if err != nil || string(script) != "echo ok\n" {
		t.Fatalf("scripts/check.sh = %q, %v; want the nested file", script, err)
	}
	if _, err := os.Stat(filepath.Join(root, "unselected")); !os.IsNotExist(err) {
		t.Fatalf("unselected skill exists; want only the agent's selection")
	}

	cfg.SkillsRoot = root
	cfg.Model = "deepseek-flash"
	cfg.OpenAIBaseURL = "http://gateway/v1"
	raw, err := RenderHarnessConfig(cfg)
	if err != nil {
		t.Fatalf("RenderHarnessConfig() unexpected error: %v", err)
	}
	var rendered map[string]any
	if err := json.Unmarshal(raw, &rendered); err != nil {
		t.Fatal(err)
	}
	skills, _ := rendered["skills"].([]any)
	if len(skills) != 1 || skills[0] != root {
		t.Fatalf("skills = %v, want the materialized root", rendered["skills"])
	}
}

func TestMaterializeSkillsFailsOnAMissingSelection(t *testing.T) {
	volume := writeSkillsVolume(t, map[string]map[string]string{
		"other": {"SKILL.md": "other\n"},
	})
	_, err := MaterializeSkills(Config{
		WorkDir:    t.TempDir(),
		SkillsDir:  volume,
		SkillNames: []string{"verify-platform-change"},
	})
	if err == nil || !strings.Contains(err.Error(), `skill "verify-platform-change" is selected but missing`) {
		t.Fatalf("MaterializeSkills() error = %v, want the missing skill named", err)
	}
}

func TestMaterializeSkillsFailsWithoutASkillFile(t *testing.T) {
	volume := writeSkillsVolume(t, map[string]map[string]string{
		"broken": {"README.md": "no skill file\n"},
	})
	_, err := MaterializeSkills(Config{
		WorkDir:    t.TempDir(),
		SkillsDir:  volume,
		SkillNames: []string{"broken"},
	})
	if err == nil || !strings.Contains(err.Error(), `skill "broken" has no SKILL.md`) {
		t.Fatalf("MaterializeSkills() error = %v, want the missing SKILL.md named", err)
	}
}

func TestMaterializeSkillsRequiresTheVolume(t *testing.T) {
	_, err := MaterializeSkills(Config{WorkDir: t.TempDir(), SkillNames: []string{"verify-platform-change"}})
	if err == nil || !strings.Contains(err.Error(), "no skills volume is mounted") {
		t.Fatalf("MaterializeSkills() error = %v, want the missing volume named", err)
	}
}

func TestMaterializeSkillsRefusesAPathEscape(t *testing.T) {
	volume := writeSkillsVolume(t, map[string]map[string]string{
		"escape": {"SKILL.md": "ok\n", "../outside.md": "escaped\n"},
	})
	_, err := MaterializeSkills(Config{
		WorkDir:    t.TempDir(),
		SkillsDir:  volume,
		SkillNames: []string{"escape"},
	})
	if err == nil || !strings.Contains(err.Error(), "escapes the skill directory") {
		t.Fatalf("MaterializeSkills() error = %v, want the traversal refused", err)
	}
}

func TestRenderHarnessConfigRefusesUnmaterializedSkills(t *testing.T) {
	_, err := RenderHarnessConfig(Config{
		Model:         "deepseek-flash",
		OpenAIBaseURL: "http://gateway/v1",
		SkillNames:    []string{"verify-platform-change"},
	})
	if err == nil || !strings.Contains(err.Error(), "were not materialized") {
		t.Fatalf("RenderHarnessConfig() error = %v, want the missing materialization named", err)
	}
}

func TestConfigSplitsAndDeduplicatesSkillNames(t *testing.T) {
	env := map[string]string{
		"AGENTARCH_RUN_ID":        "id-1",
		"AGENTARCH_WORKSPACE":     "agentarch",
		"AGENTARCH_REPOSITORY":    "agentarchdev/agentarch",
		"AGENTARCH_MODEL":         "deepseek-flash",
		"AGENTARCH_CARD_TITLE":    "a card",
		"AGENTARCH_TASK":          "do the work",
		"OPENAI_BASE_URL":         "http://gateway/v1",
		"OPENAI_API_KEY":          "sk-test",
		"GIT_TOKEN":               "ghs-test",
		"AGENTARCH_SKILLS":        " verify-platform-change, go-testing ,verify-platform-change,",
		"AGENTARCH_SKILLS_DIR":    "/skills",
		"AGENTARCH_GATE_COMMANDS": `["true"]`,
	}
	cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, nil)
	if err != nil {
		t.Fatalf("ConfigFromEnv() unexpected error: %v", err)
	}
	want := []string{"verify-platform-change", "go-testing"}
	if len(cfg.SkillNames) != len(want) {
		t.Fatalf("SkillNames = %v, want %v", cfg.SkillNames, want)
	}
	for i := range want {
		if cfg.SkillNames[i] != want[i] {
			t.Fatalf("SkillNames = %v, want %v", cfg.SkillNames, want)
		}
	}
}
