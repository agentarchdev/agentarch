package prread

import (
	"strings"
	"testing"
)

func TestBuildDiffSummaryIncludesRedactedPatchAndPathMetadata(t *testing.T) {
	files := []File{
		{Filename: "src/b.go", Status: "modified", Additions: 2, Deletions: 1, Patch: "@@ -1 +1 @@\n-old\n+new\n"},
		{Filename: "src/a.go", Status: "added", Additions: 5, Deletions: 0, Patch: "@@ -0,0 +1,5 @@\n+hello\n"},
	}
	summary := BuildDiffSummary(files)
	if strings.Index(summary, "src/a.go") > strings.Index(summary, "src/b.go") {
		t.Fatalf("summary is not sorted by path:\n%s", summary)
	}
	for _, want := range []string{"src/a.go", "added", "+5 -0", "+hello", "src/b.go", "modified", "+2 -1", "-old", "+new"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q:\n%s", want, summary)
		}
	}
	if summary != BuildDiffSummary([]File{files[1], files[0]}) {
		t.Fatal("summary depends on input order")
	}
}

func TestBuildDiffSummaryExcludesSensitivePathsAndBodies(t *testing.T) {
	secretPatch := "@@ -1 +1 @@\n+ghp_abcdefghijklmnopqrstuvwxyz0123456789\n"
	tests := []struct {
		name string
		file File
		note string
	}{
		{name: "workflow", file: File{Filename: ".github/workflows/ci.yml", Status: "modified", Additions: 1, Deletions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "action", file: File{Filename: ".github/actions/build/action.yml", Status: "added", Additions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "dotenv", file: File{Filename: "app/.env.production", Status: "modified", Additions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "private key", file: File{Filename: "deploy/tls/server.pem", Status: "added", Additions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "certificate", file: File{Filename: "certs/server.crt", Status: "added", Additions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "credential path", file: File{Filename: "config/credentials.json", Status: "modified", Additions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "secret path", file: File{Filename: "docs/secrets.md", Status: "modified", Additions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "ssh key", file: File{Filename: "deploy/id_rsa", Status: "added", Additions: 1, Patch: secretPatch}, note: "content omitted"},
		{name: "netrc", file: File{Filename: ".netrc", Status: "modified", Additions: 1, Patch: secretPatch}, note: "content omitted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			summary := BuildDiffSummary([]File{tt.file})
			if !strings.Contains(summary, tt.file.Filename) || !strings.Contains(summary, tt.note) {
				t.Fatalf("summary = %q, want path and %q", summary, tt.note)
			}
			if strings.Contains(summary, "ghp_") || strings.Contains(summary, "secret-value") ||
				strings.Contains(summary, "+ghp_") || strings.Contains(summary, "abcdefghijklmnopqrstuvwxyz") {
				t.Fatalf("summary leaked excluded content: %q", summary)
			}
		})
	}
	// A lockfile keeps its path and counts, with an explicit note instead of
	// its body.
	for _, name := range []string{"go.sum", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock", "poetry.lock", "sub/dir/Gemfile.lock"} {
		t.Run("lockfile "+name, func(t *testing.T) {
			summary := BuildDiffSummary([]File{{Filename: name, Status: "modified", Additions: 10, Deletions: 2, Patch: "+dependency v1.2.3\n"}})
			if !strings.Contains(summary, "lockfile body omitted") || !strings.Contains(summary, name) ||
				strings.Contains(summary, "dependency v1.2.3") {
				t.Fatalf("lockfile summary = %q", summary)
			}
		})
	}
	// A binary file and a file with no patch keep their paths with a note and
	// never include content.
	for _, file := range []File{
		{Filename: "assets/logo.png", Status: "added", Additions: 0, Deletions: 0},
		{Filename: "src/generated.go", Status: "modified", Additions: 1, Deletions: 0, Patch: "GIT binary patch\nliteral 1\n"},
		{Filename: "src/blob.bin", Status: "modified", Additions: 0, Deletions: 0, Patch: ""},
	} {
		summary := BuildDiffSummary([]File{file})
		if !strings.Contains(summary, file.Filename) || !strings.Contains(summary, "binary patch omitted") {
			t.Fatalf("binary summary = %q, want path and note", summary)
		}
		if strings.Contains(summary, "literal 1") {
			t.Fatalf("binary content leaked: %q", summary)
		}
	}
}

func TestRedactPatchReplacesEveryCredentialShape(t *testing.T) {
	shapes := map[string]string{
		"github classic": "ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"github fine":    "github_pat_11ABCDEFG_abcdefghijklmnopqrstuvwxyz0123456789",
		"github oauth":   "gho_abcdefghijklmnopqrstuvwxyz0123456789",
		"github user":    "ghu_abcdefghijklmnopqrstuvwxyz0123456789",
		"github server":  "ghs_abcdefghijklmnopqrstuvwxyz0123456789",
		"github refresh": "ghr_abcdefghijklmnopqrstuvwxyz0123456789",
		"openai":         "sk-abcdefghijklmnopqrstuvwxyz0123456789",
		"anthropic":      "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789",
		"openai project": "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789",
		"gitlab":         "glpat-abcdefghijklmnopqrstuvwxyz0123456789",
		"slack":          "xoxb-123456789012-abcdefghijkl",
		"aws key":        "AKIAIOSFODNN7EXAMPLE",
		"aws temp":       "ASIAIOSFODNN7EXAMPLE",
		"google api":     "AIzaSyA1234567890abcdefghijklmnopqrstuvw",
		"npm":            "npm_abcdefghijklmnopqrstuvwxyz0123456789",
		"pypi":           "pypi-abcdefghijklmnopqrstuvwxyz0123456789",
		"huggingface":    "hf_abcdefghijklmnopqrstuvwxyz0123456789",
		"jwt":            "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghijklmnopqrstuvwxyz0123456789",
		"bearer":         "Bearer abcdefghijklmnopqrstuvwxyz0123456789",
		"claims marker":  "AGENTARCH_CLAIMS_JWT",
		"private key":    "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAsecret\n-----END RSA PRIVATE KEY-----",
	}
	for name, shape := range shapes {
		t.Run(name, func(t *testing.T) {
			patch := " 1 | " + shape + "\n"
			redacted := RedactPatch(patch)
			if !strings.Contains(redacted, RedactedMarker) {
				t.Fatalf("RedactPatch(%q) = %q, want [redacted]", patch, redacted)
			}
			if strings.Contains(redacted, shape) {
				t.Fatalf("RedactPatch left the credential shape in place: %q", redacted)
			}
			if name == "private key" && strings.Contains(redacted, "MIIEowIBAAKCAQEAsecret") {
				t.Fatalf("private key body leaked: %q", redacted)
			}
			if strings.Contains(redacted, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(redacted, "ghp_") ||
				strings.Contains(redacted, "eyJhbGci") {
				t.Fatalf("redaction missed a fragment: %q", redacted)
			}
		})
	}
	// Ordinary prose and code are not rewritten.
	plain := "@@ -1 +1 @@\n+func loadTokenizer() {}\n"
	if got := RedactPatch(plain); got != plain {
		t.Fatalf("RedactPatch(plain) = %q, want unchanged", got)
	}
}

func TestRedactPatchRemovesPartialKeysAndCertificates(t *testing.T) {
	tests := []struct {
		name    string
		patch   string
		secrets []string
	}{
		{
			name:    "partial private key",
			patch:   "@@ -0,0 +1,3 @@\n+-----BEGIN PRIVATE KEY-----\n+MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\n+secretbodyline2\n",
			secrets: []string{"BEGIN PRIVATE KEY", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7", "secretbodyline2"},
		},
		{
			name:    "partial certificate",
			patch:   "@@ -0,0 +1,3 @@\n+-----BEGIN CERTIFICATE-----\n+MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa\n+bodyline2\n",
			secrets: []string{"BEGIN CERTIFICATE", "MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa", "bodyline2"},
		},
		{
			name:    "header alone",
			patch:   "@@ -0,0 +1 @@\n+-----BEGIN OPENSSH PRIVATE KEY-----\n",
			secrets: []string{"BEGIN OPENSSH PRIVATE KEY"},
		},
		{
			name:    "body fragment",
			patch:   "@@ -1 +1 @@\n+MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa\n",
			secrets: []string{"MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactPatch(tt.patch)
			if !strings.Contains(got, RedactedMarker) {
				t.Fatalf("RedactPatch() = %q, want redaction marker", got)
			}
			for _, secret := range tt.secrets {
				if strings.Contains(got, secret) {
					t.Fatalf("RedactPatch() left %q in %q", secret, got)
				}
			}
		})
	}
}

func TestBuildDiffSummaryTruncatesAt32KiBWithMarker(t *testing.T) {
	files := []File{
		{Filename: "a/huge.txt", Status: "modified", Additions: 10000, Deletions: 0, Patch: strings.Repeat("+line of text\n", 5000)},
		{Filename: "z/keep.go", Status: "modified", Additions: 1, Deletions: 0, Patch: "+package p\n"},
	}
	summary := BuildDiffSummary(files)
	if len(summary) > MaxDiffSummaryBytes {
		t.Fatalf("summary length = %d, want <= %d", len(summary), MaxDiffSummaryBytes)
	}
	if !strings.HasSuffix(summary, DiffTruncatedMarker) {
		t.Fatalf("summary does not end with %q: len=%d tail=%q", DiffTruncatedMarker, len(summary), summary[len(summary)-len(DiffTruncatedMarker)-5:])
	}
	if !strings.Contains(summary, "a/huge.txt") || !strings.Contains(summary, "z/keep.go") {
		t.Fatalf("truncated summary lost a path heading:\n%s", summary[:200])
	}
	if !strings.Contains(summary, DiffTruncatedMarker) {
		t.Fatalf("summary missing marker")
	}
	// The digest changes with the redacted input and is over the result.
	digest := Digest(summary)
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		t.Fatalf("digest = %q, want sha256:<64 hex>", digest)
	}
	if digest != SummaryDigest(summary) {
		t.Fatal("digest aliases disagree")
	}
}

func TestDiffSummaryDigestChangesWhenRedactedInputChanges(t *testing.T) {
	base := []File{{Filename: "src/a.go", Status: "modified", Additions: 1, Deletions: 0, Patch: "+one\n"}}
	_, first := DiffSummary(base)
	_, same := DiffSummary(base)
	if first != same {
		t.Fatal("digest is not deterministic")
	}
	changed := []File{{Filename: "src/a.go", Status: "modified", Additions: 1, Deletions: 0, Patch: "+two\n"}}
	_, second := DiffSummary(changed)
	if first == second {
		t.Fatal("digest did not change when the diff changed")
	}
	// Two credential values redact to the same summary, so the digest is over
	// the redacted result, not the secret input.
	one := []File{{Filename: "src/a.go", Status: "modified", Additions: 1, Deletions: 0, Patch: "+ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"}}
	two := []File{{Filename: "src/a.go", Status: "modified", Additions: 1, Deletions: 0, Patch: "+ghp_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n"}}
	_, d1 := DiffSummary(one)
	_, d2 := DiffSummary(two)
	if d1 != d2 {
		t.Fatal("digest depends on the unredacted secret; it must be over the redacted result")
	}
}

func TestBuildDiffSummaryKeepsMarkerAsTheFinalSuffix(t *testing.T) {
	files := []File{{Filename: "big.txt", Status: "modified", Additions: 1, Deletions: 0, Patch: strings.Repeat("line\n", 10000)}}
	summary := BuildDiffSummary(files)
	if len(summary) > MaxDiffSummaryBytes {
		t.Fatalf("summary length = %d, want <= %d", len(summary), MaxDiffSummaryBytes)
	}
	if !strings.HasSuffix(summary, DiffTruncatedMarker) {
		t.Fatalf("summary does not end with %q: len=%d tail=%q", DiffTruncatedMarker, len(summary), summary[len(summary)-len(DiffTruncatedMarker)-5:])
	}
}

func TestExcludePathKeepsOrdinarySourceFilesWithKeyOrTokenInTheirName(t *testing.T) {
	for _, name := range []string{"internal/keys/keys.go", "internal/auth/token.go", "pkg/secret/secret.py"} {
		if ExcludePath(name) {
			t.Fatalf("ExcludePath(%q) = true, want source file included", name)
		}
	}
	for _, name := range []string{"secrets.yaml", "config/token.json", ".github/workflows/ci.yml", ".env.local", "certs/server.pem", ".aws/credentials"} {
		if !ExcludePath(name) {
			t.Fatalf("ExcludePath(%q) = false, want excluded", name)
		}
	}
}

func TestExcludePathCredentialDirectoriesAndTraversal(t *testing.T) {
	for _, name := range []string{
		"secrets/prod.yaml",
		"credentials/aws.json",
		"config/tokens/app.yml",
		"../.github/workflows/ci.yml",
		"a/../secrets/prod.yaml",
		"/etc/passwd",
		"C:/Users/me/.ssh/config",
		"docs/secrets.md",
		"config/credentials/app.conf",
		"secrets/config.go",
	} {
		if !ExcludePath(name) {
			t.Fatalf("ExcludePath(%q) = false, want excluded", name)
		}
	}
	// Traversal and absolute paths never enter evidence even when they would
	// otherwise normalize to an ordinary source file.
	for _, name := range []string{"a/../src/main.go", "../src/main.go", "/src/main.go", ""} {
		if !ExcludePath(name) {
			t.Fatalf("ExcludePath(%q) = false, want excluded", name)
		}
	}
}
