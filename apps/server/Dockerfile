# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM node:22-slim AS web-builder
WORKDIR /src/web

COPY web/package.json web/package-lock.json ./
RUN npm ci

COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm AS builder
WORKDIR /src

ARG TARGETOS
ARG TARGETARCH

COPY go.mod go.sum ./
RUN go mod download

COPY . .
COPY --from=web-builder /src/internal/web/dist ./internal/web/dist
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/heard ./cmd/heard

FROM debian:bookworm-slim

ARG SILERO_VAD_URL=https://huggingface.co/onnx-community/silero-vad/resolve/main/onnx/model.onnx
ARG SILERO_VAD_SHA256=a4a068cd6cf1ea8355b84327595838ca748ec29a25bc91fc82e6c299ccdc5808
ARG WESPEAKER_URL=https://huggingface.co/Wespeaker/wespeaker-cnceleb-resnet34-LM/resolve/main/cnceleb_resnet34_LM.onnx
ARG WESPEAKER_SHA256=e7584940aeac8d5512d875e58ce6c09ba4ddad65d8128e1dac0d93aadd087ebb

# License boundary: heard invokes system ffmpeg solely as an external OS subprocess
# (encoding exclusively with BSD-3-Clause libopus, zero libmp3lame usage) rather than
# statically linking FFmpeg. The Go binary stays permissively licensed, while this full
# container image includes Debian's distro ffmpeg package (GPL-2.0-or-later AND LGPL-2.1-or-later).
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ffmpeg \
        ca-certificates \
        tzdata \
        curl \
        python3 \
        python3-venv \
        python3-pip \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 -r heard \
    && useradd -u 10001 -r -g heard -M -s /usr/sbin/nologin heard \
    && mkdir -p /data /models \
    && chown -R 10001:10001 /data /models

# Built-in permissive-licensed lightweight CPU ONNX models (verified by SHA256):
#   /models/silero_vad.onnx          (~2.2 MB, MIT, onnx-community/silero-vad)
#   /models/cnceleb_resnet34_LM.onnx (~25 MB, Apache-2.0, Wespeaker/wespeaker-cnceleb-resnet34-LM)
RUN set -eux; \
    curl -fsSL "${SILERO_VAD_URL}" -o /models/silero_vad.onnx; \
    echo "${SILERO_VAD_SHA256}  /models/silero_vad.onnx" | sha256sum -c -; \
    curl -fsSL "${WESPEAKER_URL}" -o /models/cnceleb_resnet34_LM.onnx; \
    echo "${WESPEAKER_SHA256}  /models/cnceleb_resnet34_LM.onnx" | sha256sum -c -; \
    chmod 0644 /models/silero_vad.onnx /models/cnceleb_resnet34_LM.onnx; \
    chown -R 10001:10001 /models

COPY --from=builder /out/heard /usr/local/bin/heard
COPY tools/onnx-helper /opt/src/onnx-helper

RUN python3 -m venv /opt/heard-onnx-helper \
    && /opt/heard-onnx-helper/bin/pip install --no-cache-dir --upgrade pip \
    && /opt/heard-onnx-helper/bin/pip install --no-cache-dir /opt/src/onnx-helper \
    && ln -s /opt/heard-onnx-helper/bin/heard-onnx-helper /usr/local/bin/heard-onnx-helper \
    && rm -rf /opt/src/onnx-helper

# Leave HEARD_ONNX_THREADS unset here so config.yaml (onnx.threads) is not overridden;
# heard and heard-onnx-helper default to 1 thread and override ORT/BLAS env vars per invocation.
ENV HEARD_DEFAULT_LISTEN_ADDR=0.0.0.0:4327 \
    HEARD_DEFAULT_DATA_DIR=/data \
    TZ=UTC \
    GOMEMLIMIT=400MiB \
    OMP_NUM_THREADS=1 \
    OPENBLAS_NUM_THREADS=1 \
    MKL_NUM_THREADS=1 \
    NUMEXPR_NUM_THREADS=1 \
    VECLIB_MAXIMUM_THREADS=1 \
    ORT_INTRA_OP_NUM_THREADS=1 \
    ORT_INTER_OP_NUM_THREADS=1

EXPOSE 4327
VOLUME ["/data"]

USER 10001:10001

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -fsS http://127.0.0.1:4327/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/heard"]
CMD ["serve"]
