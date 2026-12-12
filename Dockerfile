# syntax=docker/dockerfile:1

# Build the single static binary the release workflow ships, then put it in a
# small runtime image. The version and commit are stamped the same way
# .github/workflows/release.yml does it.
FROM golang:1.27-alpine AS build
ARG VERSION=dev
ARG COMMIT=
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X quick2api/internal/buildinfo.Version=${VERSION} -X quick2api/internal/buildinfo.Commit=${COMMIT}" \
    -o /out/quick2api ./cmd/quick2api

FROM alpine:3.21
# CA certificates for Quick and the update check, tzdata for user_timezone,
# and wget (busybox) for the health check.
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 10001 quick2api \
 && adduser -S -D -H -u 10001 -G quick2api quick2api \
 && mkdir -p /data \
 && chown quick2api:quick2api /data
COPY --from=build /out/quick2api /usr/local/bin/quick2api

# The program reads config.yaml from its working directory; /data is the
# mounted volume, so config.yaml and data/ both live there.
WORKDIR /data
# A container's loopback is unreachable from the host, so listen on all
# interfaces (the port is published to the host loopback in compose.yaml).
# The data directory is the volume root, so the mounted ./data holds
# config.yaml, accounts/, logs/ and the state files directly.
# Self-update replaces the program file and would be lost with the container;
# upgrade by pulling a new image instead.
ENV QUICK2API_LISTEN=0.0.0.0:18082 \
    QUICK2API_DATA_DIR=/data \
    QUICK2API_SELF_UPDATE=false
EXPOSE 18082
VOLUME ["/data"]
USER quick2api

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:18082/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/quick2api"]
