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
	recipePath := flag.String("recipe", "", "path to the decoded recipe file")
	runtimeName := flag.String("runtime", "", "runtime name")
	buildID := flag.String("build-id", "", "build id")
	recipeDigest := flag.String("recipe-digest", "", "expected recipe digest")
	baseImage := flag.String("base-image", "", "requested base image repository")
	baseDigest := flag.String("base-digest", "", "requested base digest")
	platforms := flag.String("platforms", "", "comma-separated requested platforms")
	commit := flag.String("commit", "", "recipe commit")
	manifestPath := flag.String("harness-manifest", "runtimes/harness-base.yaml", "platform harness base manifest")
	outDir := flag.String("out-dir", "", "output directory for Dockerfile and setup.sh")
	flag.Parse()

	fail := func(stage, reason, message string) {
		doc, _ := json.Marshal(failureDoc{Stage: stage, Reason: reason, Message: runtimebuild.Scrub(runtimebuild.Truncate(message, runtimebuild.MaxFailureMessage))})
		fmt.Println(string(doc))
		os.Exit(2)
	}

	if strings.TrimSpace(*outDir) == "" {
		fail("validation", "bad_request", "--out-dir is required")
	}
	raw, err := os.ReadFile(*recipePath)
	if err != nil {
		fail("validation", "bad_request", fmt.Sprintf("read recipe: %v", err))
	}
	if len(raw) > factory.MaxRecipeBytes {
		fail("validation", "recipe_too_large", fmt.Sprintf("recipe is %d bytes; the maximum is %d", len(raw), factory.MaxRecipeBytes))
	}
	actualDigest := factory.RecipeDigest(raw)
	if strings.TrimSpace(*recipeDigest) != actualDigest {
		fail("validation", "recipe_invalid", fmt.Sprintf("recipe_digest %q does not match sha256 of the recipe content %q", *recipeDigest, actualDigest))
	}
	manifest, err := factory.LoadHarnessBaseManifest(*manifestPath)
	if err != nil {
		fail("validation", "base_digest_mismatch", fmt.Sprintf("platform harness base manifest is invalid: %v", err))
	}
	if strings.TrimSpace(*baseImage) != manifest.Repository {
		fail("validation", "base_not_harness", fmt.Sprintf("base_image %q is not the platform harness base %s", *baseImage, manifest.Repository))
	}
	if strings.TrimSpace(*baseDigest) != manifest.Digest {
		fail("validation", "base_digest_mismatch", fmt.Sprintf("base_digest %q does not match the platform pinned harness base digest %s", *baseDigest, manifest.Digest))
	}
	recipe, failure := runtimebuild.ValidateRecipeBytes("runtimes/"+*runtimeName+".yaml", *runtimeName, raw, manifest.Reference())
	if failure != nil {
		fail(failure.Stage, failure.Reason, failure.Message)
	}
	if len(*platforms) > 0 {
		requested := strings.Split(*platforms, ",")
		for _, platform := range recipe.RecipePlatforms() {
			_ = platform
		}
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
				fail("validation", "platforms_invalid", fmt.Sprintf("platform %s is not enabled by the recipe", platform))
			}
		}
	}
	dockerfile := runtimebuild.GenerateDockerfile(recipe, runtimebuild.BaseRef{
		Image: manifest.Repository, Digest: manifest.Digest,
	}, actualDigest, *commit)
	setup := runtimebuild.GenerateSetupScript(recipe)
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		fail("validation", "bad_request", fmt.Sprintf("create output directory: %v", err))
	}
	if err := os.WriteFile(filepath.Join(*outDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		fail("validation", "bad_request", fmt.Sprintf("write Dockerfile: %v", err))
	}
	if err := os.WriteFile(filepath.Join(*outDir, "setup.sh"), []byte(setup), 0o644); err != nil {
		fail("validation", "bad_request", fmt.Sprintf("write setup.sh: %v", err))
	}
	sum := sha256.Sum256(raw)
	fmt.Printf(`{"validated":true,"runtime":%q,"build_id":%q,"recipe_digest":%q,"sha256":%q}`+"\n",
		recipe.Name, *buildID, actualDigest, hex.EncodeToString(sum[:]))
}
