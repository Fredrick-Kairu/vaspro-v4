# applications: build from the repository root,
#   docker build -f deploy/docker/applications.Dockerfile .
FROM golang:1.26.11-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/applications ./cmd/applications

FROM alpine:3.22
# tzdata: the services work out days and months in an account's zone
# (Africa/Nairobi); Alpine has no zone data of its own.
RUN apk add --no-cache tzdata && adduser -D -H -u 10001 vaspro
WORKDIR /app
COPY packs/ packs/
COPY --from=build /out/applications /usr/local/bin/applications
USER 10001
EXPOSE 8089
ENTRYPOINT ["/usr/local/bin/applications"]
