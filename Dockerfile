# --- Build stage -------------------------------------------------------------
FROM golang:1.27.5-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build \
    -ldflags="-s -w -X quasar/internal/version.Version=${VERSION}" \
    -o /quasar ./cmd/server

# --- Runtime stage -----------------------------------------------------------
# git is needed for "Git build" deploys; docker-cli + compose plugin for
# "Docker Compose" deploys (both talk to the socket proxy via DOCKER_HOST).
# No buildx, on purpose: the socket proxy (still in 3.4) refuses the upgrade BuildKit
# needs on /grpc, and buildx then hangs starting a builder container of its own.
FROM alpine:3.25
RUN apk add --no-cache ca-certificates git docker-cli docker-cli-compose
COPY --from=build /quasar /usr/local/bin/quasar
EXPOSE 8080
ENTRYPOINT ["quasar"]
