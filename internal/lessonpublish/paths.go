package lessonpublish

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

var (
	workspacePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	branchPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
)

// ValidateWorkspace rejects a workspace name that could escape its folder or
// cannot be a configuration folder. Workspace ids are single path segments.
func ValidateWorkspace(workspace string) error {
	if workspace == "" {
		return errors.New("lessonpublish: workspace is required")
	}
	if workspace != strings.TrimSpace(workspace) || workspace == "." || workspace == ".." ||
		!workspacePattern.MatchString(workspace) {
		return fmt.Errorf("lessonpublish: workspace %q is not a safe folder name", workspace)
	}
	return nil
}

// lessonDir is the repository folder holding one scope's lesson files. The
// shared scope lives at the configuration root so the loader copies it into
// every workspace; workspace scopes live under their workspace folder.
func lessonDir(workspace string) string {
	if workspace == lesson.SharedWorkspace {
		return "lessons"
	}
	return workspace + "/lessons"
}

// ValidateRepoPath requires a clean repository-relative file path: no leading
// slash, no backslash, no dot segments and no control characters.
func ValidateRepoPath(filePath string) error {
	if filePath == "" || filePath != strings.TrimSpace(filePath) {
		return errors.New("lessonpublish: file path is required")
	}
	if strings.ContainsAny(filePath, "\\\x00\r\n:") {
		return fmt.Errorf("lessonpublish: file path %q contains an unsafe character", filePath)
	}
	if strings.HasPrefix(filePath, "/") {
		return fmt.Errorf("lessonpublish: file path %q must be repository-relative", filePath)
	}
	cleaned := path.Clean(filePath)
	if cleaned != filePath || cleaned == "." || strings.HasPrefix(cleaned, "../") || cleaned == ".." {
		return fmt.Errorf("lessonpublish: file path %q is not a clean repository-relative path", filePath)
	}
	for _, segment := range strings.Split(filePath, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("lessonpublish: file path %q contains an unsafe segment", filePath)
		}
	}
	return nil
}

// ValidateBranch checks the branch name the publisher writes. The token is
// scoped to one repository, but a malformed ref can still make GitHub reject
// or reinterpret a push, so the branch is checked before any API call.
func ValidateBranch(branch string) error {
	if branch == "" || branch != strings.TrimSpace(branch) {
		return errors.New("lessonpublish: branch is required")
	}
	if !branchPattern.MatchString(branch) || strings.Contains(branch, "..") ||
		strings.Contains(branch, "//") || strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") || strings.Contains(branch, "@{") {
		return fmt.Errorf("lessonpublish: branch %q is not a safe branch name", branch)
	}
	for _, segment := range strings.Split(branch, "/") {
		if segment == "" || segment == "." || segment == ".." ||
			strings.HasPrefix(segment, ".") || strings.HasSuffix(segment, ".lock") {
			return fmt.Errorf("lessonpublish: branch %q has an unsafe segment", branch)
		}
	}
	return nil
}

// LessonID derives the deterministic lesson id from a rejection id:
// L- followed by 16 uppercase hex characters, inside the schema's 10-32
// uppercase alphanumeric bound.
func LessonID(rejectionID string) (string, error) {
	id := strings.TrimSpace(rejectionID)
	if id == "" {
		return "", errors.New("lessonpublish: rejection id is required")
	}
	if id != strings.TrimSpace(rejectionID) || strings.ContainsAny(id, " \t\r\n\x00") {
		return "", errors.New("lessonpublish: rejection id contains whitespace or a control character")
	}
	sum := sha256.Sum256([]byte("agentarch-lesson:" + id))
	value := "L-" + strings.ToUpper(hex.EncodeToString(sum[:8]))
	if err := lesson.CheckID(value); err != nil {
		return "", fmt.Errorf("lessonpublish: derived lesson id is invalid: %w", err)
	}
	return value, nil
}

// LessonPath is the fixed <workspace>/lessons/<id>.yaml path. Both inputs are
// validated and the result is cleaned again, so no input can escape the
// configuration workspace.
func LessonPath(workspace, lessonID string) (string, error) {
	if err := ValidateWorkspace(workspace); err != nil {
		return "", err
	}
	if err := lesson.CheckID(lessonID); err != nil {
		return "", fmt.Errorf("lessonpublish: lesson id: %w", err)
	}
	filePath := workspace + "/lessons/" + lessonID + ".yaml"
	if err := ValidateRepoPath(filePath); err != nil {
		return "", err
	}
	return filePath, nil
}

// BranchForRejection is the deterministic branch for one rejection:
// agentarch/lesson-<rejection id>.
func BranchForRejection(rejectionID string) (string, error) {
	id := strings.TrimSpace(rejectionID)
	if id == "" || strings.ContainsAny(id, " \t\r\n\x00") {
		return "", errors.New("lessonpublish: rejection id is required")
	}
	branch := "agentarch/lesson-" + id
	if err := ValidateBranch(branch); err != nil {
		return "", err
	}
	return branch, nil
}

// normalizeText lowercases, strips punctuation and collapses whitespace so
// punctuation-only edits do not create a duplicate lesson. Punctuation becomes
// a word separator, so "unknown-key" and "unknown key" share one signature.
func normalizeText(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func lessonSignature(role, trigger, text string) string {
	return strings.TrimSpace(role) + "\x00" + strings.TrimSpace(trigger) + "\x00" + normalizeText(text)
}

// sameScope compares applies_to.stages and applies_to.paths as sets. Order
// and duplicates do not change what a lesson applies to.
func sameScope(a, b lesson.AppliesTo) bool {
	return sameStringSet(a.Stages, b.Stages) && sameStringSet(a.Paths, b.Paths)
}

func sameStringSet(a, b []string) bool {
	left := make(map[string]bool, len(a))
	for _, value := range a {
		left[strings.TrimSpace(value)] = true
	}
	right := make(map[string]bool, len(b))
	for _, value := range b {
		right[strings.TrimSpace(value)] = true
	}
	if len(left) != len(right) {
		return false
	}
	for value := range left {
		if !right[value] {
			return false
		}
	}
	return true
}
