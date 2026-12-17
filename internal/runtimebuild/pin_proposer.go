package runtimebuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// PinGitHub is the narrow GitHub seam the pin proposer uses. It has no merge,
// approve, review or default-branch update method; ConfigClient implements it
// over the agentarch-builder App's config-repo token.
type PinGitHub interface {
	DefaultBranchHead(ctx context.Context, repository string) (branch, sha string, err error)
	BranchHeadInfo(ctx context.Context, repository, branch string) (sha string, found bool, err error)
	GetFile(ctx context.Context, repository, ref, path string) (RemoteFile, bool, error)
	CreateBranch(ctx context.Context, repository, branch, sha string) error
	PutFile(ctx context.Context, repository, branch, path, message string, content []byte, sha string) error
	ListOpenPRs(ctx context.Context, repository string) ([]PullRequest, error)
	CreatePR(ctx context.Context, repository, title, body, head, base string) (PullRequest, error)
	UpdatePR(ctx context.Context, repository string, number int, title, body string) (PullRequest, error)
	ClosePR(ctx context.Context, repository string, number int) error
	AddLabel(ctx context.Context, repository string, number int, label string) error
}

// PinProposal is the result of one pin proposal.
type PinProposal struct {
	State      string
	Repository string
	Branch     string
	PRURL      string
	PRNumber   int
	Superseded []int
}

// PinError is a bounded pin failure; the build stays retryable via /pin.
type PinError struct {
	Reason  string
	Message string
}

func (e *PinError) Error() string { return e.Reason + ": " + e.Message }

// PinProposer opens or updates one pin pull request per runtime. It never
// merges, approves or writes the default branch.
type PinProposer struct {
	GitHub PinGitHub
	Now    func() time.Time
}

// PinBranch returns the deterministic branch name for a build.
func PinBranch(build Build) string {
	return "agentarch/runtime-pin/" + build.Recipe.Name + "-" +
		shortDigest(build.Recipe.Digest) + "-" + shortDigest(build.Base.Digest)
}

// PinPRTitle returns the pull-request title for a build.
func PinPRTitle(build Build) string {
	if build.Trigger == TriggerBaseUpdate {
		return fmt.Sprintf("runtime(%s): rebuild on harness base %s",
			build.Recipe.Name, shortDigest(build.Base.Digest))
	}
	return fmt.Sprintf("runtime(%s): pin %s", build.Recipe.Name, shortDigest(build.Image.Digest))
}

// PinPRBody renders the human review body.
func PinPRBody(build Build) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Opened by the AgentArch runtime builder for build `%s`.\n\n", build.ID)
	b.WriteString("| Field | Value |\n| --- | --- |\n")
	fmt.Fprintf(&b, "| runtime | `%s` |\n", build.Recipe.Name)
	fmt.Fprintf(&b, "| recipe | `%s` @ `%s` |\n", build.Recipe.Path, build.Recipe.Commit)
	fmt.Fprintf(&b, "| recipe digest | `%s` |\n", build.Recipe.Digest)
	fmt.Fprintf(&b, "| base | `%s` @ `%s` |\n", build.Base.Image, build.Base.Digest)
	if build.Trigger == TriggerBaseUpdate && build.PreviousBaseDigest != "" {
		fmt.Fprintf(&b, "| previous base digest | `%s` |\n", build.PreviousBaseDigest)
	}
	fmt.Fprintf(&b, "| image | `%s@%s` |\n", build.ImageRepository, build.Image.Digest)
	fmt.Fprintf(&b, "| platforms | `%s` |\n", strings.Join(build.Platforms.Requested, ", "))
	if len(build.Image.PlatformDigests) > 0 {
		platforms := make([]string, 0, len(build.Image.PlatformDigests))
		for platform := range build.Image.PlatformDigests {
			platforms = append(platforms, platform)
		}
		sort.Strings(platforms)
		for _, platform := range platforms {
			fmt.Fprintf(&b, "| %s digest | `%s` |\n", platform, build.Image.PlatformDigests[platform])
		}
	}
	provenance := build.ProvenanceRef
	if provenance == "" {
		provenance = "inline in image"
	}
	sbom := build.SBOMRef
	if sbom == "" {
		sbom = "inline in image"
	}
	fmt.Fprintf(&b, "| provenance | `%s` |\n", provenance)
	fmt.Fprintf(&b, "| sbom | `%s` |\n", sbom)
	fmt.Fprintf(&b, "| signature | `%s` |\n", NormalizeSignatureStatus(build.Signature))
	if build.Trigger == TriggerBaseUpdate {
		b.WriteString("\nThis pull request updates the recipe base line and the pin file together.\n")
	}
	b.WriteString("\nMerge to publish via factory sync; the platform never merges. " +
		"Once merged, factory sync publishes a new snapshot and the runtime becomes selectable at this digest.\n")
	return b.String()
}

// Propose opens or updates the pin pull request for a build whose image was
// verified. It is idempotent: the same branch contents return the existing
// open pull request, and an older open pin PR for the same runtime is closed
// as superseded before a new one is opened.
func (p *PinProposer) Propose(ctx context.Context, build Build) (PinProposal, *PinError) {
	if p == nil || p.GitHub == nil {
		return PinProposal{}, &PinError{Reason: "pin_pr_failed", Message: "pin proposer is not configured"}
	}
	if !validDigest(build.Image.Digest) {
		return PinProposal{}, &PinError{Reason: "pin_pr_failed", Message: "build has no verified image digest"}
	}
	if strings.TrimSpace(build.ImageRepository) == "" {
		return PinProposal{}, &PinError{Reason: "pin_pr_failed", Message: "build has no image repository"}
	}
	repository := build.Recipe.Repository

	fail := func(err error, fallback string) (PinProposal, *PinError) {
		if errors.Is(err, ErrAppNotConfigured) {
			return PinProposal{}, &PinError{Reason: "pin_token_missing", Message: Scrub(err.Error())}
		}
		var readErr *RecipeReadError
		if errors.As(err, &readErr) && readErr.Kind == "fetch_unauthorized" {
			return PinProposal{}, &PinError{Reason: "pin_unauthorized", Message: Scrub(readErr.Detail)}
		}
		if GitHubStatus(err) == http.StatusUnauthorized || GitHubStatus(err) == http.StatusForbidden {
			return PinProposal{}, &PinError{Reason: "pin_unauthorized", Message: Scrub(err.Error())}
		}
		return PinProposal{}, &PinError{Reason: fallback, Message: Scrub(err.Error())}
	}

	defaultBranch, defaultHead, err := p.GitHub.DefaultBranchHead(ctx, repository)
	if err != nil {
		return fail(err, "pin_pr_failed")
	}

	// Detect that the default branch recipe still matches what the build was
	// built from. For a base-update build, applying the new base to the
	// default recipe must reproduce the proposed recipe digest exactly.
	currentRecipe, found, err := p.GitHub.GetFile(ctx, repository, defaultHead, build.Recipe.Path)
	if err != nil {
		return fail(err, "pin_pr_failed")
	}
	if !found {
		return PinProposal{}, &PinError{Reason: "pin_conflict",
			Message: "recipe " + build.Recipe.Path + " is missing on the default branch"}
	}
	if build.Trigger == TriggerBaseUpdate {
		proposed, ok := ReplaceRecipeBase(currentRecipe.Content, build.Base.Reference())
		if !ok || factory.RecipeDigest(proposed) != build.Recipe.Digest {
			return PinProposal{}, &PinError{Reason: "pin_conflict",
				Message: "recipe changed on the default branch after the base-update sweep; retry the sweep"}
		}
	} else if factory.RecipeDigest(currentRecipe.Content) != build.Recipe.Digest {
		return PinProposal{}, &PinError{Reason: "pin_conflict",
			Message: "recipe changed on the default branch after the build was requested; request a build of the current commit"}
	}

	builtAt := p.now().UTC()
	if build.BuiltAt != nil {
		builtAt = build.BuiltAt.UTC()
	}
	pinContent, err := RenderPin(PinInput{
		Runtime:      build.Recipe.Name,
		RecipePath:   build.Recipe.Path,
		RecipeDigest: build.Recipe.Digest,
		Base:         build.Base.Reference(),
		Image:        build.ImageRepository + "@" + build.Image.Digest,
		Platforms:    build.Platforms.Requested,
		BuildID:      build.ID,
		BuiltFrom:    build.Recipe.Commit,
		BuiltAt:      builtAt.Format(time.RFC3339),
		Provenance:   build.ProvenanceRef,
		SBOM:         build.SBOMRef,
		Signature:    NormalizeSignatureStatus(build.Signature),
	})
	if err != nil {
		return PinProposal{}, &PinError{Reason: "pin_pr_failed", Message: "render pin file: " + Scrub(err.Error())}
	}

	desired := map[string][]byte{PinFileName(build.Recipe.Name): pinContent}
	if build.Trigger == TriggerBaseUpdate {
		desired[build.Recipe.Path] = []byte(build.RecipeYAML)
	}
	paths := make([]string, 0, len(desired))
	for path := range desired {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	branch := PinBranch(build)
	commitMessage := PinPRTitle(build)
	branchSHA, branchExists, err := p.GitHub.BranchHeadInfo(ctx, repository, branch)
	if err != nil {
		return fail(err, "pin_pr_failed")
	}
	if !branchExists {
		if err := p.GitHub.CreateBranch(ctx, repository, branch, defaultHead); err != nil {
			return fail(err, "pin_pr_failed")
		}
	} else {
		_ = branchSHA
	}
	for _, path := range paths {
		existing, exists, err := p.GitHub.GetFile(ctx, repository, branch, path)
		if err != nil {
			return fail(err, "pin_pr_failed")
		}
		content := desired[path]
		if exists && bytes.Equal(existing.Content, content) {
			continue
		}
		sha := ""
		if exists {
			sha = existing.SHA
		}
		if err := p.GitHub.PutFile(ctx, repository, branch, path, commitMessage, content, sha); err != nil {
			return fail(err, "pin_pr_failed")
		}
	}

	// Find the open PR for this branch and any superseded open pin PR for the
	// same runtime. Never leave two open pin PRs for one runtime.
	openPRs, err := p.GitHub.ListOpenPRs(ctx, repository)
	if err != nil {
		return fail(err, "pin_pr_failed")
	}
	title := PinPRTitle(build)
	body := PinPRBody(build)
	var existingPR *PullRequest
	var superseded []int
	runtimeTitlePrefix := fmt.Sprintf("runtime(%s):", build.Recipe.Name)
	for i := range openPRs {
		pr := openPRs[i]
		if pr.Base.Ref != "" && pr.Base.Ref != defaultBranch {
			continue
		}
		if pr.Head.Ref == branch {
			copied := pr
			existingPR = &copied
			continue
		}
		if strings.HasPrefix(pr.Title, runtimeTitlePrefix) &&
			strings.HasPrefix(pr.Head.Ref, "agentarch/runtime-pin/") {
			superseded = append(superseded, pr.Number)
		}
	}
	for _, number := range superseded {
		if err := p.GitHub.ClosePR(ctx, repository, number); err != nil {
			return fail(err, "pin_pr_failed")
		}
	}
	var pr PullRequest
	if existingPR != nil {
		if existingPR.Title == title && existingPR.Body == body {
			pr = *existingPR
		} else {
			updated, err := p.GitHub.UpdatePR(ctx, repository, existingPR.Number, title, body)
			if err != nil {
				return fail(err, "pin_pr_failed")
			}
			pr = updated
			if pr.Number == 0 {
				pr.Number = existingPR.Number
			}
			if pr.HTMLURL == "" {
				pr.HTMLURL = existingPR.HTMLURL
			}
		}
	} else {
		created, err := p.GitHub.CreatePR(ctx, repository, title, body, branch, defaultBranch)
		if err != nil {
			return fail(err, "pin_pr_failed")
		}
		pr = created
		// The label is best effort: a token without issues permission gets
		// 403/404 and the pin PR is still usable.
		_ = p.GitHub.AddLabel(ctx, repository, pr.Number, "runtime-pin")
	}
	return PinProposal{
		State:      PinOpen,
		Repository: repository,
		Branch:     branch,
		PRURL:      pr.HTMLURL,
		PRNumber:   pr.Number,
		Superseded: superseded,
	}, nil
}

func (p *PinProposer) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now()
	}
	return time.Now()
}
