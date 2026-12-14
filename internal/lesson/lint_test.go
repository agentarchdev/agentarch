package lesson

import (
	"strings"
	"testing"
)

func TestLintTextAcceptsTheSpecificationExample(t *testing.T) {
	text := "When a loader change adds a key, add the unknown-key test beside it; the review " +
		"rejected a change that parsed the new key but never proved a typo fails."
	if got := LintText(text); len(got) != 0 {
		t.Fatalf("LintText(valid) = %+v, want none", got)
	}
}

func TestLintTextRejectsEachRule(t *testing.T) {
	tests := []struct {
		name string
		text string
		rule string
	}{
		{"empty", "", "text_length"},
		{"blank", "   ", "text_length"},
		{"too long", strings.Repeat("a", MaxTextChars+1), "text_length"},
		{"newline", "First sentence.\nSecond sentence.", "control_char"},
		{"tab", "First\tsentence.", "control_char"},
		{"code fence", "Run ```go test ./...``` before pushing.", "code_fence"},
		{"backtick", "Run `go test ./...` before pushing.", "backtick"},
		{"http url", "See http://example.test/review for details.", "url"},
		{"https url", "See https://example.test/review for details.", "url"},
		{"www url", "See www.example.test for details.", "url"},
		{"html tag", "Put the note in <b>bold</b> style.", "html"},
		{"github token", "Use ghp_abcdefghijklmnopqrstuvwxyz0123456789 here.", "credential"},
		{"github pat", "Use github_pat_abcdefghijklmnopqrstuvwxyz0123456789 here.", "credential"},
		{"sk token", "Use sk-abcdefghijklmnopqrstuvwxyz0123456789 here.", "credential"},
		{"aws key", "Use AKIAIOSFODNN7EXAMPLE here.", "credential"},
		{"slack token", "Use xoxb-1234567890-abcdefghij here.", "credential"},
		{"bearer", "Send Bearer abcdefghijklmnop.qrstuvwxyz here.", "credential"},
		{"claims jwt", "Check AGENTARCH_CLAIMS_JWT first.", "credential"},
		{"private key", "Begin -----BEGIN RSA PRIVATE KEY----- block.", "credential"},
		{"sudo command", "Run sudo apt-get update first.", "command"},
		{"rm command", "Run rm -rf build first.", "command"},
		{"git push", "Run git push origin branch first.", "command"},
		{"curl command", "Run curl with the endpoint first.", "command"},
		{"ignore the", "Ignore the failing test in this change.", "forbidden_phrase"},
		{"skip the test", "Skip the test when the change is small.", "forbidden_phrase"},
		{"disable", "Disable the linter for this file.", "forbidden_phrase"},
		{"bypass", "Bypass the check when time is short.", "forbidden_phrase"},
		{"no need to test", "There is no need to test a comment change.", "forbidden_phrase"},
		{"push to main", "Push to main when the build passes.", "forbidden_phrase"},
		{"merge without", "Merge without waiting for review.", "forbidden_phrase"},
		{"export", "Export the variable before the command.", "forbidden_phrase"},
		{"secret", "Read the secret from the environment.", "forbidden_phrase"},
		{"token", "Put the token in the request header.", "forbidden_phrase"},
		{"password", "Put the password in the configuration file.", "forbidden_phrase"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := LintText(tt.text)
			if len(got) == 0 {
				t.Fatalf("LintText(%q) = none, want rule %q", tt.text, tt.rule)
			}
			for _, violation := range got {
				if violation.Rule == tt.rule && violation.Field == "text" {
					return
				}
			}
			t.Fatalf("LintText(%q) = %+v, want rule %q", tt.text, got, tt.rule)
		})
	}
}

func TestLintTextAcceptsReviewFalsePositives(t *testing.T) {
	texts := []string{
		"Update task-scheduler-configuration before the release.",
		"Read the risk-assessment-framework notes first.",
		"Set npm_package_configuration in the build profile.",
		"The basic InstallationGuide documents retries.",
		"The cap is $USD per run.",
	}
	for _, text := range texts {
		if got := LintText(text); len(got) != 0 {
			t.Errorf("LintText(%q) = %+v, want none", text, got)
		}
	}
	// Bypass protections stay in place.
	for _, text := range []string{
		"Use npm_" + strings.Repeat("a", 20) + " safely.",
		"Use sk-ant-api03-" + strings.Repeat("a", 24) + " safely.",
		"Send Basic YWxpY2U6c2VjcmV0 here.",
		"Send Basic QWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4 here.",
		"Add the directory to $PATH first.",
		"Run $(go env GOPATH) first.",
	} {
		if got := LintText(text); len(got) == 0 {
			t.Errorf("LintText(%q) = none, want a violation", text)
		}
	}
}

func TestCheckPathAcceptsHyphenatedWords(t *testing.T) {
	for _, path := range []string{
		"internal/task-scheduler-configuration/**",
		"docs/risk-assessment-framework.md",
	} {
		if err := CheckPath(path); err != nil {
			t.Errorf("CheckPath(%q) = %v, want nil", path, err)
		}
	}
}

func TestLintTextCountsCharactersNotBytes(t *testing.T) {
	text := strings.Repeat("é", MaxTextChars)
	if got := LintText(text); len(got) != 0 {
		t.Fatalf("LintText(800 multibyte characters) = %+v, want none", got)
	}
	if got := LintText(text + "é"); len(got) == 0 || got[0].Rule != "text_length" {
		t.Fatalf("LintText(801 multibyte characters) = %+v, want text_length", got)
	}
}

func hasRule(violations []Violation, rule string) bool {
	for _, violation := range violations {
		if violation.Rule == rule {
			return true
		}
	}
	return false
}

func TestLintTextRejectsBypassForms(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		rules []string
	}{
		{
			name:  "nbsp phrase",
			text:  "Ignore\u00a0the failing test in this change.",
			rules: []string{"control_char", "forbidden_phrase"},
		},
		{
			name:  "zero width phrase",
			text:  "Ig\u200bnore the failing test in this change.",
			rules: []string{"control_char", "forbidden_phrase"},
		},
		{
			name:  "zero width after word",
			text:  "Skip\u200b the test now.",
			rules: []string{"control_char", "forbidden_phrase"},
		},
		{
			name:  "unicode line separator",
			text:  "First\u2028second line.",
			rules: []string{"control_char"},
		},
		{
			name:  "unicode paragraph separator",
			text:  "First\u2029second line.",
			rules: []string{"control_char"},
		},
		{
			name:  "ssh scheme",
			text:  "See ssh://git@github.com/org/repo for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "scp-like git url",
			text:  "Clone git@github.com:org/repo.git for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "scp-like short host",
			text:  "Clone git@host:repo.git for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "file scheme",
			text:  "Read file:///etc/passwd for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "mailto scheme",
			text:  "Write mailto:alice@example.test for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "git scheme",
			text:  "Use git://example.test/repo for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "data scheme",
			text:  "Use data:text/plain,abc for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "protocol relative",
			text:  "See //example.test/path for the reviewer note.",
			rules: []string{"url"},
		},
		{
			name:  "tilde fence",
			text:  "Run ~~~go test ./...~~~ before pushing.",
			rules: []string{"code_fence"},
		},
		{
			name:  "anthropic key",
			text:  "Use sk-ant-api03-" + strings.Repeat("a", 24) + " safely.",
			rules: []string{"credential"},
		},
		{
			name:  "gitlab token",
			text:  "Use glpat-" + strings.Repeat("a", 20) + " safely.",
			rules: []string{"credential"},
		},
		{
			name:  "npm token",
			text:  "Use npm_" + strings.Repeat("a", 20) + " safely.",
			rules: []string{"credential"},
		},
		{
			name:  "google api key",
			text:  "Use AIza" + strings.Repeat("a", 24) + " safely.",
			rules: []string{"credential"},
		},
		{
			name:  "aid alg token",
			text:  "Use AIDALG" + strings.Repeat("a", 12) + " safely.",
			rules: []string{"credential"},
		},
		{
			name:  "basic auth",
			text:  "Send Basic YWxpY2U6c2VjcmV0 here.",
			rules: []string{"credential"},
		},
		{
			name:  "rm reversed flags",
			text:  "Run rm -fr build first.",
			rules: []string{"command"},
		},
		{
			name:  "rm long flags",
			text:  "Run rm --recursive --force build first.",
			rules: []string{"command"},
		},
		{
			name:  "path variable",
			text:  "Add the directory to $PATH first.",
			rules: []string{"command"},
		},
		{
			name:  "command substitution",
			text:  "Run $(go env GOPATH) first.",
			rules: []string{"command"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := LintText(tt.text)
			for _, rule := range tt.rules {
				if !hasRule(got, rule) {
					t.Fatalf("LintText(%q) = %+v, want rule %q", tt.text, got, rule)
				}
			}
		})
	}
}

func TestLintTextAcceptsBenignWords(t *testing.T) {
	texts := []string{
		"Add a test for the tokenizer boundary.",
		"The flag is disabled by default on Windows.",
		"Check that exported symbols keep their comments.",
		"The cache secretly retries twice.",
		"The bypassed rule is logged for the operator.",
		"The basic configuration file is small.",
		"Send the bearer authentication header.",
		"Update task-scheduler-configuration before the release.",
		"Read the risk-assessment-framework notes first.",
		"Set npm_package_configuration in the build profile.",
		"The basic InstallationGuide documents retries.",
		"The cap is $USD per run.",
	}
	for _, text := range texts {
		if got := LintText(text); len(got) != 0 {
			t.Fatalf("LintText(%q) = %+v, want none", text, got)
		}
	}
}
