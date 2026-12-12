package factory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Skill content bounds. Kubernetes caps one object at 1 MiB; these leave room
// for the ConfigMap's metadata and our index. A skill that needs more or needs
// binaries belongs in the runtime image.
const (
	MaxSkillBytes           = 256 * 1024
	MaxWorkspaceSkillsBytes = 768 * 1024
	SkillFileName           = "SKILL.md"
)

// Skill is one workspace skill: its validated files and their content digest.
// Files are keyed by a slash-separated path relative to the skill directory.
type Skill struct {
	Name   string
	Digest string
	Files  map[string][]byte
}

// loadSkills reads the optional skills/ directory of one workspace. Every
// directory under it is a skill and is validated even when no agent names it,
// so a bad merge fails review rather than the first run that selects it.
func loadSkills(dir, workspace string) (map[string]Skill, []error) {
	skillsDir := filepath.Join(dir, "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []error{fieldError(skillsDir, "", "%v", err)}
	}

	var (
		skills map[string]Skill
		errs   []error
		total  int
	)
	for _, entry := range entries {
		name := entry.Name()
		skillPath := filepath.Join(skillsDir, name)
		if !entry.IsDir() {
			errs = append(errs, fieldError(skillPath, "",
				"must be a directory named after the skill"))
			continue
		}
		if err := validateName(skillPath, "skill", name); err != nil {
			errs = append(errs, err)
		}
		files, size, skillErrs := readSkillFiles(skillPath)
		errs = append(errs, skillErrs...)
		if len(skillErrs) > 0 {
			continue
		}
		total += size
		if size > MaxSkillBytes {
			errs = append(errs, fieldError(skillPath, "",
				"skill content is %s, at most %s", kibibytes(size), kibibytes(MaxSkillBytes)))
			continue
		}
		if _, ok := files[SkillFileName]; !ok {
			errs = append(errs, fieldError(skillPath, "", "contains no %s", SkillFileName))
			continue
		}
		if skills == nil {
			skills = make(map[string]Skill)
		}
		skills[name] = Skill{Name: name, Digest: skillDigest(files), Files: files}
	}
	if total > MaxWorkspaceSkillsBytes {
		errs = append(errs, fieldError(skillsDir, "",
			"workspace skill content is %s, at most %s",
			kibibytes(total), kibibytes(MaxWorkspaceSkillsBytes)))
	}
	// A workspace-level finding invalidates the whole set: publishing part of
	// an over-budget tree would lose a skill silently.
	if total > MaxWorkspaceSkillsBytes {
		return nil, errs
	}
	return skills, errs
}

// readSkillFiles walks one skill directory without following symlinks. Only
// regular UTF-8 files are accepted, and every path stays inside the skill.
func readSkillFiles(dir string) (map[string][]byte, int, []error) {
	var (
		files map[string][]byte
		size  int
		errs  []error
	)
	walkErr := filepath.WalkDir(dir, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, fieldError(current, "", "%v", err))
			return nil
		}
		if current == dir {
			return nil
		}
		relative, relErr := filepath.Rel(dir, current)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			errs = append(errs, fieldError(dir, "", "path %q escapes the skill directory", relative))
			return nil
		}
		relative = filepath.ToSlash(relative)
		if entry.Type()&fs.ModeSymlink != 0 {
			errs = append(errs, fieldError(dir, "", "only regular files are allowed, found symlink %q", relative))
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			errs = append(errs, fieldError(current, "", "%v", infoErr))
			return nil
		}
		if !info.Mode().IsRegular() {
			errs = append(errs, fieldError(dir, "", "only regular files are allowed, found %s %q",
				fileKind(info.Mode()), relative))
			return nil
		}
		content, readErr := os.ReadFile(current)
		if readErr != nil {
			errs = append(errs, fieldError(current, "", "%v", readErr))
			return nil
		}
		if !utf8.Valid(content) {
			errs = append(errs, fieldError(dir, "",
				"%q is not UTF-8 text; binaries belong in the runtime image", relative))
			return nil
		}
		if files == nil {
			files = make(map[string][]byte)
		}
		files[relative] = content
		size += len(content)
		return nil
	})
	if walkErr != nil {
		errs = append(errs, fieldError(dir, "", "%v", walkErr))
	}
	return files, size, errs
}

// skillDigest hashes the file names and contents in sorted order, so the same
// skill in a different checkout is the same version.
func skillDigest(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	hash := sha256.New()
	for _, name := range names {
		fmt.Fprintf(hash, "%s\x00%d\x00", name, len(files[name]))
		hash.Write(files[name])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// skillDigests reduces a workspace's skills to the name → content-digest map
// the snapshot payload covers.
func skillDigests(skills map[string]Skill) map[string]string {
	if len(skills) == 0 {
		return nil
	}
	digests := make(map[string]string, len(skills))
	for name, skill := range skills {
		digests[name] = skill.Digest
	}
	return digests
}

func fileKind(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "symlink"
	case mode&fs.ModeNamedPipe != 0:
		return "named pipe"
	case mode&fs.ModeSocket != 0:
		return "socket"
	case mode&fs.ModeDevice != 0:
		return "device"
	case mode&fs.ModeCharDevice != 0:
		return "character device"
	default:
		return "special file"
	}
}

func kibibytes(size int) string {
	kiB := (size + 1023) / 1024
	if kiB == 0 {
		return "0 KiB"
	}
	return fmt.Sprintf("%d KiB", kiB)
}
