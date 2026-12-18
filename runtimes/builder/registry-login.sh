#!/bin/sh
# Platform-owned registry login hook for the runtime build workflow.
#
# build.sh invokes this hook from registry_login after validation and context
# generation and before BuildKit starts. The hook receives:
#   REGISTRY_HOST, IMAGE_REPOSITORY, BASE_IMAGE, BASE_DIGEST, RUNTIME_NAME,
#   BUILD_ID, PLATFORMS, GITHUB_ACTOR
# plus the workflow-configured environment, secrets and OIDC tokens exposed to
# the build step.
#
# Exit contract:
#   0  login succeeded
#   2  base-registry authentication needed/failed (maps to base/base_pull_failed)
#   *  any other non-zero fails registry auth (maps to push/registry_auth_failed)
#
# The default hook logs in to GHCR only, using the job-scoped GITHUB_TOKEN
# (packages: write). It refuses to send that token to any other registry host.
# Replace or wrap this hook in the platform repository for ECR/GCR/ACR/
# Artifactory or private registries using workflow secrets or short-lived OIDC
# credentials. The hook must never print credentials or push the image itself.

set -eu

registry_host="${REGISTRY_HOST:-}"
if [ "$registry_host" != "ghcr.io" ]; then
    printf 'registry-login: the default hook only authenticates to ghcr.io; refusing to send credentials to %s\n' "${registry_host:-<unset>}" >&2
    exit 1
fi

token="${GITHUB_TOKEN:-}"
if [ -z "$token" ]; then
    printf 'registry-login: GITHUB_TOKEN is not available for ghcr.io login\n' >&2
    exit 1
fi

actor="${GITHUB_ACTOR:-github-actions}"
if ! printf '%s' "$token" | docker login ghcr.io -u "$actor" --password-stdin; then
    printf 'registry-login: docker login to ghcr.io failed\n' >&2
    exit 1
fi
