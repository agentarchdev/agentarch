package factory

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Provenance identifies the checkout a source tree was loaded from.
//
// It is recorded beside the version, never inside it: the version is the
// digest of the resolved content, and two commits that resolve to the same
// content are one version. Provenance answers "which commit produced this
// version", not "what does the version mean".
type Provenance struct {
	// Repository is the checkout's origin remote, with credentials removed.
	Repository string `json:"repository,omitempty"`
	// Commit is the full commit hash the working tree is at.
	Commit string `json:"commit,omitempty"`
}

// Annotation keys the snapshot and pointer ConfigMaps carry. Annotations are
// mutable even on an immutable ConfigMap, so a re-sync can refresh them
// without rewriting the versioned data.
const (
	AnnotationRepository = "agentarch/factory.source.repository"
	AnnotationCommit     = "agentarch/factory.source.commit"
)

// commitPattern matches a SHA-1 or SHA-256 object id. git-sync and git only
// write a full id, so a short id or a symbol is never recorded as a commit.
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// Known reports whether any provenance was found.
func (p Provenance) Known() bool {
	return p.Repository != "" || p.Commit != ""
}

// String renders repository@commit for the sync output and logs. A missing
// half is "unknown" rather than being invented.
func (p Provenance) String() string {
	repository, commit := p.Repository, p.Commit
	if repository == "" {
		repository = "unknown"
	}
	if commit == "" {
		commit = "unknown"
	}
	return repository + "@" + commit
}

// annotations returns the object annotations for the known halves. It is
// empty when the source is not a checkout, so an untracked tree writes no
// misleading keys.
func (p Provenance) annotations() map[string]string {
	if !p.Known() {
		return nil
	}
	annotations := make(map[string]string, 2)
	if p.Repository != "" {
		annotations[AnnotationRepository] = p.Repository
	}
	if p.Commit != "" {
		annotations[AnnotationCommit] = p.Commit
	}
	return annotations
}

// readProvenance reads the checkout containing dir without running git: the
// control plane image has no git binary, and the sidecar leaves the metadata
// as files. An unreadable or absent checkout yields the zero value; it never
// fails the load, because a mounted tree without history is still valid
// configuration.
//
// Verified against registry.k8s.io/git-sync/git-sync:v4.4.0: with
// --root=/factory --link=source the sidecar keeps /factory/.git and makes
// /factory/source a symlink to .worktrees/<commit>; that worktree's .git file
// names a gitdir whose HEAD is the commit, and .git/config holds the remote.
func readProvenance(dir string) Provenance {
	gitdir, ok := findGitDir(dir)
	if !ok {
		return Provenance{}
	}
	common := commonDir(gitdir)
	return Provenance{
		Repository: readRepository(common),
		Commit:     readCommit(gitdir, common),
	}
}

// findGitDir walks up from dir to the checkout root. The first .git wins:
// either a directory (an ordinary checkout) or a file (a linked worktree,
// which is what git-sync writes).
func findGitDir(dir string) (string, bool) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	for {
		candidate := filepath.Join(absolute, ".git")
		info, err := os.Stat(candidate)
		if err == nil {
			if info.IsDir() {
				return candidate, true
			}
			raw, err := os.ReadFile(candidate)
			if err != nil {
				return "", false
			}
			return linkedGitDir(absolute, raw)
		}
		parent := filepath.Dir(absolute)
		if parent == absolute {
			return "", false
		}
		absolute = parent
	}
}

// linkedGitDir resolves the "gitdir: <path>" pointer of a worktree root. The
// path is relative to the worktree's real directory, so a --link symlink in
// front of it cannot move the resolution.
func linkedGitDir(dir string, raw []byte) (string, bool) {
	line := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(line, "gitdir:") {
		return "", false
	}
	target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if target == "" {
		return "", false
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return filepath.Clean(target), true
}

// commonDir is where shared refs and config live. A linked worktree points at
// the main repository through a commondir file; an ordinary checkout is its
// own common directory.
func commonDir(gitdir string) string {
	raw, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
	if err != nil {
		return gitdir
	}
	target := strings.TrimSpace(string(raw))
	if target == "" {
		return gitdir
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitdir, target)
	}
	return filepath.Clean(target)
}

// readCommit reads HEAD. git-sync checks the worktree out detached, so HEAD is
// the full hash; an ordinary checkout has a symbolic ref, which is resolved
// loose or through packed-refs.
func readCommit(gitdir, common string) string {
	raw, err := os.ReadFile(filepath.Join(gitdir, "HEAD"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	if strings.HasPrefix(line, "ref: ") {
		return readRef(common, strings.TrimSpace(strings.TrimPrefix(line, "ref: ")))
	}
	if commitPattern.MatchString(line) {
		return line
	}
	return ""
}

func readRef(common, ref string) string {
	if ref == "" || strings.Contains(ref, "..") {
		return ""
	}
	path := filepath.Join(common, filepath.FromSlash(ref))
	if raw, err := os.ReadFile(path); err == nil {
		if line := strings.TrimSpace(string(raw)); commitPattern.MatchString(line) {
			return line
		}
	}
	// A packed ref keeps the same id in packed-refs, one "<sha> <ref>" per line.
	raw, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == ref && commitPattern.MatchString(fields[0]) {
			return fields[0]
		}
	}
	return ""
}

// readRepository parses the origin remote from the checkout's config. A
// repository URL can embed a token; annotations are visible to anyone who can
// read the ConfigMap, so user info is stripped before it is recorded.
func readRepository(common string) string {
	raw, err := os.ReadFile(filepath.Join(common, "config"))
	if err != nil {
		return ""
	}
	section := ""
	fallback := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = line
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(strings.ToLower(key)) != "url" {
			continue
		}
		value = sanitizeRepository(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if section == `[remote "origin"]` {
			return value
		}
		if fallback == "" && strings.HasPrefix(section, "[remote ") {
			fallback = value
		}
	}
	return fallback
}

// sanitizeRepository drops credentials from an HTTP(S) remote and leaves the
// scp-like git@host:path form untouched.
func sanitizeRepository(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.User == nil {
		return raw
	}
	parsed.User = nil
	return parsed.String()
}
