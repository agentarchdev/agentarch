package prread

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// MaxDiffSummaryBytes bounds the whole redacted diff summary, including the
// truncation marker.
const MaxDiffSummaryBytes = 32 * 1024

// DiffTruncatedMarker is appended when the summary had to be cut.
const DiffTruncatedMarker = "[diff summary truncated at 32 KiB]"

// RedactedMarker replaces every credential-shaped substring in included
// patches.
const RedactedMarker = "[redacted]"

// File is the subset of a GitHub pull-request file entry the platform reads.
type File struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename,omitempty"`
	Status           string `json:"status,omitempty"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes,omitempty"`
	Patch            string `json:"patch,omitempty"`
	SHA              string `json:"sha,omitempty"`
	BlobURL          string `json:"blob_url,omitempty"`
	RawURL           string `json:"raw_url,omitempty"`
	ContentsURL      string `json:"contents_url,omitempty"`
}

// PullFile is an alias for File.
type PullFile = File

var credentialPatterns = []*regexp.Regexp{
	// Full private-key blocks first, so the body disappears with the header.
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?s)-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----`),
	// JWTs (three base64url segments).
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
	// The shapes the coding wrapper already refuses to push.
	regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`AGENTARCH_CLAIMS_JWT`),
	// Common provider prefixes. Each is a complete token shape, not a word, so
	// ordinary prose is not rewritten.
	regexp.MustCompile(`gh[ousra]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`sk-proj-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`ASIA[0-9A-Z]{16}`),
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`),
	regexp.MustCompile(`npm_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`pypi-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`hf_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{20,}`),
}

// RedactPatch replaces every credential-shaped substring with [redacted].
func RedactPatch(patch string) string {
	out := patch
	for _, pattern := range credentialPatterns {
		out = pattern.ReplaceAllString(out, RedactedMarker)
	}
	return out
}

// Redact is an alias for RedactPatch.
func Redact(text string) string { return RedactPatch(text) }

var lockfileNames = map[string]bool{
	"go.sum":              true,
	"go.work.sum":         true,
	"package-lock.json":   true,
	"npm-shrinkwrap.json": true,
	"yarn.lock":           true,
	"pnpm-lock.yaml":      true,
	"bun.lock":            true,
	"bun.lockb":           true,
	"cargo.lock":          true,
	"poetry.lock":         true,
	"pipfile.lock":        true,
	"uv.lock":             true,
	"pdm.lock":            true,
	"gemfile.lock":        true,
	"composer.lock":       true,
	"flake.lock":          true,
	"mix.lock":            true,
	"pubspec.lock":        true,
	"podfile.lock":        true,
	"package.resolved":    true,
	"packages.lock.json":  true,
	"gradle.lockfile":     true,
}

// IsLockfile reports whether a path is a dependency lockfile whose body is
// omitted (its path, status and line counts are still included).
func IsLockfile(filename string) bool {
	base := strings.ToLower(path.Base(normalizePath(filename)))
	if lockfileNames[base] {
		return true
	}
	return strings.HasSuffix(base, ".lock")
}

var excludedExt = map[string]bool{
	".pem": true, ".key": true, ".crt": true, ".cer": true, ".der": true,
	".p12": true, ".pfx": true, ".p8": true, ".jks": true, ".keystore": true,
	".truststore": true, ".csr": true, ".ppk": true, ".gpg": true, ".asc": true,
}

var credentialWords = map[string]bool{
	"credential": true, "credentials": true,
	"secret": true, "secrets": true,
	"token": true, "tokens": true,
	"password": true, "passwords": true, "passwd": true,
	"apikey": true, "privatekey": true, "privkey": true,
	"key": true, "keys": true,
}

// sourceExt names text/source extensions whose file contents are redacted
// rather than excluded merely because the filename contains a word such as
// "key" or "token". Credential files themselves still qualify through their
// extension or explicit name (for example, .pem, .netrc, secrets.yaml).
var sourceExt = map[string]bool{
	".go": true, ".py": true, ".js": true, ".mjs": true, ".cjs": true,
	".ts": true, ".tsx": true, ".jsx": true, ".rs": true, ".java": true,
	".kt": true, ".kts": true, ".scala": true, ".rb": true, ".php": true,
	".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true,
	".cs": true, ".swift": true, ".m": true, ".mm": true, ".sh": true,
	".bash": true, ".zsh": true, ".sql": true, ".proto": true,
}

var credentialNames = map[string]bool{
	".netrc": true, ".npmrc": true, ".pypirc": true, ".htpasswd": true,
	".git-credentials": true, "kubeconfig": true, "credentials": true,
	"credentials.json": true, "secrets.yaml": true, "secrets.yml": true,
	"secret.yaml": true, "secret.yml": true, "auth.json": true,
}

// ExcludePath reports whether a path's content must never enter the evidence
// bundle. Workflows, GitHub actions, env files, private keys/certificates and
// credential-named paths are listed by path only.
func ExcludePath(filename string) bool {
	p := strings.ToLower(normalizePath(filename))
	if p == "" {
		return true
	}
	if strings.HasPrefix(p, ".github/workflows/") || strings.HasPrefix(p, ".github/actions/") {
		return true
	}
	segments := strings.Split(p, "/")
	for i, segment := range segments {
		if segment == "" || segment == "." {
			continue
		}
		if strings.HasPrefix(segment, ".env") {
			return true
		}
		if segment == ".ssh" || segment == ".aws" || segment == ".gnupg" {
			return true
		}
		if i == len(segments)-1 {
			if excludedExt[path.Ext(segment)] {
				return true
			}
			if credentialNames[segment] || strings.HasPrefix(segment, "id_rsa") ||
				strings.HasPrefix(segment, "id_dsa") || strings.HasPrefix(segment, "id_ecdsa") ||
				strings.HasPrefix(segment, "id_ed25519") || strings.HasPrefix(segment, "kubeconfig") {
				return true
			}
			if strings.Contains(segment, "service-account") || strings.Contains(segment, "service_account") ||
				strings.Contains(segment, "private-key") || strings.Contains(segment, "private_key") ||
				strings.Contains(segment, "api-key") || strings.Contains(segment, "api_key") {
				return true
			}
			// A source file named keys.go or token_test.go is ordinary code
			// whose patch is redacted, not a credential-shaped file path.
			if !sourceExt[path.Ext(segment)] {
				words := strings.FieldsFunc(segment, func(r rune) bool {
					return r == '.' || r == '-' || r == '_' || r == ' '
				})
				for _, word := range words {
					if credentialWords[word] {
						return true
					}
				}
			}
		}
	}
	return false
}

var binaryExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".ico": true, ".bmp": true, ".tif": true, ".tiff": true, ".pdf": true,
	".zip": true, ".tar": true, ".gz": true, ".tgz": true, ".bz2": true,
	".xz": true, ".7z": true, ".rar": true,
	".so": true, ".dylib": true, ".dll": true, ".exe": true, ".bin": true,
	".o": true, ".a": true, ".class": true, ".jar": true, ".wasm": true, ".pyc": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".mp3": true, ".mp4": true, ".mov": true, ".avi": true, ".webm": true,
	".wav": true, ".ogg": true, ".db": true, ".sqlite": true, ".sqlite3": true,
}

// IsBinaryPatch reports whether a file has no textual patch or a binary one.
// GitHub omits the patch member for binary files and for very large diffs; a
// binary extension or an explicit binary marker also qualifies.
func IsBinaryPatch(filename, patch string) bool {
	if strings.TrimSpace(patch) == "" {
		return true
	}
	if strings.Contains(patch, "GIT binary patch") {
		return true
	}
	lower := strings.ToLower(patch)
	if strings.Contains(lower, "binary files ") && strings.Contains(lower, " differ") {
		return true
	}
	return binaryExt[strings.ToLower(path.Ext(normalizePath(filename)))]
}

func normalizePath(filename string) string {
	p := strings.ReplaceAll(strings.TrimSpace(filename), "\\", "/")
	p = strings.TrimPrefix(p, "./")
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func safePath(filename string) string {
	p := normalizePath(filename)
	if p == "" {
		return "(unknown path)"
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, p)
}

func fileHeader(file File) string {
	status := strings.TrimSpace(file.Status)
	if status == "" {
		status = "modified"
	}
	return status + " " + safePath(file.Filename) + " (+" +
		itoa(file.Additions) + " -" + itoa(file.Deletions) + ")"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

type summaryEntry struct {
	header string
	detail string
}

// BuildDiffSummary returns a deterministic, redacted, bounded summary of a
// pull request's files. Files are ordered by path; excluded, lockfile and
// binary entries keep their path/status/counts and only a note, never their
// content. Included patches have credential shapes replaced with [redacted].
// The whole result is at most MaxDiffSummaryBytes, with the truncation marker
// included in the bound.
func BuildDiffSummary(files []File) string {
	if len(files) == 0 {
		return ""
	}
	ordered := append([]File(nil), files...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := safePath(ordered[i].Filename), safePath(ordered[j].Filename)
		if a != b {
			return a < b
		}
		if ordered[i].Status != ordered[j].Status {
			return ordered[i].Status < ordered[j].Status
		}
		return ordered[i].PreviousFilename < ordered[j].PreviousFilename
	})
	entries := make([]summaryEntry, 0, len(ordered))
	for _, file := range ordered {
		header := fileHeader(file)
		entry := summaryEntry{header: header}
		switch {
		case ExcludePath(file.Filename):
			entry.header = header + " [content omitted: excluded path]"
		case IsLockfile(file.Filename):
			entry.header = header + " [lockfile body omitted]"
		case IsBinaryPatch(file.Filename, file.Patch):
			entry.header = header + " [binary patch omitted]"
		default:
			patch := strings.TrimRight(RedactPatch(strings.ReplaceAll(file.Patch, "\r\n", "\n")), "\n")
			entry.detail = header + "\n" + patch + "\n"
		}
		entries = append(entries, entry)
	}
	var b strings.Builder
	for i, entry := range entries {
		if i > 0 {
			b.WriteString("\n")
		}
		if entry.detail != "" {
			b.WriteString(entry.detail)
		} else {
			b.WriteString(entry.header)
			b.WriteString("\n")
		}
	}
	summary := b.String()
	if len(summary) <= MaxDiffSummaryBytes {
		return summary
	}
	// When bodies do not fit, keep every path/status/count heading first, then
	// fit as much detail as the budget allows, and end with the exact marker.
	marker := DiffTruncatedMarker
	maxBody := MaxDiffSummaryBytes - len(marker)
	var inventory strings.Builder
	for _, entry := range entries {
		inventory.WriteString(headerOnly(entry))
		inventory.WriteString("\n")
	}
	if inventory.Len() >= maxBody {
		text := truncateUTF8(inventory.String(), maxBody)
		if len(text) > 0 && !strings.HasSuffix(text, "\n") {
			if len(text) < maxBody {
				text += "\n"
			} else if idx := strings.LastIndexByte(text, '\n'); idx >= 0 {
				text = text[:idx+1]
			} else {
				text = truncateUTF8(text, maxBody-1) + "\n"
			}
		}
		return text + marker
	}
	var out strings.Builder
	out.WriteString(inventory.String())
	remaining := maxBody - out.Len()
	for _, entry := range entries {
		if entry.detail == "" {
			continue
		}
		if remaining <= 0 {
			break
		}
		if len(entry.detail) <= remaining {
			out.WriteString("\n")
			out.WriteString(entry.detail)
			remaining -= len(entry.detail) + 1
			continue
		}
		// Include as much of the next block as fits without breaking a UTF-8
		// sequence or exceeding the cap.
		if remaining > 2 {
			piece := truncateUTF8(entry.detail, remaining-2)
			out.WriteString("\n")
			out.WriteString(piece)
			if !strings.HasSuffix(piece, "\n") {
				out.WriteString("\n")
			}
		}
		break
	}
	text := out.String()
	if len(text) > maxBody {
		text = truncateUTF8(text, maxBody)
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		if len(text) < maxBody {
			text += "\n"
		} else if idx := strings.LastIndexByte(text, '\n'); idx >= 0 {
			text = text[:idx+1]
		} else {
			text = truncateUTF8(text, maxBody-1) + "\n"
		}
	}
	return text + marker
}

func headerOnly(entry summaryEntry) string {
	if entry.detail == "" {
		return entry.header
	}
	if idx := strings.IndexByte(entry.detail, '\n'); idx >= 0 {
		return entry.detail[:idx]
	}
	return entry.detail
}

func truncateUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Digest returns "sha256:" plus the hex digest of text, the evidence digest
// format the rejection record carries.
func Digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SummaryDigest is an alias for Digest.
func SummaryDigest(summary string) string { return Digest(summary) }

// DiffSummary builds the summary and returns it with its digest. The digest is
// over the redacted, bounded result, so any input change moves it.
func DiffSummary(files []File) (string, string) {
	summary := BuildDiffSummary(files)
	return summary, Digest(summary)
}
