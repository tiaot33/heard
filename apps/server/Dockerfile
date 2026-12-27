# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.3-alpine AS builder
WORKDIR /src

ARG TARGETOS
ARG TARGETARCH

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/heard ./cmd/heard

FROM alpine:3.21

# License boundary: heard invokes system ffmpeg solely as an external OS subprocess
# (encoding exclusively with BSD-3-Clause libopus, zero libmp3lame usage) rather than
# statically linking FFmpeg. The Go binary stays permissively licensed, while this full
# container image includes Alpine's distro ffmpeg package (GPL-2.0-or-later AND LGPL-2.1-or-later).
RUN apk add --no-cache ffmpeg ca-certificates tzdata \
    && addgroup -g 10001 -S heard \
    && adduser -u 10001 -S -G heard -H -s /sbin/nologin heard \
    && mkdir -p /data \
    && chown -R 10001:10001 /data

COPY --from=builder /out/heard /usr/local/bin/heard

ENV HEARD_DEFAULT_LISTEN_ADDR=0.0.0.0:4327 \
    HEARD_DEFAULT_DATA_DIR=/data \
    TZ=UTC \
    GOMEMLIMIT=400MiB

EXPOSE 4327
VOLUME ["/data"]

USER 10001:10001

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -Y off -qO- http://127.0.0.1:4327/healthz >/dev/null 2>&1 || exit 1

ENTRYPOINT ["/usr/local/bin/heard"]
CMD ["serve"]
