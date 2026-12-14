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

func TestLintTextCountsCharactersNotBytes(t *testing.T) {
	text := strings.Repeat("é", MaxTextChars)
	if got := LintText(text); len(got) != 0 {
		t.Fatalf("LintText(800 multibyte characters) = %+v, want none", got)
	}
	if got := LintText(text + "é"); len(got) == 0 || got[0].Rule != "text_length" {
		t.Fatalf("LintText(801 multibyte characters) = %+v, want text_length", got)
	}
}
