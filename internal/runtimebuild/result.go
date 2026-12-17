package runtimebuild

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// BuildResult is the JSON document the workflow always uploads as the
// runtime-build-result artifact. The poller validates its identity fields
// against the build record before accepting any image fields.
type BuildResult struct {
	BuildID         string            `json:"build_id"`
	RuntimeName     string            `json:"runtime_name"`
	RecipeDigest    string            `json:"recipe_digest"`
	BaseImage       string            `json:"base_image"`
	BaseDigest      string            `json:"base_digest"`
	Platforms       []string          `json:"platforms"`
	ImageRepository string            `json:"image_repository"`
	ImageDigest     string            `json:"image_digest,omitempty"`
	PlatformDigests map[string]string `json:"platform_digests,omitempty"`
	ProvenanceRef   string            `json:"provenance_ref,omitempty"`
	SBOMRef         string            `json:"sbom_ref,omitempty"`
	SignatureStatus string            `json:"signature_status,omitempty"`
	SignatureRef    string            `json:"signature_ref,omitempty"`
	Status          string            `json:"status"` // success | failed
	Failure         *Failure          `json:"failure,omitempty"`
	LogsExcerpt     string            `json:"logs_excerpt,omitempty"`
}

// Status values for a workflow result document.
const (
	ResultSuccess = "success"
	ResultFailed  = "failed"
)

// ArtifactName is the uploaded result artifact name.
const ArtifactName = "runtime-build-result"

// ParseResultArtifact extracts runtime-build-result.json from the artifact zip
// and decodes it, bounded.
func ParseResultArtifact(archive []byte, maxBytes int) (BuildResult, error) {
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return BuildResult{}, fmt.Errorf("runtimebuild: artifact is not a zip archive: %w", err)
	}
	var result BuildResult
	found := false
	for _, file := range reader.File {
		if file.FileInfo().IsDir() {
			continue
		}
		name := file.Name
		if name != ArtifactName+".json" && !strings.HasSuffix(name, "/"+ArtifactName+".json") {
			continue
		}
		if file.UncompressedSize64 > uint64(maxBytes) {
			return BuildResult{}, fmt.Errorf("runtimebuild: result document exceeds %d bytes", maxBytes)
		}
		rc, err := file.Open()
		if err != nil {
			return BuildResult{}, fmt.Errorf("runtimebuild: open result document: %w", err)
		}
		raw, err := io.ReadAll(io.LimitReader(rc, int64(maxBytes)+1))
		_ = rc.Close()
		if err != nil {
			return BuildResult{}, fmt.Errorf("runtimebuild: read result document: %w", err)
		}
		if len(raw) > maxBytes {
			return BuildResult{}, fmt.Errorf("runtimebuild: result document exceeds %d bytes", maxBytes)
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return BuildResult{}, fmt.Errorf("runtimebuild: decode result document: %w", err)
		}
		found = true
		break
	}
	if !found {
		return BuildResult{}, fmt.Errorf("runtimebuild: artifact has no %s.json", ArtifactName)
	}
	return result, nil
}

// ValidateResult checks a workflow result document against the build record.
// It returns nil for a valid success result; a result failure returns the
// bounded failure the build should record.
func ValidateResult(build Build, result BuildResult) *Failure {
	invalid := func(format string, args ...any) *Failure {
		return &Failure{Stage: StageRunner, Reason: "result_invalid",
			Message: Scrub(Truncate(fmt.Sprintf(format, args...), MaxFailureMessage))}
	}
	if result.BuildID != build.ID {
		return invalid("result build_id %q does not match build %q", result.BuildID, build.ID)
	}
	if result.RecipeDigest != build.Recipe.Digest {
		return invalid("result recipe_digest %q does not match %q", result.RecipeDigest, build.Recipe.Digest)
	}
	if result.BaseImage != build.Base.Image || result.BaseDigest != build.Base.Digest {
		return invalid("result base does not match the build base")
	}
	if result.ImageRepository != build.ImageRepository {
		return invalid("result image_repository %q does not match %q", result.ImageRepository, build.ImageRepository)
	}
	if !samePlatformSet(result.Platforms, build.Platforms.Requested) {
		return invalid("result platforms do not match the requested platforms")
	}
	if result.Status == ResultFailed || (result.Status != ResultSuccess && result.Failure != nil) {
		failure := result.Failure
		if failure == nil {
			failure = &Failure{Stage: StageRunner, Reason: "workflow_failed"}
		}
		if !ValidFailure(failure.Stage, failure.Reason) {
			return &Failure{Stage: StageRunner, Reason: "workflow_failed",
				Message: Scrub(Truncate(failure.Message, MaxFailureMessage))}
		}
		copied := *failure
		copied.Message = Scrub(Truncate(copied.Message, MaxFailureMessage))
		return &copied
	}
	if result.Status != ResultSuccess {
		return &Failure{Stage: StageRunner, Reason: "workflow_failed",
			Message: fmt.Sprintf("workflow result status %q is not success", result.Status)}
	}
	if !validDigest(result.ImageDigest) {
		return &Failure{Stage: StageManifest, Reason: "digest_missing",
			Message: "workflow result has no sha256 image digest"}
	}
	for _, platform := range build.Platforms.Requested {
		digest := result.PlatformDigests[platform]
		if !validDigest(digest) {
			return &Failure{Stage: StageManifest, Reason: "platform_missing",
				Platform: platform,
				Message:  fmt.Sprintf("workflow result has no digest for requested platform %s", platform)}
		}
	}
	return nil
}

func samePlatformSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, p := range a {
		seen[p]++
	}
	for _, p := range b {
		if seen[p] == 0 {
			return false
		}
		seen[p]--
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}

func validDigest(value string) bool {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 {
		return false
	}
	for _, r := range value[len("sha256:"):] {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// NormalizeSignatureStatus maps a workflow signature status to the bounded
// enum. Signing is best effort; an unknown or empty value is unsigned.
func NormalizeSignatureStatus(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case SignatureSigned:
		return SignatureSigned
	case SignatureFailed:
		return SignatureFailed
	default:
		return SignatureUnsigned
	}
}
