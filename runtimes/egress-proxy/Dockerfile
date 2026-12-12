# syntax=docker/dockerfile:1
#
# AgentArch egress proxy.
#
# Build from the repository root:
#   docker build -f runtimes/egress-proxy/Dockerfile -t egress-proxy .
#
# The proxy is a stdlib-only Go program that listens for HTTP CONNECT, matches
# the requested host against a mounted allow-list, and forwards the tunnel
# without terminating TLS. The final image is distroless: it needs no shell and
# no package manager, so a compromised proxy has nothing to run.
ARG GO_DIGEST=sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
ARG DISTROLESS_DIGEST=sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@${GO_DIGEST} AS build

ARG TARGETARCH

WORKDIR /src

# The proxy and its package import only the standard library. The module graph
# still has to resolve, so copy the manifests before the sources.
COPY go.mod go.sum ./
RUN go mod download

COPY internal/egressproxy ./internal/egressproxy
COPY cmd/egress-proxy ./cmd/egress-proxy
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags='-s -w' -o /out/egress-proxy ./cmd/egress-proxy

FROM gcr.io/distroless/static-debian12:nonroot@${DISTROLESS_DIGEST}

COPY --from=build /out/egress-proxy /usr/local/bin/egress-proxy

# Distroless nonroot is 65534; the chart repeats the same identity.
USER 65534:65534
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/egress-proxy"]
