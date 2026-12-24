package factory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v3"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// loadLessons reads the optional lessons/ directory of one workspace. One YAML
// file holds one lesson named after its id. Every finding names the file and
// field; the file cap uses the specification's publish message so pruning is
// the instructed fix.
func loadLessons(dir, workspace string, squad *Squad, now time.Time) ([]lesson.Lesson, []error) {
	roles := make(map[string]bool)
	stages := make(map[string]bool)
	if squad != nil {
		for _, member := range squad.Members {
			roles[member.Role] = true
		}
		for _, stage := range squad.Stages {
			stages[stage.Column] = true
		}
	}
	return loadLessonDir(filepath.Join(dir, "lessons"), workspace, roles, stages, now)
}

// loadSharedLessons reads the company-wide lessons/ directory at the
// configuration repository root. Shared lessons require workspace: "*" and are
// validated against every configured workspace's roles and stages.
func loadSharedLessons(source string, workspaces []Workspace, now time.Time) ([]lesson.Lesson, []error) {
	roles := make(map[string]bool)
	stages := make(map[string]bool)
	for _, workspace := range workspaces {
		if workspace.Squad == nil {
			continue
		}
		for _, member := range workspace.Squad.Members {
			roles[member.Role] = true
		}
		for _, stage := range workspace.Squad.Stages {
			stages[stage.Column] = true
		}
	}
	return loadLessonDir(filepath.Join(source, "lessons"), lesson.SharedWorkspace, roles, stages, now)
}

func loadLessonDir(lessonsDir, expectedWorkspace string, roles, stages map[string]bool, now time.Time) ([]lesson.Lesson, []error) {
	scope := "workspace"
	if expectedWorkspace == lesson.SharedWorkspace {
		scope = "shared"
	}
	entries, err := os.ReadDir(lessonsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []error{fieldError(lessonsDir, "", "%v", err)}
	}

	var (
		errs  []error
		paths []string
	)
	for _, entry := range entries {
		path := filepath.Join(lessonsDir, entry.Name())
		if entry.IsDir() {
			errs = append(errs, fieldError(path, "", "must be a YAML lesson file, found a directory"))
			continue
		}
		if filepath.Ext(entry.Name()) != ".yaml" {
			errs = append(errs, fieldError(path, "", "must be a YAML lesson file named <id>.yaml"))
			continue
		}
		paths = append(paths, path)
	}
	if len(paths) > lesson.MaxFiles {
		errs = append(errs, fieldError(lessonsDir, "",
			"%d lesson files, at most %d; prune before publishing",
			len(paths), lesson.MaxFiles))
		return nil, errs
	}

	type loadedLesson struct {
		path   string
		lesson lesson.Lesson
	}
	var (
		parsed []loadedLesson
		origin = make(map[string]string, len(paths))
		total  int
	)
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, fieldError(path, "", "%v", err))
			continue
		}
		total += len(raw)
		if len(raw) > lesson.MaxFileBytes {
			errs = append(errs, fieldError(path, "",
				"lesson file is %d bytes, at most %d bytes", len(raw), lesson.MaxFileBytes))
			continue
		}
		var decoded lesson.Lesson
		if err := decodeYAML(path, &decoded); err != nil {
			errs = append(errs, err)
			continue
		}
		fileID := strings.TrimSuffix(filepath.Base(path), ".yaml")
		errs = append(errs, validateLessonTimestampSyntax(path, raw)...)
		errs = append(errs, validateLessonFile(path, fileID, expectedWorkspace, roles, stages, &decoded, now)...)
		if decoded.ID != "" {
			if first, ok := origin[decoded.ID]; ok {
				errs = append(errs, fieldError(path, "id",
					"lesson id %q is also defined in %s", decoded.ID, first))
				continue
			}
			origin[decoded.ID] = path
		}
		decoded.Digest = lessonDigest(raw)
		parsed = append(parsed, loadedLesson{path: path, lesson: decoded})
	}
	if total > lesson.MaxWorkspaceBytes {
		errs = append(errs, fieldError(lessonsDir, "",
			"%s lessons total %d bytes, at most %d bytes", scope, total, lesson.MaxWorkspaceBytes))
		return nil, errs
	}

	edges := make(map[string]string, len(parsed))
	for _, item := range parsed {
		if item.lesson.Supersedes == "" || item.lesson.Supersedes == item.lesson.ID {
			continue
		}
		if _, ok := origin[item.lesson.Supersedes]; !ok {
			errs = append(errs, fieldError(item.path, "supersedes",
				"unknown lesson %q; supersedes must name a lesson in the same %s lessons directory",
				item.lesson.Supersedes, scope))
			continue
		}
		edges[item.lesson.ID] = item.lesson.Supersedes
	}
	for _, cycle := range lesson.SupersedesCycles(edges) {
		paths := make([]string, 0, len(cycle))
		for _, id := range cycle {
			paths = append(paths, origin[id])
		}
		errs = append(errs, fieldError(origin[cycle[0]], "supersedes",
			"supersedes cycle: %s", strings.Join(paths, " -> ")))
	}

	sort.Slice(parsed, func(i, j int) bool { return parsed[i].lesson.ID < parsed[j].lesson.ID })
	lessons := make([]lesson.Lesson, 0, len(parsed))
	for _, item := range parsed {
		lessons = append(lessons, item.lesson)
	}
	if len(lessons) == 0 {
		lessons = nil
	}
	return lessons, errs
}

// mergeSharedLessons combines one workspace's own lessons with the company-wide
// lessons, refusing an id that appears in both scopes.
func mergeSharedLessons(workspace string, own, shared []lesson.Lesson) ([]lesson.Lesson, []error) {
	if len(shared) == 0 {
		return own, nil
	}
	seen := make(map[string]string, len(own))
	for _, item := range own {
		seen[item.ID] = "workspace"
	}
	var errs []error
	for _, item := range shared {
		if origin, ok := seen[item.ID]; ok {
			errs = append(errs, fieldError("lessons/"+item.ID+".yaml", "id",
				"lesson id %q collides with a %s lesson in workspace %q", item.ID, origin, workspace))
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	combined := append(append([]lesson.Lesson(nil), own...), shared...)
	sort.Slice(combined, func(i, j int) bool { return combined[i].ID < combined[j].ID })
	return combined, nil
}

// validateLessonFile applies every schema rule to one decoded lesson. now is
// the loader's clock for future-timestamp checks.
func validateLessonFile(path, fileID, expectedWorkspace string, roles, stages map[string]bool, item *lesson.Lesson, now time.Time) []error {
	var errs []error
	for _, field := range []struct {
		name       string
		value      string
		allowSpace bool
	}{
		{"id", item.ID, false},
		{"workspace", item.Workspace, false},
		{"role", item.Role, true},
		{"trigger", item.Trigger, false},
		{"author", item.Author, false},
		{"supersedes", item.Supersedes, false},
	} {
		for _, violation := range lesson.CheckString(field.name, field.value, field.allowSpace) {
			errs = append(errs, fieldError(path, violation.Field, "%s", violation.Message))
		}
	}
	for index, stage := range item.AppliesTo.Stages {
		field := fmt.Sprintf("applies_to.stages[%d]", index)
		for _, violation := range lesson.CheckString(field, stage, true) {
			errs = append(errs, fieldError(path, violation.Field, "%s", violation.Message))
		}
	}
	if err := lesson.CheckID(item.ID); err != nil {
		errs = append(errs, fieldError(path, "id", "%s", err))
	} else if item.ID != fileID {
		errs = append(errs, fieldError(path, "id",
			"id %q must match the filename %q", item.ID, fileID+".yaml"))
	}
	switch {
	case item.Workspace == "":
		errs = append(errs, fieldError(path, "workspace", "is required"))
	case item.Workspace != expectedWorkspace:
		if expectedWorkspace == lesson.SharedWorkspace {
			errs = append(errs, fieldError(path, "workspace",
				"shared lesson workspace must be %q, got %q", lesson.SharedWorkspace, item.Workspace))
		} else {
			errs = append(errs, fieldError(path, "workspace",
				"workspace %q must match the workspace folder %q", item.Workspace, expectedWorkspace))
		}
	}
	if err := lesson.CheckRole(item.Role, roles); err != nil {
		errs = append(errs, fieldError(path, "role", "%s", err))
	}
	if err := lesson.CheckTrigger(item.Trigger); err != nil {
		errs = append(errs, fieldError(path, "trigger", "%s", err))
	}
	for index, stage := range item.AppliesTo.Stages {
		if err := lesson.CheckStage(stage, stages); err != nil {
			errs = append(errs, fieldError(path,
				fmt.Sprintf("applies_to.stages[%d]", index), "%s", err))
		}
	}
	for index, pattern := range item.AppliesTo.Paths {
		if err := lesson.CheckPath(pattern); err != nil {
			errs = append(errs, fieldError(path,
				fmt.Sprintf("applies_to.paths[%d]", index), "%s", err))
		}
	}
	if len(item.Sources) == 0 {
		errs = append(errs, fieldError(path, "sources", "must contain at least one source"))
	}
	for index, source := range item.Sources {
		for _, violation := range lesson.CheckSource(index, source, now) {
			errs = append(errs, fieldError(path, violation.Field, "%s", violation.Message))
		}
	}
	for _, violation := range lesson.LintText(item.Text) {
		errs = append(errs, fieldError(path, violation.Field, "%s", violation.Message))
	}
	for _, violation := range lesson.CheckTimes(item.CreatedAt, item.ExpiresAt, now) {
		errs = append(errs, fieldError(path, violation.Field, "%s", violation.Message))
	}
	if err := lesson.CheckAuthor(item.Author); err != nil {
		errs = append(errs, fieldError(path, "author", "%s", err))
	}
	if err := lesson.CheckSupersedes(item.ID, item.Supersedes); err != nil {
		errs = append(errs, fieldError(path, "supersedes", "%s", err))
	}
	return errs
}

// lessonDigest is the sha256 of the raw lesson file, carried on the Lesson for
// LessonRef and included in the snapshot payload, so any byte change to the
// file publishes a new immutable snapshot version.
func lessonDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// validateLessonTimestampSyntax enforces RFC 3339 on the raw YAML scalars for
// created_at, expires_at and sources[].reviewed_at. The YAML decoder accepts a
// date-only value such as 2026-12-01 as midnight UTC, so the raw scalar is
// checked before trusting the decoded time.Time. Missing fields are left to
// the required-field validators.
func validateLessonTimestampSyntax(path string, raw []byte) []error {
	var document yaml.Node
	if err := yaml.Unmarshal(raw, &document); err != nil || len(document.Content) == 0 {
		return nil
	}
	root := resolveAlias(document.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	var errs []error
	check := func(field string, node *yaml.Node) {
		node = resolveAlias(node)
		if node == nil || node.Kind != yaml.ScalarNode || node.Value == "" || node.Tag == "!!null" {
			return
		}
		if _, err := lesson.ParseTimestamp(node.Value); err != nil {
			errs = append(errs, fieldError(path, field, "%s", err))
		}
	}
	for _, node := range mappingValues(root, "created_at", 0) {
		check("created_at", node)
	}
	for _, node := range mappingValues(root, "expires_at", 0) {
		check("expires_at", node)
	}
	for _, list := range mappingValues(root, "sources", 0) {
		list = resolveAlias(list)
		if list == nil || list.Kind != yaml.SequenceNode {
			continue
		}
		for index, item := range list.Content {
			for _, node := range mappingValues(item, "reviewed_at", 0) {
				check(fmt.Sprintf("sources[%d].reviewed_at", index), node)
			}
		}
	}
	return errs
}

// resolveAlias follows a YAML alias to its anchored node.
func resolveAlias(node *yaml.Node) *yaml.Node {
	for depth := 0; node != nil && node.Kind == yaml.AliasNode && depth < 8; depth++ {
		node = node.Alias
	}
	if node != nil && node.Kind == yaml.AliasNode {
		return nil
	}
	return node
}

// mappingValues returns every value for key in a mapping node, including
// entries inherited through a YAML merge key.
func mappingValues(node *yaml.Node, key string, depth int) []*yaml.Node {
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.MappingNode || depth > 8 {
		return nil
	}
	var values []*yaml.Node
	for index := 0; index+1 < len(node.Content); index += 2 {
		name, value := node.Content[index], node.Content[index+1]
		if name.Value == key {
			values = append(values, value)
			continue
		}
		if name.Value != "<<" {
			continue
		}
		merged := resolveAlias(value)
		if merged == nil {
			continue
		}
		switch merged.Kind {
		case yaml.MappingNode:
			values = append(values, mappingValues(merged, key, depth+1)...)
		case yaml.SequenceNode:
			for _, item := range merged.Content {
				values = append(values, mappingValues(item, key, depth+1)...)
			}
		}
	}
	return values
}
