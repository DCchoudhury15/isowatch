# syntax=docker/dockerfile:1

# isowatch-proxy: a PostgreSQL proxy that tracks the traffic of apps in any
# language for IsoWatch. See docs/proxy.md.
#
#   docker build -f docker/proxy.Dockerfile --build-arg VERSION=0.1.0 -t isowatch-proxy .
#   docker run --rm -p 6432:6432 -p 9187:9187 -e PGPASSWORD isowatch-proxy \
#     -upstream db:5432 -dsn postgres://isowatch@db:5432/app -watch-all -http :9187
#
# Ports:
#   6432   apps connect here instead of to PostgreSQL
#   9187   /stats and /coverage, when started with -http :9187
#
# Every flag can also be set with its ISOWATCH_* environment variable. The
# password of the -dsn user comes from PGPASSWORD, so it stays out of the
# command line.

# The build runs on the build machine's own platform. The SQL parser
# (pg_query) is C code, so building for the other architecture needs a C
# cross compiler; it is installed only then.
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
ARG TARGETARCH
RUN host=$(dpkg --print-architecture); \
    if [ "$TARGETARCH" != "$host" ]; then \
      case "$TARGETARCH" in \
        arm64) pkgs="gcc-aarch64-linux-gnu libc6-dev-arm64-cross" ;; \
        amd64) pkgs="gcc-x86-64-linux-gnu libc6-dev-amd64-cross" ;; \
        *) echo "no cross compiler for $TARGETARCH" >&2; exit 1 ;; \
      esac; \
      apt-get update && apt-get install -y --no-install-recommends $pkgs && rm -rf /var/lib/apt/lists/*; \
    fi
# Go in this image can be older than the version go.mod asks for. Get that one
# then.
ENV GOTOOLCHAIN=auto
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=0.0.0-dev
# A static binary: Go's own DNS and user lookups (netgo, osusergo), and the
# C code linked in, so it runs on an image without a C library.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    host=$(dpkg --print-architecture); \
    if [ "$TARGETARCH" != "$host" ]; then \
      case "$TARGETARCH" in arm64) export CC=aarch64-linux-gnu-gcc ;; amd64) export CC=x86_64-linux-gnu-gcc ;; esac; \
    fi; \
    CGO_ENABLED=1 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -tags netgo,osusergo \
      -ldflags "-s -w -X main.version=${VERSION} -linkmode external -extldflags -static" \
      -o /out/isowatch-proxy ./cmd/isowatch-proxy

# Static binary on distroless: no shell, no package manager, CA
# certificates and time zones included, runs as uid 65532 (nonroot).
FROM gcr.io/distroless/static-debian13:nonroot
ARG VERSION=0.0.0-dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="isowatch-proxy" \
      org.opencontainers.image.description="PostgreSQL proxy that finds lost updates and write skew in the traffic of apps in any language." \
      org.opencontainers.image.source="https://github.com/DCchoudhury15/isowatch" \
      org.opencontainers.image.url="https://github.com/DCchoudhury15/isowatch" \
      org.opencontainers.image.documentation="https://github.com/DCchoudhury15/isowatch/blob/main/docs/proxy.md" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"
COPY --from=build /out/isowatch-proxy /usr/local/bin/isowatch-proxy
COPY LICENSE /usr/share/doc/isowatch/LICENSE
USER 65532:65532
EXPOSE 6432 9187
ENTRYPOINT ["/usr/local/bin/isowatch-proxy"]
