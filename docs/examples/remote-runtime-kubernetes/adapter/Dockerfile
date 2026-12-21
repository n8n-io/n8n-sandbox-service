# The image of the adapter. The build context is the repository root, because
# the module has a "replace" for the main module and imports its generated
# bindings:
#   docker build --platform linux/amd64 -f docs/examples/remote-runtime-kubernetes/adapter/Dockerfile .

# The builder runs on the platform of the build machine and cross-compiles, so a
# build for another architecture needs no emulation. The pin is the one of
# Dockerfile.runner-remote.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
COPY docs/examples/remote-runtime-kubernetes/adapter/go.mod docs/examples/remote-runtime-kubernetes/adapter/go.sum docs/examples/remote-runtime-kubernetes/adapter/
RUN cd docs/examples/remote-runtime-kubernetes/adapter && go mod download
COPY . .

RUN cd docs/examples/remote-runtime-kubernetes/adapter \
    && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/adapter ./cmd/adapter

# Nothing but the binary and the CA certificates: the adapter needs them for the
# registry of the volumes. The numeric user is not root.
FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/adapter /adapter

USER 65532:65532

EXPOSE 8443

ENTRYPOINT ["/adapter"]
