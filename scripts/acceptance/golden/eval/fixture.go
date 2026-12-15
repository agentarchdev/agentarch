package eval

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Fixed commit metadata for the fixture repository. Every run builds the base
// commit from fixture/repo with these values, so the cards' base_commit is
// reproducible on every machine.
const (
	fixtureAuthorName  = "Golden Fixture"
	fixtureAuthorEmail = "fixture@example.com"
	fixtureCommitDate  = "2026-12-01T00:00:00Z"
	fixtureCommitMsg   = "golden fixture base"
)

// BuildOrigin copies the fixture template into workDir, commits it with fixed
// metadata, and publishes it to a local bare repository workDir/origin.git.
// It returns the bare repository path and the base commit SHA.
func BuildOrigin(ctx context.Context, templateDir, workDir string) (string, string, error) {
	templateDir, err := filepath.Abs(templateDir)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(templateDir)
	if err != nil {
		return "", "", fmt.Errorf("fixture template: %w", err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("fixture template %s is not a directory", templateDir)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return "", "", fmt.Errorf("create work directory: %w", err)
	}
	seed := filepath.Join(workDir, "seed")
	origin := filepath.Join(workDir, "origin.git")
	emptyHome := filepath.Join(workDir, "empty-home")
	_ = os.RemoveAll(seed)
	_ = os.RemoveAll(origin)
	_ = os.RemoveAll(emptyHome)
	if err := os.MkdirAll(emptyHome, 0o755); err != nil {
		return "", "", err
	}
	if err := copyTree(templateDir, seed); err != nil {
		return "", "", fmt.Errorf("copy fixture template: %w", err)
	}
	env := fixtureGitEnv(os.Environ(), emptyHome)
	run := func(dir string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = env
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			return out.Bytes(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
		}
		return out.Bytes(), nil
	}
	if _, err := run(seed, "init", "-q", "-b", "main"); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "add", "-A"); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false", "-c", "user.name="+fixtureAuthorName, "-c", "user.email="+fixtureAuthorEmail, "commit", "-q", "-m", fixtureCommitMsg); err != nil {
		return "", "", err
	}
	head, err := run(seed, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	baseCommit := strings.TrimSpace(string(head))
	if _, err := run(workDir, "init", "--bare", "-q", "-b", "main", origin); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "remote", "add", "origin", origin); err != nil {
		return "", "", err
	}
	if _, err := run(seed, "push", "-q", "origin", "main"); err != nil {
		return "", "", err
	}
	if err := os.RemoveAll(seed); err != nil {
		return "", "", err
	}
	return origin, baseCommit, nil
}

func fixtureGitEnv(base []string, home string) []string {
	env := make([]string, 0, len(base)+10)
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "GIT_") && name != "GIT_CONFIG_NOSYSTEM" {
			continue
		}
		if name == "HOME" {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"HOME="+home,
		"GIT_AUTHOR_NAME="+fixtureAuthorName,
		"GIT_AUTHOR_EMAIL="+fixtureAuthorEmail,
		"GIT_AUTHOR_DATE="+fixtureCommitDate,
		"GIT_COMMITTER_NAME="+fixtureAuthorName,
		"GIT_COMMITTER_EMAIL="+fixtureAuthorEmail,
		"GIT_COMMITTER_DATE="+fixtureCommitDate,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
	return env
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture contains non-regular file %s", rel)
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(filepath.Join(dst, rel), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(output, input); err != nil {
			output.Close()
			return err
		}
		return output.Close()
	})
}

// chmodTree makes a tree readable and writable by every user, because the
// coding-harness image runs as UID 65534 and must write its clone and push to
// the local bare origin.
func chmodTree(root string, mode os.FileMode) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Type().IsRegular() {
			return os.Chmod(path, mode)
		}
		return nil
	})
}
