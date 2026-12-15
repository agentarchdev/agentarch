package main

import (
	"io"
	"strings"
	"testing"
)

func TestConfigFromEnvDefaultsGitHubAPIToProduction(t *testing.T) {
	env := lessonTestEnv("")
	cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() unexpected error: %v", err)
	}
	if cfg.GitHubAPI != defaultGitHubAPI {
		t.Fatalf("GitHubAPI = %q, want %q when the override is unset", cfg.GitHubAPI, defaultGitHubAPI)
	}
}

func TestConfigFromEnvHonorsGitHubAPIOverride(t *testing.T) {
	env := lessonTestEnv("")
	env[githubAPIEnvName] = "http://127.0.0.1:41234/"
	cfg, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatalf("ConfigFromEnv() unexpected error: %v", err)
	}
	if cfg.GitHubAPI != "http://127.0.0.1:41234" {
		t.Fatalf("GitHubAPI = %q, want the local override without a trailing slash", cfg.GitHubAPI)
	}
}

func TestConfigFromEnvRejectsAMalformedGitHubAPIOverride(t *testing.T) {
	for _, value := range []string{"not-a-url", "ftp://127.0.0.1:4000", "/relative"} {
		env := lessonTestEnv("")
		env[githubAPIEnvName] = value
		_, err := ConfigFromEnv(func(name string) string { return env[name] }, io.Discard)
		if err == nil || !strings.Contains(err.Error(), githubAPIEnvName) {
			t.Fatalf("override %q: error = %v, want %s named", value, err, githubAPIEnvName)
		}
	}
}
