package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// skillsRoot is where the wrapper materializes the selected skills inside the
// run's writable work volume. It is never the mounted ConfigMap: that volume
// holds an index and content-addressed blobs, not one directory per skill.
const skillsRootName = "skills"

// skillsIndex mirrors the manifest the platform publishes at
// <SkillsDir>/index.json. Kubernetes forbids "/" in a ConfigMap key, so a
// skill's files map a relative path to the key holding its content.
type skillsIndex struct {
	Skills map[string]skillsIndexEntry `json:"skills"`
}

type skillsIndexEntry struct {
	Digest string            `json:"digest"`
	Files  map[string]string `json:"files"`
}

// MaterializeSkills turns the mounted skills volume into the directory layout
// the harness expects, one directory per selected skill. It fails loudly when
// a selected skill is missing from the index or has no SKILL.md: pointing the
// harness at an empty directory would silently run without the workspace's
// instructions.
//
// An empty selection yields an empty root: a run exposes only the skills its
// agent named, not every skill the workspace happens to define.
func MaterializeSkills(cfg Config) (string, error) {
	if len(cfg.SkillNames) == 0 {
		return "", nil
	}
	if cfg.SkillsDir == "" {
		return "", fmt.Errorf(
			"skills %s are selected but no skills volume is mounted; AGENTARCH_SKILLS_DIR is empty",
			strings.Join(cfg.SkillNames, ", "),
		)
	}
	indexPath := filepath.Join(cfg.SkillsDir, "index.json")
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		return "", fmt.Errorf("read skills index %s: %w", indexPath, err)
	}
	var index skillsIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		return "", fmt.Errorf("decode skills index %s: %w", indexPath, err)
	}

	root := filepath.Join(cfg.WorkDir, skillsRootName)
	for _, name := range cfg.SkillNames {
		entry, ok := index.Skills[name]
		if !ok {
			return "", fmt.Errorf(
				"skill %q is selected but missing from %s; the workspace configuration and the mounted skills version disagree",
				name, indexPath,
			)
		}
		if _, ok := entry.Files["SKILL.md"]; !ok {
			return "", fmt.Errorf("skill %q has no SKILL.md in %s", name, indexPath)
		}
		for path, key := range entry.Files {
			content, err := readSkillBlob(cfg.SkillsDir, key)
			if err != nil {
				return "", fmt.Errorf("skill %q file %q: %w", name, path, err)
			}
			target, err := skillTarget(filepath.Join(root, name), path)
			if err != nil {
				return "", fmt.Errorf("skill %q file %q: %w", name, path, err)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", fmt.Errorf("create skill %q directory: %w", name, err)
			}
			if err := os.WriteFile(target, content, 0o644); err != nil {
				return "", fmt.Errorf("write skill %q file %q: %w", name, path, err)
			}
		}
	}
	return root, nil
}

// readSkillBlob reads one content key. The index is platform output, but a
// key with a separator could escape the mounted volume, so it is rejected.
func readSkillBlob(dir, key string) ([]byte, error) {
	if key == "" || key == "." || key == ".." || filepath.Base(key) != key {
		return nil, fmt.Errorf("invalid content key %q", key)
	}
	content, err := os.ReadFile(filepath.Join(dir, key))
	if err != nil {
		return nil, fmt.Errorf("read content %q: %w", key, err)
	}
	return content, nil
}

// skillTarget joins a skill's relative file path onto its directory, refusing
// an absolute path or a parent traversal.
func skillTarget(dir, path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("empty file path")
	}
	clean := filepath.Clean(path)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the skill directory", path)
	}
	target := filepath.Join(dir, clean)
	relative, err := filepath.Rel(dir, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the skill directory", path)
	}
	return target, nil
}
