# syntax=docker/dockerfile:1
# Lightweight Linux Dockerfile for heard-local-infer (Rust + official prebuilt CrispASR v0.8.61, zero Python)
#
# Build (CPU default, works on linux/amd64 and linux/arm64):
#   docker build -t heard-local-infer:latest apps/local-infer
#
# Build (NVIDIA CUDA on linux/amd64):
#   docker build --build-arg CRISPASR_LANE=cuda -t heard-local-infer:cuda apps/local-infer

FROM rust:1.92-bookworm AS builder

ARG TARGETARCH
ARG CRISPASR_VERSION=0.8.61
ARG ONNXRUNTIME_VERSION=1.22.0
# CRISPASR_LANE: "cpu" (default, amd64 & arm64) or "cuda" (amd64 only)
ARG CRISPASR_LANE=cpu

WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY src ./src

RUN cargo build --release --locked

RUN set -eux; \
    case "${TARGETARCH:-amd64}" in \
      amd64) CASR_ARCH="x86_64"; ORT_ARCH="x64" ;; \
      arm64) CASR_ARCH="arm64"; ORT_ARCH="aarch64" ;; \
      *) echo "Unsupported TARGETARCH=${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    if [ "${CRISPASR_LANE}" = "cuda" ] && [ "${CASR_ARCH}" != "x86_64" ]; then \
      echo "CUDA prebuilt CrispASR bundle is only published for linux-x86_64" >&2; exit 1; \
    fi; \
    if [ "${CRISPASR_LANE}" = "cuda" ]; then \
      TARBALL="crispasr-linux-x86_64-cuda.tar.gz"; \
    else \
      TARBALL="crispasr-linux-${CASR_ARCH}.tar.gz"; \
    fi; \
    URL="https://github.com/CrispStrobe/CrispASR/releases/download/v${CRISPASR_VERSION}/${TARBALL}"; \
    mkdir -p /out/crispasr /out/native /tmp/ort; \
    curl -fsSL "${URL}" | tar -xz -C /out/crispasr; \
    if [ ! -f /out/crispasr/crispasr ]; then \
      SUBDIR="$(find /out/crispasr -maxdepth 2 -name crispasr -type f -exec dirname {} \; | head -n 1)"; \
      cp -a "${SUBDIR}/." /out/crispasr/; \
    fi; \
    chmod +x /out/crispasr/crispasr; \
    test -x /out/crispasr/crispasr; \
    ORT_TARBALL="onnxruntime-linux-${ORT_ARCH}-${ONNXRUNTIME_VERSION}.tgz"; \
    ORT_URL="https://github.com/microsoft/onnxruntime/releases/download/v${ONNXRUNTIME_VERSION}/${ORT_TARBALL}"; \
    curl -fsSL "${ORT_URL}" | tar -xz -C /tmp/ort; \
    cp -a /tmp/ort/onnxruntime-*/lib/libonnxruntime.so* /out/native/; \
    rm -rf /tmp/ort; \
    test -f /out/native/libonnxruntime.so

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      ffmpeg \
      libgomp1 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --home-dir /var/lib/heard-local-infer --uid 10001 --shell /usr/sbin/nologin localinfer \
    && mkdir -p /var/lib/heard-local-infer/models /var/lib/heard-local-infer/tmp /usr/local/lib/heard-local-infer /opt/crispasr \
    && chown -R localinfer:localinfer /var/lib/heard-local-infer

COPY --from=builder /src/target/release/heard-local-infer /usr/local/bin/heard-local-infer
COPY --from=builder /out/crispasr/ /opt/crispasr/
COPY --from=builder /out/native/ /usr/local/lib/heard-local-infer/
COPY config.example.yaml /etc/heard-local-infer/config.example.yaml

USER localinfer
WORKDIR /var/lib/heard-local-infer

ENV LOCAL_INFER_LISTEN_ADDR=0.0.0.0:8090 \
    LOCAL_INFER_CACHE_DIR=/var/lib/heard-local-infer/models \
    LOCAL_INFER_TEMP_DIR=/var/lib/heard-local-infer/tmp \
    LOCAL_INFER_NATIVE_LIB_DIR=/usr/local/lib/heard-local-infer \
    LOCAL_INFER_CRISPASR_BIN=/opt/crispasr/crispasr

EXPOSE 8090

HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 \
  CMD curl -fsS http://127.0.0.1:8090/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/heard-local-infer"]
