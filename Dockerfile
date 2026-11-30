# syntax=docker/dockerfile:1

# Multi-stage build of the API. Base images are pinned by tag and digest so a
# rebuild uses exactly the same toolchain and runtime (bump both together).

# ---- build ------------------------------------------------------------------
FROM golang:1.26.11-alpine3.24@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build

WORKDIR /src

# Dependencies first, in their own layer: it is rebuilt only when go.mod or
# go.sum change, not on every source edit. GOFLAGS=-mod=readonly fails the
# build instead of silently editing go.mod.
ENV CGO_ENABLED=0 GOFLAGS=-mod=readonly
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download && go mod verify

COPY cmd ./cmd
COPY internal ./internal

# Static binary (no cgo: pgx is pure Go), with no local paths (-trimpath),
# no VCS stamp (the build context has no .git) and no symbol tables.
# Migrations are embedded, so the binary is the only artifact needed.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/api ./cmd/api

# ---- runtime ----------------------------------------------------------------
# Alpine instead of scratch/distroless: compose's healthcheck runs busybox
# wget against /readyz (plan §1), and the base already ships the CA bundle
# for an https provider. No package manager step, no Go toolchain.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

COPY --from=build /out/api /usr/local/bin/api

# Numeric UID/GID so the runtime can verify the user is not root
# (runAsNonRoot) without reading /etc/passwd. 65532 is the conventional
# "nonroot" id; the image has no other files it needs to own.
USER 65532:65532

EXPOSE 8080

# Exec form: the binary is PID 1 and receives SIGTERM directly (no shell in
# between), which starts the graceful shutdown of cmd/api.
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/api"]
