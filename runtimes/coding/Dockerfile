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

FROM debian:bookworm-slim@${DEBIAN_DIGEST} AS build

ARG GO_VERSION=1.27.5
ARG HELM_VERSION=3.22.0
ARG OPENCODE_VERSION=2.5.1
# From the release's SHA256SUMS file, checked at build time.
ARG OPENCODE_SHA256=44fb9fb3de611c98ea42a1f5b5fc016952044f69afafd392b86f867b64291def

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip jq make python3 python3-yaml tar \
    && rm -rf /var/lib/apt/lists/*

# Go, pinned to the version CI uses.
RUN curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" \
    | tar -C /usr/local -xz

# Helm, pinned to the version CI uses and verified against its published sum.
RUN curl -fsSL "https://get.helm.sh/helm-v${HELM_VERSION}-linux-amd64.tar.gz" \
        -o /tmp/helm.tar.gz \
    && expected="$(curl -fsSL "https://get.helm.sh/helm-v${HELM_VERSION}-linux-amd64.tar.gz.sha256sum" | awk '{print $1}')" \
    && echo "${expected}  /tmp/helm.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/helm.tar.gz -C /tmp \
    && install -m 0755 /tmp/linux-amd64/helm /usr/local/bin/helm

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
RUN CGO_ENABLED=0 go build -trimpath -o /out/agentarch-harness ./runtimes/coding/entrypoint

# Resolve the chart dependencies once, at build time. The wrapper copies these
# archives into the checkout after the clone.
RUN make helm-deps \
    && mkdir -p /out/charts \
    && cp deploy/charts/*.tgz /out/charts/

FROM debian:bookworm-slim@${DEBIAN_DIGEST}

ARG GO_VERSION=1.27.5
ARG OPENCODE_VERSION=2.5.1
ARG OPENCODE_SHA256=44fb9fb3de611c98ea42a1f5b5fc016952044f69afafd392b86f867b64291def

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip jq make python3 python3-yaml tar \
    && rm -rf /var/lib/apt/lists/*

# The same Go toolchain the gate needs.
COPY --from=build /usr/local/go /usr/local/go

# The harness. The published tarball is checked against its SHA256SUMS entry
# before it is installed; a mismatch fails the image build.
RUN curl -fsSL "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE_VERSION}/opencode-linux-x64.tar.gz" \
        -o /tmp/opencode.tar.gz \
    && echo "${OPENCODE_SHA256}  /tmp/opencode.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/opencode.tar.gz -C /usr/local/bin opencode \
    && chmod 0755 /usr/local/bin/opencode \
    && rm -f /tmp/opencode.tar.gz

COPY --from=build /out/agentarch-harness /usr/local/bin/agentarch-harness
COPY --from=build /out/charts /opt/agentarch/charts
COPY --from=build /opt/agentarch/gomodcache /opt/agentarch/gomodcache

ENV PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin \
    GOTOOLCHAIN=local \
    GOMODCACHE=/opt/agentarch/gomodcache \
    GOCACHE=/home/agent/.cache/go-build \
    HOME=/home/agent

# The pod's security context already enforces non-root, a read-only root and no
# capabilities; the image states it too.
USER 65534:65534

ENTRYPOINT ["/usr/local/bin/agentarch-harness"]
