package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestGitRepositoriesAllowsMultipleRepositoriesPerWorkspace(t *testing.T) {
	t.Setenv("GIT_REPOSITORIES", strings.Join([]string{
		"companion=repocompanion/companion",
		"companion=repocompanion/site",
		"companion=REPOCOMPANION/COMPANION",
		"other=acme/one",
	}, ","))

	got, err := GitRepositories()
	if err != nil {
		t.Fatalf("GitRepositories() error = %v", err)
	}
	want := map[string][]string{
		"companion": {"repocompanion/companion", "repocompanion/site"},
		"other":     {"acme/one"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GitRepositories() = %#v, want %#v", got, want)
	}
}

func TestGitRepositoriesRejectsMalformedEntries(t *testing.T) {
	for _, raw := range []string{
		"companion",
		"companion=",
		"=repocompanion/companion",
		"companion=repocompanion",
		"companion=repocompanion/companion/extra",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("GIT_REPOSITORIES", raw)
			if _, err := GitRepositories(); err == nil {
				t.Fatalf("GitRepositories(%q) error = nil, want a shape refusal", raw)
			}
		})
	}
}
