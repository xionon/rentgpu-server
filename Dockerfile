# syntax=docker/dockerfile:1.7@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

ARG GO_IMAGE=docker.io/library/golang:1.25.7-bookworm@sha256:564e366a28ad1d70f460a2b97d1d299a562f08707eb0ecb24b659e5bd6c108e1
ARG LLAMA_IMAGE=ghcr.io/ggml-org/llama.cpp:server-cuda12-b10236@sha256:fd68d13013141833e8214ecad6e1fbefb532db6a00b980cdecfe33603dbf2675

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY *.go ./
RUN --mount=type=cache,target=/root/.cache/go-build go test ./...
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/rentgpu-supervisor .

FROM build AS test
RUN --mount=type=cache,target=/root/.cache/go-build go test -race ./...

FROM ${LLAMA_IMAGE} AS runtime
ARG VCS_REF=unknown
LABEL org.opencontainers.image.title="rentgpu-server" \
      org.opencontainers.image.description="Tailnet-ready llama.cpp process supervisor" \
      org.opencontainers.image.source="https://github.com/xionon/rentgpu-server" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.revision=$VCS_REF
COPY --from=build /out/rentgpu-supervisor /usr/local/bin/rentgpu-supervisor
ENV RENTGPU_LISTEN_ADDR=:8080 \
    RENTGPU_CHILD_ADDR=127.0.0.1:8081 \
    RENTGPU_LLAMA_SERVER=/app/llama-server \
    RENTGPU_TAILSCALE_STATE_DIR=/tmp/rentgpu-tsnet \
    LLAMA_ARG_HOST=127.0.0.1 \
    LLAMA_ARG_PORT=8081
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/rentgpu-supervisor"]
