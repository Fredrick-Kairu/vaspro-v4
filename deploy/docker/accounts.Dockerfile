# accounts: build from the repository root,
#   docker build -f deploy/docker/accounts.Dockerfile .
FROM golang:1.26.11-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/accounts ./cmd/accounts

FROM alpine:3.22
# tzdata: the services work out days and months in an account's zone
# (Africa/Nairobi); Alpine has no zone data of its own.
RUN apk add --no-cache tzdata && adduser -D -H -u 10001 vaspro
WORKDIR /app
COPY packs/ packs/
# Dev only (your call, 8 Dec): sandbox-tier accounts may send live SMS on
# the pack's shared sender ID, capped at 50 a day (db-setup.sh). The
# repository's pack keeps SMS at starter; only this image's copy changes,
# and the build fails if the line it changes has moved.
RUN sed -i '/^services:/,/^[^ #]/{/^  sms:$/{n;s/^    min_tier: starter$/    min_tier: sandbox/;}}' packs/ke/pack.yaml \
 && grep -A1 -x '  sms:' packs/ke/pack.yaml | grep -qx '    min_tier: sandbox'
COPY --from=build /out/accounts /usr/local/bin/accounts
USER 10001
EXPOSE 8082 9091
ENTRYPOINT ["/usr/local/bin/accounts"]
