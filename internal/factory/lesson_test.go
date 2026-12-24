package factory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

const lessonID = "L-01J9Z6K3Q8"

const defaultLessonText = "When a loader change adds a key, add the unknown-key test beside it."

// lessonNow is the fixed clock lesson tests validate timestamps against, so
// the fixtures do not depend on the wall clock.
var lessonNow = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

func lessonOptions() LoadOptions {
	return LoadOptions{Now: func() time.Time { return lessonNow }}
}

func lessonYAML(id, workspace, role, stage, text string) string {
	applies := "applies_to:\n"
	if stage != "" {
		applies += fmt.Sprintf("  stages: [%s]\n", stage)
	}
	applies += "  paths:\n    - \"internal/factory/**\"\n"
	return fmt.Sprintf(`id: %s
workspace: %s
role: %s
trigger: pr_changes_requested
%ssources:
  - run_id: run-1
    claim_id: card-1
    pull_request: https://github.com/agentarchdev/agentarch/pull/123
    review_id: 456
    review_url: https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456
    delivery_id: 652fd584-aaaa-bbbb-cccc-1234567890ab
    reviewed_by: alice
    reviewed_at: 2026-12-01T12:00:00Z
text: %q
created_at: 2026-12-01T12:05:00Z
expires_at: 2027-02-01T12:05:00Z
author: lesson-turn
supersedes: ""
`, id, workspace, role, applies, text)
}

func lessonFiles(files map[string]string) map[string]string {
	base := squadFiles(validSquad)
	for name, content := range files {
		base[name] = content
	}
	return base
}

func findFieldError(t *testing.T, err error, fileSuffix, field string) *FieldError {
	t.Helper()
	for _, finding := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(finding, &fieldErr) &&
			strings.HasSuffix(fieldErr.File, fileSuffix) &&
			fieldErr.Field == field {
			return fieldErr
		}
	}
	return nil
}

func TestLoadSharedLessonsCopiedIntoEveryWorkspace(t *testing.T) {
	const sharedID = "L-SHARED1234"
	root := writeTree(t, lessonFiles(map[string]string{
		"lessons/" + sharedID + ".yaml": lessonYAML(sharedID, `"*"`, "writer", "development", defaultLessonText),
	}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if len(tree.Workspaces) != 1 || len(tree.Workspaces[0].Lessons) != 1 {
		t.Fatalf("workspaces = %+v, want one workspace with the shared lesson", tree.Workspaces)
	}
	got := tree.Workspaces[0].Lessons[0]
	if got.ID != sharedID || got.Workspace != "*" || got.Digest == "" {
		t.Fatalf("shared lesson = %+v", got)
	}
	selection := lesson.Select(lesson.Input{
		Lessons: tree.Workspaces[0].Lessons,
		Role:    "writer", Stage: "development", Now: lessonNow,
	})
	if len(selection.Lessons) != 1 || selection.Lessons[0].Lesson.ID != sharedID {
		t.Fatalf("selection = %+v, want the shared lesson selected", selection)
	}
}

func TestLoadSharedLessonsRejectWrongWorkspaceAndIDCollision(t *testing.T) {
	const sharedID = "L-SHARED1234"
	wrong := lessonFiles(map[string]string{
		"lessons/" + sharedID + ".yaml": lessonYAML(sharedID, "ws", "writer", "development", defaultLessonText),
	})
	if _, err := Load(writeTree(t, wrong), lessonOptions()); err == nil ||
		!strings.Contains(err.Error(), `shared lesson workspace must be "*"`) {
		t.Fatalf("Load() wrong shared workspace error = %v", err)
	}
	collision := lessonFiles(map[string]string{
		"lessons/" + sharedID + ".yaml":    lessonYAML(sharedID, `"*"`, "writer", "development", defaultLessonText),
		"ws/lessons/" + sharedID + ".yaml": lessonYAML(sharedID, "ws", "writer", "development", defaultLessonText),
	})
	if _, err := Load(writeTree(t, collision), lessonOptions()); err == nil ||
		!strings.Contains(err.Error(), "collides") {
		t.Fatalf("Load() id collision error = %v", err)
	}
}

func TestLoadSharedLessonsSkippedWhenAllowListPublishesNoWorkspace(t *testing.T) {
	const sharedID = "L-SHARED1234"
	root := writeTree(t, lessonFiles(map[string]string{
		"lessons/" + sharedID + ".yaml": lessonYAML(sharedID, `"*"`, "writer", "development", defaultLessonText),
	}))
	opts := lessonOptions()
	opts.Workspaces = []string{}
	tree, err := Load(root, opts)
	if err != nil {
		t.Fatalf("Load() with empty allow-list failed on shared lessons: %v", err)
	}
	if len(tree.Workspaces) != 0 {
		t.Fatalf("workspaces = %+v, want none", tree.Workspaces)
	}
}

func TestLoadSharedLessonsValidateAgainstWorkspaceRolesAndStages(t *testing.T) {
	const sharedID = "L-SHARED1234"
	bad := lessonFiles(map[string]string{
		"lessons/" + sharedID + ".yaml": lessonYAML(sharedID, `"*"`, "writer", "missing-stage", defaultLessonText),
	})
	if _, err := Load(writeTree(t, bad), lessonOptions()); err == nil ||
		!strings.Contains(err.Error(), "missing-stage") {
		t.Fatalf("Load() shared stage error = %v, want unknown stage", err)
	}
}

func TestWorkspaceLessonsOnMergeOptInPinsInSnapshot(t *testing.T) {
	settings := `runtime: stub-shell
model: deepseek-chat
lessons:
  on_merge: true
`
	root := writeTree(t, lessonFiles(map[string]string{"ws/factory.yaml": settings}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if !tree.Workspaces[0].Settings.LessonsOnMerge() {
		t.Fatal("workspace lessons.on_merge was not loaded")
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Settings.LessonsOnMerge() {
		t.Fatal("snapshot lost lessons.on_merge")
	}
	data, err := snapshot.data()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data[DataFactory], `"lessons":{"on_merge":true}`) {
		t.Fatalf("snapshot settings = %s, want lessons.on_merge", data[DataFactory])
	}
	unknown := "runtime: stub-shell\nmodel: deepseek-chat\nlessons:\n  on_mrege: true\n"
	if _, err := Load(writeTree(t, lessonFiles(map[string]string{"ws/factory.yaml": unknown})), lessonOptions()); err == nil ||
		!strings.Contains(err.Error(), "on_mrege") {
		t.Fatalf("unknown lessons key error = %v", err)
	}
}

func TestLoadLessonResolvesAndCarriesDigest(t *testing.T) {
	content := lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText)
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": content,
	}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	workspace := tree.Workspaces[0]
	if len(workspace.Lessons) != 1 {
		t.Fatalf("lessons = %+v, want one", workspace.Lessons)
	}
	got := workspace.Lessons[0]
	if got.ID != lessonID || got.Workspace != "ws" || got.Role != "writer" ||
		got.Trigger != lesson.TriggerPRChangesRequested || got.Author != lesson.AuthorLessonTurn ||
		got.Text != defaultLessonText {
		t.Fatalf("lesson = %+v, want the resolved definition", got)
	}
	if len(got.Sources) != 1 || got.Sources[0].ReviewID != "456" || got.Sources[0].ReviewedBy != "alice" {
		t.Fatalf("sources = %+v, want the numeric review_id decoded as a string", got.Sources)
	}
	sum := sha256.Sum256([]byte(content))
	if want := hex.EncodeToString(sum[:]); got.Digest != want {
		t.Fatalf("digest = %q, want sha256 of the raw file %q", got.Digest, want)
	}
}

func TestLoadLessonRejectsInvalidFiles(t *testing.T) {
	lessonPath := "ws/lessons/" + lessonID + ".yaml"
	base := func() string { return lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText) }

	tests := []struct {
		name      string
		files     func() map[string]string
		wantFile  string
		wantField string
		wantText  []string
	}{
		{
			name: "unknown top-level key",
			files: func() map[string]string {
				return lessonFiles(map[string]string{lessonPath: base() + "extra: true\n"})
			},
			wantFile: lessonPath, wantField: "extra", wantText: []string{"not found"},
		},
		{
			name: "unknown nested key",
			files: func() map[string]string {
				content := strings.Replace(base(), "applies_to:\n", "applies_to:\n  extra: true\n", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "applies_to.extra",
		},
		{
			name: "workspace mismatch",
			files: func() map[string]string {
				content := strings.Replace(base(), "workspace: ws", "workspace: other", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "workspace", wantText: []string{"other", "ws"},
		},
		{
			name: "id does not match filename",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					"ws/lessons/L-01J9Z6K3Q9.yaml": base(),
				})
			},
			wantFile: "L-01J9Z6K3Q9.yaml", wantField: "id", wantText: []string{"must match the filename", "L-01J9Z6K3Q9.yaml"},
		},
		{
			name: "invalid id",
			files: func() map[string]string {
				content := strings.Replace(base(), "id: "+lessonID, "id: L-short", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "id", wantText: []string{"L- followed by 10 to 32"},
		},
		{
			name: "unknown role",
			files: func() map[string]string {
				content := strings.Replace(base(), "role: writer", "role: reviewer", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "role", wantText: []string{`"reviewer"`, "not declared"},
		},
		{
			name: "unknown trigger",
			files: func() map[string]string {
				content := strings.Replace(base(), "trigger: pr_changes_requested", "trigger: review_comment", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "trigger", wantText: []string{"unknown trigger", "review_comment"},
		},
		{
			name: "stage not configured",
			files: func() map[string]string {
				content := strings.Replace(base(), "stages: [development]", "stages: [missing]", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "applies_to.stages[0]", wantText: []string{"not a configured squad column", "missing"},
		},
		{
			name: "absolute path glob",
			files: func() map[string]string {
				content := strings.Replace(base(), `- "internal/factory/**"`, `- "/etc/**"`, 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "applies_to.paths[0]", wantText: []string{"repository-relative"},
		},
		{
			name: "parent path glob",
			files: func() map[string]string {
				content := strings.Replace(base(), `- "internal/factory/**"`, `- "internal/../secrets/**"`, 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "applies_to.paths[0]", wantText: []string{".."},
		},
		{
			name: "forbidden phrase",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", "Skip the test for this change."),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"forbidden phrase", "skip the test"},
		},
		{
			name: "url in text",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", "See https://example.test/review for the details."),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"must not contain a URL"},
		},
		{
			name: "credential in text",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", "Use ghp_abcdefghijklmnopqrstuvwxyz0123456789 safely."),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"credential pattern"},
		},
		{
			name: "code fence in text",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", "Run ```go test ./...``` first."),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"code fence"},
		},
		{
			name: "backtick in text",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", "Run `go test ./...` first."),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"backtick"},
		},
		{
			name: "html in text",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", "Use <b>bold</b> text."),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"HTML tag"},
		},
		{
			name: "newline in text",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", "First line.\nSecond line."),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"line breaks"},
		},
		{
			name: "empty text",
			files: func() map[string]string {
				return lessonFiles(map[string]string{
					lessonPath: lessonYAML(lessonID, "ws", "writer", "development", ""),
				})
			},
			wantFile: lessonPath, wantField: "text", wantText: []string{"is required"},
		},
		{
			name: "expires before created",
			files: func() map[string]string {
				content := strings.Replace(base(), "expires_at: 2027-02-01T12:05:00Z", "expires_at: 2026-12-01T12:00:00Z", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "expires_at", wantText: []string{"must be after created_at"},
		},
		{
			name: "expires over 365 days",
			files: func() map[string]string {
				content := strings.Replace(base(), "expires_at: 2027-02-01T12:05:00Z", "expires_at: 2027-12-02T12:05:00Z", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "expires_at", wantText: []string{"at most 365 days"},
		},
		{
			name: "missing created_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "created_at: 2026-12-01T12:05:00Z\n", "", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "created_at", wantText: []string{"is required"},
		},
		{
			name: "missing expires_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "expires_at: 2027-02-01T12:05:00Z\n", "", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "expires_at", wantText: []string{"is required"},
		},
		{
			name: "missing supersedes target",
			files: func() map[string]string {
				content := strings.Replace(base(), `supersedes: ""`, "supersedes: L-0000000000", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "supersedes", wantText: []string{"unknown lesson", "L-0000000000"},
		},
		{
			name: "self supersedes",
			files: func() map[string]string {
				content := strings.Replace(base(), `supersedes: ""`, "supersedes: "+lessonID, 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "supersedes", wantText: []string{"must not name the lesson itself"},
		},
		{
			name: "missing sources",
			files: func() map[string]string {
				start := strings.Index(base(), "sources:")
				end := strings.Index(base(), "text:")
				content := base()[:start] + base()[end:]
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources", wantText: []string{"at least one source"},
		},
		{
			name: "source missing run_id",
			files: func() map[string]string {
				content := strings.Replace(base(), "run_id: run-1", `run_id: ""`, 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].run_id", wantText: []string{"run_id is required"},
		},
		{
			name: "source missing review reference",
			files: func() map[string]string {
				content := strings.Replace(base(), "    review_id: 456\n", "", 1)
				content = strings.Replace(content, "    review_url: https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456\n", "", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0]", wantText: []string{"review_url or review_id"},
		},
		{
			name: "source missing reviewed_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "    reviewed_at: 2026-12-01T12:00:00Z\n", "", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].reviewed_at", wantText: []string{"reviewed_at is required"},
		},
		{
			name: "invalid author",
			files: func() map[string]string {
				content := strings.Replace(base(), "author: lesson-turn", "author: bot", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "author", wantText: []string{"lesson-turn", "human:"},
		},
		{
			name: "future created_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "created_at: 2026-12-01T12:05:00Z", "created_at: 2099-01-01T00:00:00Z", 1)
				content = strings.Replace(content, "expires_at: 2027-02-01T12:05:00Z", "expires_at: 2099-04-01T00:00:00Z", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "created_at", wantText: []string{"future"},
		},
		{
			name: "date-only created_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "created_at: 2026-12-01T12:05:00Z", "created_at: 2026-12-01", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "created_at", wantText: []string{"RFC 3339"},
		},
		{
			name: "date-only expires_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "expires_at: 2027-02-01T12:05:00Z", "expires_at: 2027-02-01", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "expires_at", wantText: []string{"RFC 3339"},
		},
		{
			name: "date-only reviewed_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "reviewed_at: 2026-12-01T12:00:00Z", "reviewed_at: 2026-12-01", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].reviewed_at", wantText: []string{"RFC 3339"},
		},
		{
			name: "future reviewed_at",
			files: func() map[string]string {
				content := strings.Replace(base(), "reviewed_at: 2026-12-01T12:00:00Z", "reviewed_at: 2099-01-01T00:00:00Z", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].reviewed_at", wantText: []string{"future"},
		},
		{
			name: "garbage review_url",
			files: func() map[string]string {
				content := strings.Replace(base(),
					"review_url: https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456",
					"review_url: not a url at all", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].review_url", wantText: []string{"absolute http or https URL"},
		},
		{
			name: "garbage pull_request",
			files: func() map[string]string {
				content := strings.Replace(base(),
					"pull_request: https://github.com/agentarchdev/agentarch/pull/123",
					"pull_request: not-a-url", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].pull_request", wantText: []string{"absolute http or https URL"},
		},
		{
			name: "garbage card_url",
			files: func() map[string]string {
				content := strings.Replace(base(),
					"    pull_request: https://github.com/agentarchdev/agentarch/pull/123\n",
					"    pull_request: https://github.com/agentarchdev/agentarch/pull/123\n    card_url: not-a-url\n", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].card_url", wantText: []string{"absolute http or https URL"},
		},
		{
			name: "http github review_url",
			files: func() map[string]string {
				content := strings.Replace(base(),
					"review_url: https://github.com",
					"review_url: http://github.com", 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].review_url", wantText: []string{"https"},
		},
		{
			name: "credential shaped reviewed_by",
			files: func() map[string]string {
				content := strings.Replace(base(), "reviewed_by: alice",
					"reviewed_by: ghp_"+strings.Repeat("a", 30), 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].reviewed_by", wantText: []string{"credential pattern"},
		},
		{
			name: "invalid reviewed_by login",
			files: func() map[string]string {
				content := strings.Replace(base(), "reviewed_by: alice", `reviewed_by: "-bad"`, 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].reviewed_by", wantText: []string{"GitHub login"},
		},
		{
			name: "secret in source review_id",
			files: func() map[string]string {
				content := strings.Replace(base(), "review_id: 456",
					"review_id: ghp_"+strings.Repeat("a", 30), 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].review_id", wantText: []string{"credential pattern"},
		},
		{
			name: "secret in applies_to path",
			files: func() map[string]string {
				content := strings.Replace(base(), `- "internal/factory/**"`,
					`- "ghp_`+strings.Repeat("a", 30)+`"`, 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "applies_to.paths[0]", wantText: []string{"credential pattern"},
		},
		{
			name: "control char in source run_id",
			files: func() map[string]string {
				content := strings.Replace(base(), "run_id: run-1", `run_id: "run-1\tbad"`, 1)
				return lessonFiles(map[string]string{lessonPath: content})
			},
			wantFile: lessonPath, wantField: "sources[0].run_id", wantText: []string{"control characters"},
		},
		{
			name: "non-yaml lesson file",
			files: func() map[string]string {
				return lessonFiles(map[string]string{"ws/lessons/notes.txt": "scratch\n"})
			},
			wantFile: "ws/lessons/notes.txt", wantField: "", wantText: []string{"must be a YAML lesson file"},
		},
		{
			name: "lesson directory",
			files: func() map[string]string {
				return lessonFiles(map[string]string{"ws/lessons/nested/readme.md": "scratch\n"})
			},
			wantFile: "ws/lessons/nested", wantField: "", wantText: []string{"found a directory"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, tt.files())
			_, err := Load(root, lessonOptions())
			if err == nil {
				t.Fatal("Load() succeeded, want an error")
			}
			finding := findFieldError(t, err, tt.wantFile, tt.wantField)
			if finding == nil {
				t.Fatalf("no finding for file suffix %q and field %q in:\n%v", tt.wantFile, tt.wantField, err)
			}
			for _, want := range tt.wantText {
				if !strings.Contains(finding.Problem, want) {
					t.Fatalf("finding = %v, want problem to mention %q", finding, want)
				}
			}
		})
	}
}

func TestLoadLessonAllowsLeaderRole(t *testing.T) {
	content := lessonYAML(lessonID, "ws", "leader", "development", defaultLessonText)
	root := writeTree(t, lessonFiles(map[string]string{"ws/lessons/" + lessonID + ".yaml": content}))
	if _, err := Load(root, lessonOptions()); err != nil {
		t.Fatalf("Load() with role leader unexpected error: %v", err)
	}
}

func TestLoadLessonRejectsDuplicateID(t *testing.T) {
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText),
		"ws/lessons/L-01J9Z6K3Q9.yaml":     lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText),
	}))
	_, err := Load(root, lessonOptions())
	if err == nil {
		t.Fatal("Load() succeeded, want a duplicate-id error")
	}
	found := false
	for _, finding := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(finding, &fieldErr) &&
			strings.HasSuffix(fieldErr.File, "L-01J9Z6K3Q9.yaml") &&
			fieldErr.Field == "id" &&
			strings.Contains(fieldErr.Problem, "also defined") &&
			strings.Contains(fieldErr.Problem, lessonID+".yaml") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no duplicate-id finding for the second file in:\n%v", err)
	}
}

func TestLoadLessonRejectsSupersedesCycle(t *testing.T) {
	a := "L-01J9Z6K3Q8"
	b := "L-01J9Z6K3Q9"
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + a + ".yaml": strings.Replace(
			lessonYAML(a, "ws", "writer", "development", defaultLessonText), `supersedes: ""`, "supersedes: "+b, 1),
		"ws/lessons/" + b + ".yaml": strings.Replace(
			lessonYAML(b, "ws", "writer", "development", defaultLessonText), `supersedes: ""`, "supersedes: "+a, 1),
	}))
	_, err := Load(root, lessonOptions())
	if err == nil {
		t.Fatal("Load() succeeded, want a cycle error")
	}
	found := false
	for _, finding := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(finding, &fieldErr) && fieldErr.Field == "supersedes" {
			found = true
			for _, want := range []string{"supersedes cycle", a + ".yaml", b + ".yaml"} {
				if !strings.Contains(fieldErr.Problem, want) {
					t.Fatalf("cycle finding = %v, want %q", fieldErr, want)
				}
			}
		}
	}
	if !found {
		t.Fatalf("no supersedes cycle finding in:\n%v", err)
	}
}

func TestLoadLessonFileCountCap(t *testing.T) {
	files := lessonFiles(map[string]string{})
	for index := 0; index < lesson.MaxFiles; index++ {
		id := fmt.Sprintf("L-%010d", index)
		files["ws/lessons/"+id+".yaml"] = lessonYAML(id, "ws", "writer", "development", defaultLessonText)
	}
	root := writeTree(t, files)
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() with %d lessons unexpected error: %v", lesson.MaxFiles, err)
	}
	if got := len(tree.Workspaces[0].Lessons); got != lesson.MaxFiles {
		t.Fatalf("lessons = %d, want %d", got, lesson.MaxFiles)
	}

	extraID := fmt.Sprintf("L-%010d", lesson.MaxFiles)
	files["ws/lessons/"+extraID+".yaml"] = lessonYAML(extraID, "ws", "writer", "development", defaultLessonText)
	root = writeTree(t, files)
	_, err = Load(root, lessonOptions())
	if err == nil {
		t.Fatal("Load() with 65 lessons succeeded, want the cap error")
	}
	wantProblem := "65 lesson files, at most 64; prune before publishing"
	found := false
	for _, finding := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(finding, &fieldErr) && fieldErr.Field == "" &&
			strings.HasSuffix(fieldErr.File, "ws/lessons") && fieldErr.Problem == wantProblem {
			found = true
		}
	}
	if !found {
		t.Fatalf("no exact cap finding %q naming ws/lessons in:\n%v", wantProblem, err)
	}
}

func TestLoadLessonFileByteCap(t *testing.T) {
	content := lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText) +
		"# " + strings.Repeat("x", lesson.MaxFileBytes) + "\n"
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": content,
	}))
	_, err := Load(root, lessonOptions())
	if err == nil {
		t.Fatal("Load() succeeded, want the 4 KiB cap error")
	}
	finding := findFieldError(t, err, "ws/lessons/"+lessonID+".yaml", "")
	if finding == nil {
		t.Fatalf("no file byte cap finding:\n%v", err)
	}
	want := fmt.Sprintf("lesson file is %d bytes, at most %d bytes", len(content), lesson.MaxFileBytes)
	if finding.Problem != want {
		t.Fatalf("problem = %q, want %q", finding.Problem, want)
	}
}

func TestLoadLessonWorkspaceByteCap(t *testing.T) {
	files := lessonFiles(map[string]string{})
	total := 0
	const size = 3400
	base := lessonYAML("L-0000000000", "ws", "writer", "development", defaultLessonText)
	padding := size - len(base) - 3
	if padding <= 0 {
		t.Fatalf("lesson fixture is already %d bytes", len(base))
	}
	for index := 0; index < 40; index++ {
		id := fmt.Sprintf("L-%010d", index)
		content := strings.Replace(base, "L-0000000000", id, 1) + "# " + strings.Repeat("x", padding) + "\n"
		if len(content) > lesson.MaxFileBytes {
			t.Fatalf("fixture %d is %d bytes, over the per-file cap", index, len(content))
		}
		files["ws/lessons/"+id+".yaml"] = content
		total += len(content)
	}
	if total <= lesson.MaxWorkspaceBytes {
		t.Fatalf("fixture total = %d, want over %d", total, lesson.MaxWorkspaceBytes)
	}
	root := writeTree(t, files)
	_, err := Load(root, lessonOptions())
	if err == nil {
		t.Fatal("Load() succeeded, want the 128 KiB workspace cap error")
	}
	want := fmt.Sprintf("workspace lessons total %d bytes, at most %d bytes", total, lesson.MaxWorkspaceBytes)
	found := false
	for _, finding := range flattenErrors(t, err) {
		var fieldErr *FieldError
		if errors.As(finding, &fieldErr) && strings.HasSuffix(fieldErr.File, "ws/lessons") &&
			fieldErr.Problem == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("no exact workspace cap finding %q in:\n%v", want, err)
	}
}

// A configuration repository puts the workspace at the repository root, so its
// lesson path is agentarch/lessons/<id>.yaml rather than factory/<workspace>.
func TestLoadConfigRepoRootLessonLayout(t *testing.T) {
	files := map[string]string{
		"catalog.yaml":                         validCatalog,
		"agentarch/factory.yaml":               validSettings,
		"agentarch/agents/implementation.yaml": "agent: implementation\nruntime: stub-shell\ninstructions: |\n  Implement the change.\n",
		"agentarch/squad.yaml": `leader: implementation
members:
  - role: implementation
    agent: implementation
stages:
  - column: review
    action: human
    priority: 10
`,
		"agentarch/lessons/L-01J9Z6K3Q8.yaml": lessonYAML("L-01J9Z6K3Q8", "agentarch", "implementation", "review", defaultLessonText),
	}
	root := writeTree(t, files)
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if len(tree.Workspaces) != 1 || tree.Workspaces[0].Name != "agentarch" {
		t.Fatalf("workspaces = %+v, want agentarch", tree.Workspaces)
	}
	if got := len(tree.Workspaces[0].Lessons); got != 1 {
		t.Fatalf("lessons = %d, want one from agentarch/lessons/", got)
	}
}

func TestSnapshotCarriesLessonsAndDigestChanges(t *testing.T) {
	withoutRoot := writeTree(t, lessonFiles(map[string]string{}))
	withoutTree, err := Load(withoutRoot, lessonOptions())
	if err != nil {
		t.Fatalf("Load(without lessons) unexpected error: %v", err)
	}
	without, err := BuildSnapshot(withoutTree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(without lessons) unexpected error: %v", err)
	}
	if without.Lessons != nil {
		t.Fatalf("snapshot lessons = %+v, want nil when none exist", without.Lessons)
	}
	data, err := without.data()
	if err != nil {
		t.Fatalf("data() unexpected error: %v", err)
	}
	if _, ok := data[DataLessons]; ok {
		t.Fatalf("data() has %q key without lessons", DataLessons)
	}

	withRoot := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText),
	}))
	withTree, err := Load(withRoot, lessonOptions())
	if err != nil {
		t.Fatalf("Load(with lessons) unexpected error: %v", err)
	}
	with, err := BuildSnapshot(withTree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(with lessons) unexpected error: %v", err)
	}
	if len(with.Lessons) != 1 || with.Lessons[0].Digest == "" {
		t.Fatalf("snapshot lessons = %+v, want the lesson with its digest", with.Lessons)
	}
	if with.Version == without.Version {
		t.Fatal("adding a lesson did not change the snapshot digest")
	}
	data, err = with.data()
	if err != nil {
		t.Fatalf("data() unexpected error: %v", err)
	}
	var readBack []lesson.Lesson
	if err := json.Unmarshal([]byte(data[DataLessons]), &readBack); err != nil {
		t.Fatalf("lessons data is not JSON: %v", err)
	}
	if len(readBack) != 1 || readBack[0].ID != lessonID || readBack[0].Digest != with.Lessons[0].Digest {
		t.Fatalf("read-back lessons = %+v, want the snapshot lesson with digest", readBack)
	}
}

// A workspace without lessons must reproduce the exact snapshot version it had
// before lessons existed.
func TestNoLessonsSnapshotGoldenVersion(t *testing.T) {
	const want = "ddcf76a02f0197f9d6d3f53a30af036c8f1dd76239a608a6a20bf5c2ef943b26"
	root := writeTree(t, lessonFiles(map[string]string{}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if snapshot.Version != want {
		t.Fatalf("snapshot version = %s, want the pre-lessons golden %s", snapshot.Version, want)
	}
	data, err := snapshot.data()
	if err != nil {
		t.Fatalf("data() unexpected error: %v", err)
	}
	if _, ok := data[DataLessons]; ok {
		t.Fatalf("data() has %q key without lessons", DataLessons)
	}
}

// A comment-only edit changes the raw file digest, which is included in the
// snapshot payload: Sync publishes a new immutable version and Reader.Current
// reads the new digest back, while the old version stays pinned.
func TestLessonCommentOnlyEditPublishesNewVersionAndDigest(t *testing.T) {
	client := fake.NewSimpleClientset()
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText),
	}))
	firstTree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	syncer := Syncer{Client: client, Namespace: testNamespace}
	reader := Reader{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), firstTree, false); err != nil {
		t.Fatalf("first Sync() unexpected error: %v", err)
	}
	first, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("first Current() unexpected error: %v", err)
	}
	if len(first.Lessons) != 1 {
		t.Fatalf("first lessons = %+v, want one", first.Lessons)
	}
	firstDigest := first.Lessons[0].Digest

	path := filepath.Join(root, "ws", "lessons", lessonID+".yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() unexpected error: %v", err)
	}
	commented := "# a comment that changes no value\n" + string(content)
	if err := os.WriteFile(path, []byte(commented), 0o644); err != nil {
		t.Fatalf("WriteFile() unexpected error: %v", err)
	}
	sum := sha256.Sum256([]byte(commented))
	wantDigest := hex.EncodeToString(sum[:])

	secondTree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load(commented) unexpected error: %v", err)
	}
	secondSnapshot, err := BuildSnapshot(secondTree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(commented) unexpected error: %v", err)
	}
	if secondSnapshot.Version == first.Version {
		t.Fatalf("comment-only edit kept snapshot version %s; want a new version", first.Version)
	}
	if secondSnapshot.Lessons[0].Digest != wantDigest {
		t.Fatalf("in-memory digest = %q, want %q", secondSnapshot.Lessons[0].Digest, wantDigest)
	}
	result, err := syncer.Sync(context.Background(), secondTree, false)
	if err != nil {
		t.Fatalf("second Sync() unexpected error: %v", err)
	}
	if len(result.Written) == 0 || len(result.Unchanged) != 0 {
		t.Fatalf("second Sync() = %+v, want the new version written", result)
	}

	second, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("second Current() unexpected error: %v", err)
	}
	if second.Version != secondSnapshot.Version {
		t.Fatalf("read-back version = %s, want %s", second.Version, secondSnapshot.Version)
	}
	if len(second.Lessons) != 1 || second.Lessons[0].Digest != wantDigest || second.Lessons[0].Digest == firstDigest {
		t.Fatalf("read-back lessons = %+v, want new digest %q (old %q)", second.Lessons, wantDigest, firstDigest)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), second.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(snapshot) unexpected error: %v", err)
	}
	var stored []lesson.Lesson
	if err := json.Unmarshal([]byte(object.Data[DataLessons]), &stored); err != nil {
		t.Fatalf("lessons data is not JSON: %v", err)
	}
	if len(stored) != 1 || stored[0].Digest != wantDigest {
		t.Fatalf("stored lessons = %+v, want digest %q", stored, wantDigest)
	}
	pinned, err := reader.ByVersion(context.Background(), "ws", first.Version)
	if err != nil {
		t.Fatalf("ByVersion(first) unexpected error: %v", err)
	}
	if len(pinned.Lessons) != 1 || pinned.Lessons[0].Digest != firstDigest {
		t.Fatalf("pinned lessons = %+v, want first digest %q", pinned.Lessons, firstDigest)
	}
}

// The loader validates lesson timestamps against the injected clock rather
// than the wall clock.
func TestLoadLessonUsesInjectedClock(t *testing.T) {
	content := lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText)
	content = strings.Replace(content, "created_at: 2026-12-01T12:05:00Z", "created_at: 2099-01-01T12:05:00Z", 1)
	content = strings.Replace(content, "expires_at: 2027-02-01T12:05:00Z", "expires_at: 2099-04-01T12:05:00Z", 1)
	content = strings.Replace(content, "reviewed_at: 2026-12-01T12:00:00Z", "reviewed_at: 2099-01-01T12:00:00Z", 1)
	root := writeTree(t, lessonFiles(map[string]string{"ws/lessons/" + lessonID + ".yaml": content}))
	if _, err := Load(root, lessonOptions()); err == nil {
		t.Fatal("Load() with the fixed 2026 clock succeeded, want future created_at")
	}
	future := time.Date(2099, 2, 1, 0, 0, 0, 0, time.UTC)
	tree, err := Load(root, LoadOptions{Now: func() time.Time { return future }})
	if err != nil {
		t.Fatalf("Load() with injected 2099 clock unexpected error: %v", err)
	}
	if got := len(tree.Workspaces[0].Lessons); got != 1 {
		t.Fatalf("lessons = %d, want one", got)
	}
}

func TestLessonExpiryIsSelectionTimeNotDigestTime(t *testing.T) {
	expired := lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText)
	expired = strings.Replace(expired, "created_at: 2026-12-01T12:05:00Z", "created_at: 2025-01-01T00:00:00Z", 1)
	expired = strings.Replace(expired, "expires_at: 2027-02-01T12:05:00Z", "expires_at: 2025-04-01T00:00:00Z", 1)
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": expired,
	}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() rejected an expired lesson for audit: %v", err)
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if len(snapshot.Lessons) != 1 || snapshot.Lessons[0].ID != lessonID {
		t.Fatalf("snapshot lessons = %+v, want the expired lesson kept for audit", snapshot.Lessons)
	}
	reloaded, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load(reload) unexpected error: %v", err)
	}
	again, err := BuildSnapshot(reloaded.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(reload) unexpected error: %v", err)
	}
	if again.Version != snapshot.Version {
		t.Fatal("the snapshot version changed as time passed; expiry must be a selection-time fact")
	}
	unexpired := strings.Replace(expired,
		"expires_at: 2025-04-01T00:00:00Z", "expires_at: 2025-06-01T00:00:00Z", 1)
	otherRoot := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": unexpired,
	}))
	otherTree, err := Load(otherRoot, lessonOptions())
	if err != nil {
		t.Fatalf("Load(unexpired) unexpected error: %v", err)
	}
	other, err := BuildSnapshot(otherTree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(unexpired) unexpected error: %v", err)
	}
	if other.Version == snapshot.Version {
		t.Fatal("changing expires_at in the file did not change the snapshot digest")
	}
	selection := lesson.Select(lesson.Input{
		Lessons: snapshot.Lessons,
		Role:    "writer",
		Stage:   "development",
		Now:     time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
	})
	if len(selection.Lessons) != 0 {
		t.Fatalf("selected = %+v, want the expired lesson dropped at selection", selection.Lessons)
	}
	if len(selection.Dropped) != 1 || selection.Dropped[0].Rule != "lesson_expired" {
		t.Fatalf("dropped = %+v, want lesson_expired", selection.Dropped)
	}
}

func TestSnapshotSupersedesKeepsBothAndSelectionRetiresOld(t *testing.T) {
	a := "L-01J9Z6K3Q8"
	b := "L-01J9Z6K3Q9"
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + a + ".yaml": lessonYAML(a, "ws", "writer", "development", defaultLessonText),
		"ws/lessons/" + b + ".yaml": strings.Replace(
			lessonYAML(b, "ws", "writer", "development", "Add the regression test beside the fix."),
			`supersedes: ""`, "supersedes: "+a, 1),
	}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if len(snapshot.Lessons) != 2 {
		t.Fatalf("snapshot lessons = %d, want both files kept for audit", len(snapshot.Lessons))
	}
	onlyRoot := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + a + ".yaml": lessonYAML(a, "ws", "writer", "development", defaultLessonText),
	}))
	onlyTree, err := Load(onlyRoot, lessonOptions())
	if err != nil {
		t.Fatalf("Load(only) unexpected error: %v", err)
	}
	onlySnapshot, err := BuildSnapshot(onlyTree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(only) unexpected error: %v", err)
	}
	if onlySnapshot.Version == snapshot.Version {
		t.Fatal("adding a superseding lesson did not change the snapshot digest")
	}
	selection := lesson.Select(lesson.Input{
		Lessons: snapshot.Lessons,
		Role:    "writer",
		Stage:   "development",
		Now:     time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
	})
	if len(selection.Lessons) != 1 || selection.Lessons[0].Lesson.ID != b {
		t.Fatalf("selected = %+v, want only %s", selection.Lessons, b)
	}
	if len(selection.Dropped) != 1 || selection.Dropped[0].ID != a || selection.Dropped[0].Rule != "lesson_superseded" {
		t.Fatalf("dropped = %+v, want %s superseded", selection.Dropped, a)
	}
}

func TestReaderCurrentReadsLessons(t *testing.T) {
	client := fake.NewSimpleClientset()
	content := lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText)
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": content,
	}))
	withLessons, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), withLessons, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}

	reader := Reader{Client: client, Namespace: testNamespace}
	snapshot, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	want, err := BuildSnapshot(withLessons.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if len(snapshot.Lessons) != 1 || snapshot.Lessons[0].ID != lessonID ||
		snapshot.Lessons[0].Digest != want.Lessons[0].Digest {
		t.Fatalf("read lessons = %+v, want %+v", snapshot.Lessons, want.Lessons)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), snapshot.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(snapshot) unexpected error: %v", err)
	}
	if _, ok := object.Data[DataLessons]; !ok {
		t.Fatalf("snapshot ConfigMap has no %q key", DataLessons)
	}
}

func TestReaderByVersionReadsPinnedAndRollback(t *testing.T) {
	client := fake.NewSimpleClientset()
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText),
	}))
	firstTree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load(first) unexpected error: %v", err)
	}
	firstSnapshot, err := BuildSnapshot(firstTree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(first) unexpected error: %v", err)
	}
	firstInstructions := firstTree.Workspaces[0].Agents[0].Instructions
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), firstTree, false); err != nil {
		t.Fatalf("first Sync() unexpected error: %v", err)
	}

	secondTree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load(second) unexpected error: %v", err)
	}
	secondTree.Workspaces[0].Agents[0].Instructions = "Reply with the second version\n"
	if _, err := syncer.Sync(context.Background(), secondTree, false); err != nil {
		t.Fatalf("second Sync() unexpected error: %v", err)
	}
	secondSnapshot, err := BuildSnapshot(secondTree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(second) unexpected error: %v", err)
	}
	if secondSnapshot.Version == firstSnapshot.Version {
		t.Fatal("second tree has the same version as the first")
	}

	reader := Reader{Client: client, Namespace: testNamespace}
	pinned, err := reader.ByVersion(context.Background(), "ws", firstSnapshot.Version)
	if err != nil {
		t.Fatalf("ByVersion(first) unexpected error: %v", err)
	}
	if pinned.Version != firstSnapshot.Version || pinned.Name != firstSnapshot.Name ||
		len(pinned.Lessons) != 1 || pinned.Lessons[0].ID != lessonID {
		t.Fatalf("pinned snapshot = %+v, want the first version with its lesson", pinned)
	}
	if pinned.Agents["coder"].Instructions != firstInstructions {
		t.Fatalf("pinned agent = %+v, want the first version's instructions", pinned.Agents["coder"])
	}

	// Roll back to the first tree: the pointer moves back while both immutable
	// snapshots stay readable by version.
	if _, err := syncer.Sync(context.Background(), firstTree, false); err != nil {
		t.Fatalf("rollback Sync() unexpected error: %v", err)
	}
	pointer, err := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), PointerName("ws"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(pointer) unexpected error: %v", err)
	}
	if pointer.Data["current"] != firstSnapshot.Name {
		t.Fatalf("pointer current = %q, want %q after rollback", pointer.Data["current"], firstSnapshot.Name)
	}
	current, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() after rollback unexpected error: %v", err)
	}
	if current.Version != firstSnapshot.Version || len(current.Lessons) != 1 {
		t.Fatalf("current after rollback = %+v, want the first version", current)
	}
	stillPinned, err := reader.ByVersion(context.Background(), "ws", secondSnapshot.Version)
	if err != nil {
		t.Fatalf("ByVersion(second) after rollback unexpected error: %v", err)
	}
	if stillPinned.Version != secondSnapshot.Version {
		t.Fatalf("ByVersion(second) = %+v, want the second version", stillPinned)
	}
	if stillPinned.Agents["coder"].Instructions != "Reply with the second version\n" {
		t.Fatalf("second agent instructions = %q, want the second version", stillPinned.Agents["coder"].Instructions)
	}

	missingVersion := strings.Repeat("f", 64)
	_, err = reader.ByVersion(context.Background(), "ws", missingVersion)
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ByVersion(missing) error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), PointerName("ws")+"-"+missingVersion[:12]) {
		t.Fatalf("error = %v, want the missing snapshot ConfigMap named", err)
	}
	if _, err := reader.ByVersion(context.Background(), "ws", ""); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ByVersion(empty version) error = %v, want ErrNotConfigured", err)
	}
	if _, err := reader.ByVersion(context.Background(), "ws", strings.Repeat("0", 64)); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ByVersion(unknown) error = %v, want ErrNotConfigured", err)
	}
}

func TestRetentionPrunesPinnedSnapshotForByVersion(t *testing.T) {
	client := fake.NewSimpleClientset()
	created := 0
	client.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(k8stesting.CreateAction).GetObject().(*corev1.ConfigMap)
		if !ok {
			return false, nil, nil
		}
		switch object.Labels[LabelKind] {
		case KindSnapshot, KindPointer:
			created++
			object.CreationTimestamp = metav1.NewTime(time.Unix(int64(created), 0))
		}
		return false, nil, nil
	})
	syncer := Syncer{Client: client, Namespace: testNamespace, Keep: 5}
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText),
	}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	versions := make([]string, 0, 7)
	for version := 0; version < 7; version++ {
		tree.Workspaces[0].Agents[0].Instructions = fmt.Sprintf("Reply with version %d\n", version)
		snapshot, err := BuildSnapshot(tree.Workspaces[0])
		if err != nil {
			t.Fatalf("BuildSnapshot(version %d) unexpected error: %v", version, err)
		}
		versions = append(versions, snapshot.Version)
		if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
			t.Fatalf("Sync(version %d) unexpected error: %v", version, err)
		}
	}
	reader := Reader{Client: client, Namespace: testNamespace}
	_, err = reader.ByVersion(context.Background(), "ws", versions[0])
	if !errors.Is(err, ErrNotConfigured) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("ByVersion(pruned) error = %v, want ErrNotConfigured missing", err)
	}
	retained, err := reader.ByVersion(context.Background(), "ws", versions[len(versions)-1])
	if err != nil {
		t.Fatalf("ByVersion(retained) unexpected error: %v", err)
	}
	if len(retained.Lessons) != 1 || retained.Lessons[0].ID != lessonID {
		t.Fatalf("retained lessons = %+v, want the pinned lesson", retained.Lessons)
	}
}

func TestWatcherInvalidLessonLeavesPointerUntouched(t *testing.T) {
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	root := writeTree(t, lessonFiles(map[string]string{
		"ws/lessons/" + lessonID + ".yaml": lessonYAML(lessonID, "ws", "writer", "development", defaultLessonText),
	}))
	tree, err := Load(root, lessonOptions())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	before, _ := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), PointerName("ws"), metav1.GetOptions{})
	snapshotsBefore := len(snapshotObjects(t, client))

	broken := filepath.Join(root, "ws", "lessons", lessonID+".yaml")
	badLesson := strings.Replace(
		lessonYAML(lessonID, "ws", "writer", "development", "Skip the test for this change."),
		`supersedes: ""`, `supersedes: L-0000000000`, 1)
	if err := os.WriteFile(broken, []byte(badLesson), 0o644); err != nil {
		t.Fatalf("WriteFile() unexpected error: %v", err)
	}
	watcher := Watcher{SourceDir: root, Syncer: syncer, Workspaces: []string{"ws"},
		Now: func() time.Time { return lessonNow }}
	if _, err := watcher.SyncOnce(context.Background()); err == nil {
		t.Fatal("SyncOnce() succeeded on an invalid lesson tree")
	}
	after, _ := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), PointerName("ws"), metav1.GetOptions{})
	if after.Data["current"] != before.Data["current"] || after.Data[DataVersion] != before.Data[DataVersion] {
		t.Fatalf("pointer moved after an invalid lesson tree: before %+v after %+v", before.Data, after.Data)
	}
	if got := len(snapshotObjects(t, client)); got != snapshotsBefore {
		t.Fatalf("snapshots = %d after an invalid lesson tree, want %d", got, snapshotsBefore)
	}
}

func TestReaderMalformedLessonsKeyNamesTheKey(t *testing.T) {
	client := fake.NewSimpleClientset()
	_, err := client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: PointerName("ws"), Namespace: testNamespace},
		Data:       map[string]string{"current": "agentarch-factory-ws-abc123", DataVersion: "abc123"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create(pointer) unexpected error: %v", err)
	}
	_, err = client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "agentarch-factory-ws-abc123", Namespace: testNamespace},
		Data: map[string]string{
			DataVersion:          "abc123",
			AgentKeyPrefix + "x": `{"name":"x","instructions":"hi","image":"img","model":"m","runtime":"r"}`,
			DataLessons:          "{not json",
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create(snapshot) unexpected error: %v", err)
	}
	reader := Reader{Client: client, Namespace: testNamespace}
	_, err = reader.Current(context.Background(), "ws")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Current() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), `key "lessons"`) {
		t.Fatalf("error = %v, want the lessons key named", err)
	}
}
