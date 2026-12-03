# syntax=docker/dockerfile:1
# One image per command (task 8.7, ADR 0016): `make images` builds each
# with PKG set (cmd/identity, cmd/gateway, cmd/vaspro-migrate,
# tools/vaspro ...). The packs, the API specs (the gateway validates
# against them) and the migrations go in every image, under /app, the
# working directory the services' defaults are relative to.
ARG GO_IMAGE=golang:1.26.11-alpine

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG PKG
RUN test -n "$PKG" || { echo "build with --build-arg PKG=cmd/<service>"; exit 1; }
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app "./${PKG}"

# distroless static, nonroot (uid 65532): no shell, no package manager.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
WORKDIR /app
COPY --from=build /out/app /app/app
COPY packs /app/packs
COPY docs/api /app/docs/api
COPY migrations /app/migrations
USER nonroot:nonroot
ENTRYPOINT ["/app/app"]
