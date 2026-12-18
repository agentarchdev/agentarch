// Command runtime-build-context validates a runtime recipe at a build's
// requested commit and writes the platform-controlled build context
// (Dockerfile and setup.sh) into an output directory.
//
// It runs inside the trusted platform checkout of the GitHub Actions build
// workflow. On a validation failure it prints one JSON object
// {"stage":"validation","reason":"...","message":"..."} to stdout and exits 2
// so the build script can map the failure to the bounded taxonomy.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
)

type failureDoc struct {
	Stage   string `json:"stage"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("runtime-build-context", flag.ContinueOnError)
	flags.SetOutput(stderr)
	recipePath := flags.String("recipe", "", "path to the decoded recipe file")
	runtimeName := flags.String("runtime", "", "runtime name")
	buildID := flags.String("build-id", "", "build id")
	recipeDigest := flags.String("recipe-digest", "", "expected recipe digest")
	baseImage := flags.String("base-image", "", "requested base image repository")
	baseDigest := flags.String("base-digest", "", "requested base digest")
	platforms := flags.String("platforms", "", "comma-separated requested platforms")
	commit := flags.String("commit", "", "recipe commit")
	manifestPath := flags.String("harness-manifest", "runtimes/harness-base.yaml", "platform harness base manifest")
	outDir := flags.String("out-dir", "", "output directory for Dockerfile and setup.sh")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	fail := func(stage, reason, message string) int {
		doc, _ := json.Marshal(failureDoc{Stage: stage, Reason: reason, Message: runtimebuild.Scrub(runtimebuild.Truncate(message, runtimebuild.MaxFailureMessage))})
		fmt.Fprintln(stdout, string(doc))
		return 2
	}

	if strings.TrimSpace(*outDir) == "" {
		return fail("validation", "bad_request", "--out-dir is required")
	}
	raw, err := os.ReadFile(*recipePath)
	if err != nil {
		return fail("validation", "bad_request", fmt.Sprintf("read recipe: %v", err))
	}
	if len(raw) > factory.MaxRecipeBytes {
		return fail("validation", "recipe_too_large", fmt.Sprintf("recipe is %d bytes; the maximum is %d", len(raw), factory.MaxRecipeBytes))
	}
	actualDigest := factory.RecipeDigest(raw)
	if strings.TrimSpace(*recipeDigest) != actualDigest {
		return fail("validation", "recipe_invalid", fmt.Sprintf("recipe_digest %q does not match sha256 of the recipe content %q", *recipeDigest, actualDigest))
	}
	manifest, err := factory.LoadHarnessBaseManifest(*manifestPath)
	if err != nil {
		return fail("validation", "base_digest_mismatch", fmt.Sprintf("platform harness base manifest is invalid: %v", err))
	}
	requestedBase := strings.TrimSpace(*baseImage)
	requestedDigest := strings.TrimSpace(*baseDigest)
	if !manifestAllowsRepository(manifest, requestedBase) {
		return fail("validation", "base_not_harness", fmt.Sprintf("base_image %q is not the platform harness base %s or a listed mirror", requestedBase, strings.Join(append([]string{manifest.Repository}, manifest.Mirrors...), ", ")))
	}
	if requestedDigest != manifest.Digest {
		return fail("validation", "base_digest_mismatch", fmt.Sprintf("base_digest %q does not match the platform pinned harness base digest %s", requestedDigest, manifest.Digest))
	}
	// The verified dispatched base (manifest repository or a listed mirror at
	// the exact manifest digest) is the recipe's trust root for this build.
	verifiedBase := runtimebuild.BaseRef{Image: requestedBase, Digest: requestedDigest}
	recipe, failure := runtimebuild.ValidateRecipeBytes("runtimes/"+*runtimeName+".yaml", *runtimeName, raw, verifiedBase.Reference())
	if failure != nil {
		return fail(failure.Stage, failure.Reason, failure.Message)
	}
	if len(*platforms) > 0 {
		requested := strings.Split(*platforms, ",")
		// Requested platforms were validated at request time; the workflow
		// still asserts the recipe's own platform set allows them.
		allowed := map[string]bool{}
		for _, platform := range recipe.RecipePlatforms() {
			allowed[platform] = true
		}
		for _, platform := range requested {
			platform = strings.TrimSpace(platform)
			if platform == "" {
				continue
			}
			if !allowed[platform] {
				return fail("validation", "platforms_invalid", fmt.Sprintf("platform %s is not enabled by the recipe", platform))
			}
		}
	}
	dockerfile := runtimebuild.GenerateDockerfile(recipe, verifiedBase, actualDigest, *commit)
	setup := runtimebuild.GenerateSetupScript(recipe)
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return fail("validation", "bad_request", fmt.Sprintf("create output directory: %v", err))
	}
	if err := os.WriteFile(filepath.Join(*outDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return fail("validation", "bad_request", fmt.Sprintf("write Dockerfile: %v", err))
	}
	if err := os.WriteFile(filepath.Join(*outDir, "setup.sh"), []byte(setup), 0o644); err != nil {
		return fail("validation", "bad_request", fmt.Sprintf("write setup.sh: %v", err))
	}
	sum := sha256.Sum256(raw)
	fmt.Fprintf(stdout, `{"validated":true,"runtime":%q,"build_id":%q,"recipe_digest":%q,"sha256":%q}`+"\n",
		recipe.Name, *buildID, actualDigest, hex.EncodeToString(sum[:]))
	return 0
}

func manifestAllowsRepository(manifest factory.HarnessBaseManifest, repository string) bool {
	if repository == manifest.Repository {
		return true
	}
	for _, mirror := range manifest.Mirrors {
		if repository == mirror {
			return true
		}
	}
	return false
}
