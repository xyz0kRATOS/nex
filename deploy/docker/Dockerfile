# syntax=docker/dockerfile:1
#
# Multi-stage build for all nex binaries. Pick the image with --target:
#   docker build -f deploy/docker/Dockerfile --target server -t nex-server .
#   docker build -f deploy/docker/Dockerfile --target agent  -t nex-agent  .

ARG GO_VERSION=1.26.3
ARG NODE_VERSION=22.22

# --- dashboard (static files; architecture-independent) ------------------------
FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
COPY --from=web /src/internal/webui/dist ./internal/webui/dist
ARG TARGETOS TARGETARCH
ARG VERSION=dev COMMIT=unknown DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w \
        -X github.com/xyz0kRATOS/nex/internal/version.Version=${VERSION} \
        -X github.com/xyz0kRATOS/nex/internal/version.Commit=${COMMIT} \
        -X github.com/xyz0kRATOS/nex/internal/version.Date=${DATE}" \
      -o /out/ ./cmd/nex-server ./cmd/nex-agent ./cmd/nexctl \
 && mkdir -p /out/var/lib/nex /out/var/lib/nex-shared /out/var/lib/nex-agent

# --- nex-server: unprivileged, distroless ------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot AS server
COPY --from=build /out/nex-server /out/nexctl /usr/local/bin/
# Owned by the nonroot user so a fresh named volume inherits writable ownership.
COPY --from=build --chown=65532:65532 /out/var/lib/nex /var/lib/nex
# Shared with the bundled agent: holds the ingest token the server provisions.
COPY --from=build --chown=65532:65532 /out/var/lib/nex-shared /var/lib/nex-shared
USER nonroot:nonroot
EXPOSE 8080 4317
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/nex-server", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/nex-server"]

# --- nex-agent ------------------------------------------------------------------
# Runs as root because it reads the Docker socket and host /proc (mounted read-only).
FROM gcr.io/distroless/static-debian12:latest AS agent
COPY --from=build /out/nex-agent /usr/local/bin/
COPY --from=build /out/var/lib/nex-agent /var/lib/nex-agent
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/nex-agent", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/nex-agent"]
