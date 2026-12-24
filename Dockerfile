# syntax=docker/dockerfile:1.29
# Two images come out of this file:
#   standard (default)          no encoder, every architecture
#   --target gpu, amd64 only    standard + clip encoder and Intel GPU driver
#
# Builder runs on the build host's native arch and cross-compiles (pure Go, no
# CGO): multi-arch images need no QEMU emulation for the slow compile step.
FROM --platform=$BUILDPLATFORM golang:1-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ENV GOTOOLCHAIN=auto
WORKDIR /src

# Cache dependencies (BuildKit cache survives rebuilds)
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Copy only Go sources — webui/config/data changes must not bust the build cache
COPY src/ ./src/

# Reported by --version, the startup log and the Status tab.
ARG VERSION=dev

# Build static binary (modernc/sqlite is pure Go, no CGO needed)
# Sources are in ./src (package main)
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH:-amd64}" GOARM="${TARGETVARIANT#v}" \
    go build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=${VERSION}" -o /out/taponvr ./src \
    && chmod +x /out/taponvr \
    && mkdir -p /out/blank-data && chmod 770 /out/blank-data

# ---------- go2rtc fetch stage (isolated so curl doesn't bloat final image) ----------
# Download only (no target-arch code runs here), so it also uses the native
# build platform; the target architecture is selected via TARGETARCH below.
FROM --platform=$BUILDPLATFORM alpine:3.25 AS go2rtc-fetch
# Pinned by default for reproducible builds; override with
# --build-arg GO2RTC_VERSION=vX.Y.Z to bump. "latest" is still accepted but
# non-reproducible and skips verification unless GO2RTC_SHA256 is set.
# NOTE: every go2rtc release before v1.9 was deleted upstream, so its download
# URLs now 404 — the pin must stay on an existing release tag.
ARG GO2RTC_VERSION=v1.11.0
# Per-architecture integrity pins for GO2RTC_VERSION. A single GO2RTC_SHA256
# cannot work multi-arch: each CPU downloads a different artifact. Pass
# GO2RTC_SHA256 to override the default pin when bumping GO2RTC_VERSION
# (all other arches still use the table below, so build per-arch or bump all).
ARG GO2RTC_SHA256=
# Escape hatch for local/dev builds only: --build-arg ALLOW_UNPINNED=1 skips
# verification. Never set this in CI/release builds: an unpinned download is a
# supply-chain risk (a compromised upstream release would be baked into the
# image unverified).
ARG ALLOW_UNPINNED=
# Multi-arch: the old hardcoded go2rtc_linux_amd64 made arm64/armv7 images
# (Raspberry Pi) silently non-functional.
# NOTE: upstream has no armv7 asset — 32-bit hard-float ARM ships as
# go2rtc_linux_arm (only armv6 has a dedicated artifact).
ARG TARGETARCH
ARG TARGETVARIANT
RUN apk add --no-cache curl file \
    && arch="${TARGETARCH}${TARGETVARIANT}" \
    && case "$arch" in \
         amd64) art=go2rtc_linux_amd64; expect=1929e3f41bbb9dae76e0180a25271f019c66e291aef316e225fd044fbb51686c ;; \
         arm64) art=go2rtc_linux_arm64; expect=876cb62cd9140e8bb21db02b4539d44aed5b565bc24996cb94f8b9e87ea035f0 ;; \
         armv7) art=go2rtc_linux_arm;   expect=f201654cb8ef20fbad5b7ab9b2c92255e985a91d1b9fc43ce49cd00cbfc180cc ;; \
         armv6) art=go2rtc_linux_armv6; expect=e13bdc5f477b3c11f1d3168094ce6a6005f17438934e8d74dbf3c90d4eebdb9f ;; \
         *) echo "unsupported architecture: $arch" >&2; exit 1 ;; \
       esac \
    && [ -z "$GO2RTC_SHA256" ] || expect="$GO2RTC_SHA256" \
    && curl -fsSL "https://github.com/AlexxIT/go2rtc/releases/download/${GO2RTC_VERSION}/${art}" -o /out-go2rtc \
    && if [ "$ALLOW_UNPINNED" = "1" ]; then \
         echo "WARNING: building with unpinned go2rtc ${GO2RTC_VERSION} (ALLOW_UNPINNED=1, dev only)" >&2; \
       else \
         [ -n "$expect" ] || { echo "error: no sha256 pin for $arch at GO2RTC_VERSION=${GO2RTC_VERSION}: pass --build-arg GO2RTC_SHA256=<sha256> or ALLOW_UNPINNED=1 (dev only)" >&2; exit 1; }; \
         echo "${expect}  /out-go2rtc" | sha256sum -c -; \
       fi \
    && chmod +x /out-go2rtc \
    && file /out-go2rtc | grep -q "ELF"

# ---------- clip encoder (record.compression), gpu image only ----------
# Minimal ffmpeg (x264 + Intel VAAPI) built from pinned sources, plus the Intel
# media driver. BuildKit skips this stage when building the standard image.
FROM --platform=linux/amd64 debian:trixie-slim AS encoder
ARG TARGETARCH
RUN [ "${TARGETARCH:-amd64}" = amd64 ] || { echo "the gpu image is amd64 only" >&2; exit 1; }
RUN apt-get update \
    && apt-get install -y --no-install-recommends build-essential ca-certificates curl nasm pkg-config xz-utils libva-dev libdrm-dev intel-media-va-driver \
    && rm -rf /var/lib/apt/lists/*
COPY scripts/build-encoder.sh /build-encoder.sh
RUN /build-encoder.sh /out

# ---------- runtime ----------
# distroless/static:nonroot ships ca-certificates + tzdata + a nonroot user
# (65532:65532) with no shell or package manager. Both binaries are static,
# so nothing else is needed at runtime (the gpu image's encoder brings its own
# libraries).
# no ffmpeg on the live path: snapshots via ONVIF HTTP (primary) + pure-Go gortsplib+hi264 (IDR-only fallback), recording is Go-native (gortsplib+mpegts/pmp4)
FROM gcr.io/distroless/static:nonroot AS base

# go2rtc binary from fetch stage (matches stream.go2rtc_path default /usr/bin/go2rtc)
COPY --from=go2rtc-fetch /out-go2rtc /usr/bin/go2rtc

# App binary
COPY --from=builder /out/taponvr /usr/local/bin/taponvr

# WebUI prebuilt assets (served by the binary via server.webui_dir)
COPY webui/dist /app/webui/dist

# Example config as reference inside image; also installed as the default
# /app/config.yaml so a fresh `docker run` (no bind-mount) starts instead of
# crash-looping. A bind-mounted /app/config.yaml still overrides this.
COPY config.example.yaml /app/config.example.yaml
COPY config.example.yaml /app/config.yaml

WORKDIR /app

# Data volume (detections, db.sqlite) — mount host ./data or a named volume.
# Mode 0777 on purpose: compose runs the container as the invoking host user
# (`user: ${UID:-1000}`) while the image's default UID is 65532, and a named
# volume inherits this directory's ownership/mode at creation time. A tighter
# 0770 would lock out every UID other than the image default (SQLITE_CANTOPEN:
# "unable to open database file" on first start), and distroless has no shell
# to chown at runtime. It is a dedicated volume dir; files inside stay 0600
# (db) / 0750 (media dirs) as the app creates them. For a ./data bind-mount,
# chown the host dir to the UID you run as.
COPY --from=builder --chmod=0777 /out/blank-data /app/data

VOLUME ["/app/data"]

# Default runtime user for plain `docker run` (no shell/chown possible on
# distroless). docker compose overrides this with the invoking host user.
USER 65532:65532

# Only the externally-reachable listeners. The go2rtc API (stream.port) and RTSP
# relay (stream.rtsp_port) bind 127.0.0.1 in the generated go2rtc config, so they
# are deliberately not exposed.
EXPOSE 8971 8555/tcp 8555/udp

# Healthcheck: API requires BasicAuth, so 401 also means the server is up.
# Uses the binary itself (no shell/wget/curl on distroless).
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["/usr/local/bin/taponvr", "--healthcheck", "--config", "/app/config.yaml"]

ENTRYPOINT ["/usr/local/bin/taponvr", "--config", "/app/config.yaml"]

# ---------- gpu image: --target gpu ----------
FROM base AS gpu
COPY --from=encoder /out/ /

# ---------- standard image (last stage = default target) ----------
FROM base AS standard
