# syntax=docker/dockerfile:1
#
# AgentArch coding harness image.
#
# Build from the repository root:
#   docker build -f runtimes/coding/Dockerfile -t coding-harness .
#
# Everything the repo's gate needs is baked in: the Go toolchain, Helm, Python
# with PyYAML, and the resolved chart archives. The pod has no Helm repository
# access, so `make verify` runs offline from the baked charts.
ARG DEBIAN_DIGEST=sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

FROM --platform=$BUILDPLATFORM debian:bookworm-slim@${DEBIAN_DIGEST} AS build

# The build stage runs on the builder's architecture and cross-compiles the
# wrapper for TARGETARCH. The final stage runs the target binaries, so it
# installs the Go toolchain, Helm and opencode for TARGETARCH.
ARG BUILDARCH
ARG TARGETARCH
ARG GO_VERSION=1.27.5
ARG HELM_VERSION=3.22.0
ARG OPENCODE_VERSION=2.5.1
# From the release's SHA256SUMS file, checked at build time.
ARG OPENCODE_SHA256_X64=44fb9fb3de611c98ea42a1f5b5fc016952044f69afafd392b86f867b64291def
ARG OPENCODE_SHA256_ARM64=6afc1b953127381518082622e338aec53d4f11f4840d99c3123e3b8845f23372

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip jq make python3 python3-yaml tar \
    && rm -rf /var/lib/apt/lists/*

# Go, pinned to the version CI uses, for the builder's architecture.
RUN curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${BUILDARCH}.tar.gz" \
    | tar -C /usr/local -xz

# Helm for the builder, pinned to the version CI uses and verified against its
# published sum.
RUN curl -fsSL "https://get.helm.sh/helm-v${HELM_VERSION}-linux-${BUILDARCH}.tar.gz" \
        -o /tmp/helm.tar.gz \
    && expected="$(curl -fsSL "https://get.helm.sh/helm-v${HELM_VERSION}-linux-${BUILDARCH}.tar.gz.sha256sum" | awk '{print $1}')" \
    && echo "${expected}  /tmp/helm.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/helm.tar.gz -C /tmp \
    && install -m 0755 "/tmp/linux-${BUILDARCH}/helm" /usr/local/bin/helm

ENV PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin \
    GOTOOLCHAIN=local \
    GOMODCACHE=/opt/agentarch/gomodcache \
    GOCACHE=/opt/agentarch/gocache

WORKDIR /src

# Warm the module cache for the committed go.sum. A change that adds a
# dependency can still fetch it through the egress proxy; a change that does
# not needs no network.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# The wrapper is stdlib-only, so it builds without the module's dependencies.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath -o /out/agentarch-harness ./runtimes/coding/entrypoint

# Resolve the chart dependencies once, at build time. The wrapper copies these
# archives into the checkout after the clone.
RUN make helm-deps \
    && mkdir -p /out/charts \
    && cp deploy/charts/*.tgz /out/charts/

FROM debian:bookworm-slim@${DEBIAN_DIGEST}

ARG TARGETARCH
ARG GO_VERSION=1.27.5
ARG HELM_VERSION=3.22.0
ARG OPENCODE_VERSION=2.5.1
# From the release's SHA256SUMS file, checked at build time.
ARG OPENCODE_SHA256_X64=44fb9fb3de611c98ea42a1f5b5fc016952044f69afafd392b86f867b64291def
ARG OPENCODE_SHA256_ARM64=6afc1b953127381518082622e338aec53d4f11f4840d99c3123e3b8845f23372

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip jq make python3 python3-yaml tar \
    && rm -rf /var/lib/apt/lists/*

# The same Go toolchain the gate needs, for this image's architecture.
RUN curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${TARGETARCH}.tar.gz" \
    | tar -C /usr/local -xz

# Helm for the gate, verified against its published sum.
RUN curl -fsSL "https://get.helm.sh/helm-v${HELM_VERSION}-linux-${TARGETARCH}.tar.gz" \
        -o /tmp/helm.tar.gz \
    && expected="$(curl -fsSL "https://get.helm.sh/helm-v${HELM_VERSION}-linux-${TARGETARCH}.tar.gz.sha256sum" | awk '{print $1}')" \
    && echo "${expected}  /tmp/helm.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/helm.tar.gz -C /tmp \
    && install -m 0755 "/tmp/linux-${TARGETARCH}/helm" /usr/local/bin/helm \
    && rm -rf "/tmp/linux-${TARGETARCH}" /tmp/helm.tar.gz

# The harness. The published tarball is checked against its SHA256SUMS entry
# before it is installed; a mismatch fails the image build.
RUN case "${TARGETARCH}" in \
        amd64) asset=linux-x64; sum="${OPENCODE_SHA256_X64}" ;; \
        arm64) asset=linux-arm64; sum="${OPENCODE_SHA256_ARM64}" ;; \
        *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE_VERSION}/opencode-${asset}.tar.gz" \
        -o /tmp/opencode.tar.gz \
    && echo "${sum}  /tmp/opencode.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/opencode.tar.gz -C /usr/local/bin opencode \
    && chmod 0755 /usr/local/bin/opencode \
    && rm -f /tmp/opencode.tar.gz

COPY --from=build /out/agentarch-harness /usr/local/bin/agentarch-harness
COPY --from=build /out/charts /opt/agentarch/charts
COPY --from=build /opt/agentarch/gomodcache /opt/agentarch/gomodcache

# The baked cache at /opt/agentarch/gomodcache is a read-only seed, not the
# working cache: the pod's root filesystem is read-only and runs as uid 65534.
# $HOME is a writable emptyDir, so modules downloaded for a repository's own
# go.sum live under /home/agent/go/pkg/mod for one run only. GOPROXY serves the
# baked AgentArch dependencies from the seed through the local module-proxy
# layout first, then proxy.golang.org, and falls back to direct VCS fetches for
# modules whose proxy download redirects to a host outside the egress
# allow-list (for example storage.googleapis.com). The pipe fallback does not
# widen the egress allow-list; checksum verification remains on.
ENV PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin \
    GOTOOLCHAIN=local \
    GOMODCACHE=/home/agent/go/pkg/mod \
    GOCACHE=/home/agent/.cache/go-build \
    GOPROXY=file:///opt/agentarch/gomodcache/cache/download,https://proxy.golang.org|direct \
    HOME=/home/agent

# The pod's security context already enforces non-root, a read-only root and no
# capabilities; the image states it too.
USER 65534:65534

ENTRYPOINT ["/usr/local/bin/agentarch-harness"]
