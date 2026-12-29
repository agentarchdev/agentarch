# syntax=docker/dockerfile:1
#
# AgentArch control-plane image.
#
# Build from the repository root:
#   docker build -f deploy/images/control-plane/Dockerfile -t control-plane .
#
# The published multi-arch image is built by
# .github/workflows/control-plane-image.yml and pinned by digest in
# deploy/values-production.example.yaml and release values.
#
# Both stages are pinned by digest. Update a pin only with its tag so the
# digest and the version in this comment stay in step.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src
# Populate the module cache before copying source so a source change does not
# redownload the module graph.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal

# CGO off keeps the binary static for the distroless runtime stage.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/control-plane ./cmd/control-plane

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

ARG VERSION=dev

LABEL org.opencontainers.image.title="agentarch-control-plane" \
      org.opencontainers.image.description="AgentArch run API and Temporal worker" \
      org.opencontainers.image.source="https://github.com/agentarchdev/agentarch" \
      org.opencontainers.image.url="https://github.com/agentarchdev/agentarch/blob/main/deploy/README.md" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="Apache-2.0"

COPY --from=build /out/control-plane /control-plane

# distroless:nonroot is UID/GID 65532; naming it keeps the contract visible.
USER nonroot:nonroot
EXPOSE 8080 9090
ENTRYPOINT ["/control-plane"]
