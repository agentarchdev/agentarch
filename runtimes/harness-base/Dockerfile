# syntax=docker/dockerfile:1
#
# AgentArch generic platform harness base image.
#
# Build from the repository root:
#   docker build -f runtimes/harness-base/Dockerfile -t harness-base .
#
# This base carries both wrappers behind the dispatcher entrypoint, opencode,
# git and common shell tools, and the non-root/read-only sandbox contract. It
# deliberately carries no language toolchains and no repository caches: runtime
# recipes build on top of it and install whatever a workspace needs at image
# build time. One runtime image serves both coding and verification; the
# platform selects the role through AGENTARCH_RUNNER_ROLE.
ARG DEBIAN_DIGEST=sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

FROM --platform=$BUILDPLATFORM debian:bookworm-slim@${DEBIAN_DIGEST} AS build

ARG BUILDARCH
ARG TARGETARCH
ARG GO_VERSION=1.27.5

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip tar xz-utils \
    && rm -rf /var/lib/apt/lists/*

# The Go toolchain exists only in the build stage to compile the stdlib-only
# wrappers and dispatcher. It is not copied into the published base.
RUN curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${BUILDARCH}.tar.gz" \
    | tar -C /usr/local -xz

ENV PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin \
    GOTOOLCHAIN=local

WORKDIR /src

COPY runtimes/coding/entrypoint /src/harness
COPY runtimes/verify/entrypoint /src/verify
COPY runtimes/harness-base/dispatcher /src/dispatcher

RUN cd /src/harness && go mod init agentarch-harness \
    && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
        go build -trimpath -o /out/agentarch-harness .
RUN cd /src/verify && go mod init agentarch-verify \
    && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
        go build -trimpath -o /out/agentarch-verify .
RUN cd /src/dispatcher && go mod init agentarch-dispatcher \
    && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
        go build -trimpath -o /out/agentarch-dispatcher .

FROM debian:bookworm-slim@${DEBIAN_DIGEST}

ARG TARGETARCH
ARG OPENCODE_VERSION=2.5.1
# From the release's SHA256SUMS file, checked at build time.
ARG OPENCODE_SHA256_X64=44fb9fb3de611c98ea42a1f5b5fc016952044f69afafd392b86f867b64291def
ARG OPENCODE_SHA256_ARM64=6afc1b953127381518082622e338aec53d4f11f4840d99c3123e3b8845f23372

# Common tools only: no Go, Helm, Python, Node or language toolchains, and no
# repository caches or baked chart archives. A runtime recipe installs those.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git gzip jq tar xz-utils \
    && rm -rf /var/lib/apt/lists/*

# The harness binary is checked against its published SHA256SUMS entry before
# it is installed; a mismatch fails the image build.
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
COPY --from=build /out/agentarch-verify /usr/local/bin/agentarch-verify
COPY --from=build /out/agentarch-dispatcher /usr/local/bin/agentarch-dispatcher

# $HOME is the pod's writable emptyDir; the root filesystem stays read-only and
# the pod runs as uid 65534. The adapter sets HOME at run time as well.
ENV PATH=/usr/local/bin:/usr/bin:/bin \
    HOME=/home/agent

USER 65534:65534

# The platform sets AGENTARCH_RUNNER_ROLE to "coding" or "verify"; the
# dispatcher execs the matching wrapper binary.
ENTRYPOINT ["/usr/local/bin/agentarch-dispatcher"]
