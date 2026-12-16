# syntax=docker/dockerfile:1
#
# AgentArch independent verification runner image.
#
# Build from the repository root:
#   docker build -f runtimes/verify/Dockerfile -t verify-runner .
#
# The runner checks out the exact target commit read-only, runs the
# platform-configured checks, asks the verifier model for an independent
# review, and emits structured markers. It never edits, commits, pushes or
# opens a pull request.
ARG DEBIAN_DIGEST=sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

FROM --platform=$BUILDPLATFORM debian:bookworm-slim@${DEBIAN_DIGEST} AS build

ARG BUILDARCH
ARG TARGETARCH
ARG GO_VERSION=1.27.5

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip jq make python3 python3-yaml tar \
    && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${BUILDARCH}.tar.gz" \
    | tar -C /usr/local -xz

ENV PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin \
    GOTOOLCHAIN=local

WORKDIR /src/runtimes/verify/entrypoint
COPY runtimes/verify/entrypoint /src/runtimes/verify/entrypoint
RUN go mod init agentarch-verify

RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath -o /out/agentarch-verify .

FROM debian:bookworm-slim@${DEBIAN_DIGEST}

ARG TARGETARCH
ARG GO_VERSION=1.27.5

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip jq make python3 python3-yaml tar \
    && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${TARGETARCH}.tar.gz" \
    | tar -C /usr/local -xz

COPY --from=build /out/agentarch-verify /usr/local/bin/agentarch-verify

# $HOME is the pod's writable emptyDir. The module and build caches are per
# run there, and the pipe in GOPROXY lets a module whose proxy download
# redirects to storage.googleapis.com fall back to a direct GitHub fetch
# without adding that host to the egress allow-list. Checksums stay verified.
ENV PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin \
    GOTOOLCHAIN=local \
    GOMODCACHE=/home/agent/go/pkg/mod \
    GOCACHE=/home/agent/.cache/go-build \
    GOPROXY=https://proxy.golang.org|direct \
    HOME=/home/agent

USER 65534:65534

ENTRYPOINT ["/usr/local/bin/agentarch-verify"]
