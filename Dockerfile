# factoryctl, the configuration-tree validator, and /migrate, the database
# migration hook binary, as one container image.
#
# The image exists so a configuration repository can run the same loader the
# platform runs without cloning this repository or holding a token:
#
#   docker run --rm -v "$PWD:/config:ro" \
#     ghcr.io/agentarchdev/agentarch/factoryctl:latest validate --source /config
#
# Entrypoint is factoryctl itself, so every argument is a factoryctl argument.
# /migrate is present for the control-plane chart's pre-install/pre-upgrade
# migration Job, which overrides the command. There is no shell in the final
# image.
#
# Both stages are pinned by digest. The toolchain digest publishes a
# multi-architecture index, so a buildx build for linux/amd64 and linux/arm64
# uses the matching builder manifest. Update a pin only with its tag, so the
# digest and the version in this comment stay in step.

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
# The module cache is populated before the source is copied, so a change to a
# file does not download the module graph again.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal

# CGO off keeps the binary static; the runtime stage has no libc to lend it.
# -trimpath removes build-host paths from the binary. -buildvcs=false keeps the
# build reproducible when the Docker context carries no Git metadata.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w" \
      -o /out/factoryctl ./cmd/factoryctl && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w" \
      -o /out/migrate ./cmd/migrate

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

ARG VERSION=dev

LABEL org.opencontainers.image.title="factoryctl" \
      org.opencontainers.image.description="Validator for an AgentArch configuration tree" \
      org.opencontainers.image.source="https://github.com/agentarchdev/agentarch" \
      org.opencontainers.image.url="https://github.com/agentarchdev/agentarch/blob/main/docs/team-config.md#validator-image" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="Apache-2.0"

COPY --from=build /out/factoryctl /factoryctl
COPY --from=build /out/migrate /migrate

# distroless:nonroot already selects UID/GID 65532; naming it keeps the
# contract visible if the base ever changes.
USER nonroot:nonroot
ENTRYPOINT ["/factoryctl"]
