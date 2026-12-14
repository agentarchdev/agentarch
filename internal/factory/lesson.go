package factory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// loadLessons reads the optional lessons/ directory of one workspace. One YAML
// file holds one lesson named after its id. Every finding names the file and
// field; the file cap uses the specification's publish message so pruning is
// the instructed fix.
func loadLessons(dir, workspace string, squad *Squad) ([]lesson.Lesson, []error) {
	lessonsDir := filepath.Join(dir, "lessons")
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
		errs = append(errs, validateLessonFile(path, fileID, workspace, roles, stages, &decoded)...)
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
			"workspace lessons total %d bytes, at most %d bytes", total, lesson.MaxWorkspaceBytes))
		return nil, errs
	}

	edges := make(map[string]string, len(parsed))
	for _, item := range parsed {
		if item.lesson.Supersedes == "" || item.lesson.Supersedes == item.lesson.ID {
			continue
		}
		if _, ok := origin[item.lesson.Supersedes]; !ok {
			errs = append(errs, fieldError(item.path, "supersedes",
				"unknown lesson %q; supersedes must name a lesson in this workspace",
				item.lesson.Supersedes))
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

// validateLessonFile applies every schema rule to one decoded lesson.
func validateLessonFile(path, fileID, workspace string, roles, stages map[string]bool, item *lesson.Lesson) []error {
	var errs []error
	if err := lesson.CheckID(item.ID); err != nil {
		errs = append(errs, fieldError(path, "id", "%s", err))
	} else if item.ID != fileID {
		errs = append(errs, fieldError(path, "id",
			"id %q must match the filename %q", item.ID, fileID+".yaml"))
	}
	switch {
	case item.Workspace == "":
		errs = append(errs, fieldError(path, "workspace", "is required"))
	case item.Workspace != workspace:
		errs = append(errs, fieldError(path, "workspace",
			"workspace %q must match the workspace folder %q", item.Workspace, workspace))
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
		for _, violation := range lesson.CheckSource(index, source) {
			errs = append(errs, fieldError(path, violation.Field, "%s", violation.Message))
		}
	}
	for _, violation := range lesson.LintText(item.Text) {
		errs = append(errs, fieldError(path, violation.Field, "%s", violation.Message))
	}
	for _, violation := range lesson.CheckTimes(item.CreatedAt, item.ExpiresAt) {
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
// LessonRef and kept out of the snapshot version payload.
func lessonDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
