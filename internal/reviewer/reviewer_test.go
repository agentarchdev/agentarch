package reviewer

import (
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/factory"
)

func TestFromMembersIsDeterministicAndReportsMissed(t *testing.T) {
	members := factory.MemberDirectory{Members: []factory.Member{
		{ID: "bob", DisplayName: "Bob", GitHubLogins: []string{"bob"}},
		{ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"Alice"}},
	}}
	got := FromMembers([]string{"bob", "Alice", "carol"}, members)
	if got.Login != "Alice" || got.Source != factory.ReviewerSourceMembers || got.Reason != "" {
		t.Fatalf("assignment = %+v, want deterministic Alice", got)
	}
	missed := FromMembers([]string{"carol"}, members)
	if missed.Login != "" || !strings.Contains(missed.Reason, "members.yaml") {
		t.Fatalf("missed assignment = %+v", missed)
	}
	fallback := FromMembers(nil, members)
	if fallback.Login != "Alice" {
		t.Fatalf("fallback assignment = %+v, want first sorted member login", fallback)
	}
}

func TestCodeownersOrderingLastMatchAndMissed(t *testing.T) {
	text := `# default owners
* @default-owner
*.go @alice
/internal/** @ops @bob
/apps/*/main.go @carol
docs/ @team/docs # team only
`
	rules := ParseCodeowners(text)
	if len(rules) != 5 {
		t.Fatalf("rules = %d, want 5: %+v", len(rules), rules)
	}
	owners, ok := OwnersForPath(rules, "internal/pkg/file.go")
	if !ok || len(owners) != 2 || owners[0] != "@ops" || owners[1] != "@bob" {
		t.Fatalf("owners for internal path = %v found=%v", owners, ok)
	}
	owners, _ = OwnersForPath(rules, "cmd/main.go")
	if len(owners) != 1 || owners[0] != "@alice" {
		t.Fatalf("owners for go path = %v, want last matching *.go", owners)
	}
	got := FromCodeowners(text, []string{"internal/pkg/file.go"})
	if got.Login != "bob" || got.Reason != "" {
		t.Fatalf("assignment = %+v, want deterministic bob", got)
	}
	missed := FromCodeowners(text, []string{"docs/readme.md"})
	if missed.Login != "" || !strings.Contains(missed.Reason, "individual") {
		t.Fatalf("team-only assignment = %+v, want missed reason", missed)
	}
	noMatch := FromCodeowners("*.go @alice\n", []string{"notes.txt"})
	if noMatch.Login != "" || !strings.Contains(noMatch.Reason, "no CODEOWNERS rule") {
		t.Fatalf("no-match assignment = %+v", noMatch)
	}
}

func TestResolveSources(t *testing.T) {
	if got := Resolve("", nil, factory.MemberDirectory{}, "", nil); got.Login != "" || got.Reason == "" {
		t.Fatalf("unconfigured = %+v", got)
	}
	if got := Resolve("codeowners", nil, factory.MemberDirectory{}, "", []string{"*"}); got.Login != "" || got.Reason == "" {
		t.Fatalf("empty codeowners = %+v", got)
	}
}
