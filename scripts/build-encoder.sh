#!/bin/sh
#
# scripts/build-encoder.sh — build the minimal H.264 encoder used by
# record.compression: a stripped-down ffmpeg (H.264/MP4 in, H.264/MP4 out)
# with x264 for the CPU and VAAPI for Intel GPUs (Quick Sync). amd64 only.
#
# Usage: scripts/build-encoder.sh <output-dir>
#
# Writes to <output-dir>, which the Dockerfile copies to /:
#   usr/lib/taponvr/ffmpeg     the encoder
#   usr/lib/taponvr/lib/       the shared libraries it needs (own copy of the
#                              C library: the runtime image has none)
#   usr/lib/taponvr/licenses/  licence texts and exact source URLs
#   usr/lib/x86_64-linux-gnu/dri/iHD_drv_video.so   the Intel media driver
#
# Debian/Ubuntu packages needed: build-essential ca-certificates curl nasm
#   pkg-config xz-utils libva-dev libdrm-dev intel-media-va-driver
#
# The result is GPL (it links x264). Sources are pinned and checked below; the
# licence texts and the exact source URLs are written next to the binary.
#
set -eu

FFMPEG_VERSION=9.0.3
FFMPEG_SHA256=ca9648b3add91f598ae8fecdddc18d8e58adc210efff22fd14a3ed39664aa7da
FFMPEG_URL="https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz"
# x264 has no releases: pin a commit of its "stable" branch.
X264_COMMIT=b35605ace3ddf7c1a5d67a2eb553f034aef41d55
X264_SHA256=cd71a7515b0e9a012e1ac9b1f8415bebcaf6fc97d4db32286642ac4c0fbe24f9
X264_URL="https://code.videolan.org/videolan/x264/-/archive/${X264_COMMIT}/x264-${X264_COMMIT}.tar.gz"

[ $# -eq 1 ] || { echo "usage: $0 <output-dir>" >&2; exit 2; }
[ "$(uname -m)" = x86_64 ] || { echo "only x86_64 is supported" >&2; exit 2; }
mkdir -p "$1"
OUT=$(cd "$1" && pwd)

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cd "$WORK"

fetch() { # url sha256 file
  curl -fsSL --retry 3 --retry-all-errors -o "$3" "$1"
  echo "$2  $3" | sha256sum -c -
}
fetch "$X264_URL" "$X264_SHA256" x264.tar.gz
fetch "$FFMPEG_URL" "$FFMPEG_SHA256" ffmpeg.tar.xz
mkdir x264 ffmpeg prefix
tar xzf x264.tar.gz -C x264 --strip-components=1
tar xJf ffmpeg.tar.xz -C ffmpeg --strip-components=1

JOBS=$(nproc 2>/dev/null || echo 2)

# 8-bit 4:2:0 only: all the cameras send, and it halves the library.
(
  cd x264
  ./configure --prefix="$WORK/prefix" --enable-static --enable-pic --disable-cli \
    --disable-opencl --disable-interlaced --bit-depth=8 --chroma-format=420
  make -j"$JOBS"
  make install-lib-static
)

# The runtime image has no C library: use the loader and libraries shipped next
# to the encoder. DT_RPATH (not RUNPATH) also covers the driver libva loads.
APP=/usr/lib/taponvr
(
  cd ffmpeg
  PKG_CONFIG_PATH="$WORK/prefix/lib/pkgconfig" ./configure \
    --disable-everything --disable-autodetect --disable-doc --disable-debug \
    --disable-network --enable-small --enable-gpl --enable-libx264 \
    --enable-vaapi --enable-libdrm \
    --extra-ldexeflags="-Wl,--disable-new-dtags -Wl,-rpath,$APP/lib" \
    --disable-ffprobe --disable-ffplay \
    --enable-protocol=file --enable-demuxer=mov --enable-muxer=mp4 \
    --enable-decoder=h264 --enable-parser=h264 --enable-hwaccel=h264_vaapi \
    --enable-encoder=libx264,h264_vaapi \
    --enable-bsf=extract_extradata,h264_mp4toannexb \
    --enable-filter=scale,format,null,buffer,buffersink,scale_vaapi \
  || { tail -n 30 ffbuild/config.log >&2; exit 1; }
  for want in CONFIG_LIBX264_ENCODER CONFIG_H264_VAAPI_ENCODER CONFIG_H264_VAAPI_HWACCEL CONFIG_SCALE_VAAPI_FILTER; do
    grep -q "^#define $want 1" config_components.h || { echo "missing $want" >&2; exit 1; }
  done
  make -j"$JOBS" ffmpeg
)

DEST="$OUT$APP"
DRI=/usr/lib/x86_64-linux-gnu/dri
mkdir -p "$DEST/lib" "$DEST/licenses" "$OUT$DRI"
install -m 0755 ffmpeg/ffmpeg "$DEST/ffmpeg"
strip "$DEST/ffmpeg"
install -m 0644 "$DRI/iHD_drv_video.so" "$OUT$DRI/"

# Every library needed by the encoder or the driver, resolved by the loader.
ldd "$DEST/ffmpeg" "$DRI/iHD_drv_video.so" | awk '$2 == "=>" && $3 ~ /^\// {print $3}' | sort -u |
while read -r lib; do
  install -m 0755 "$(readlink -f "$lib")" "$DEST/lib/$(basename "$lib")"
  pkg=$(dpkg -S "$(readlink -f "$lib")" 2>/dev/null | cut -d: -f1 | head -n1)
  [ -z "$pkg" ] || cp "/usr/share/doc/$pkg/copyright" "$DEST/licenses/$pkg"
done
cp /usr/share/doc/intel-media-va-driver/copyright "$DEST/licenses/intel-media-va-driver"
install -m 0755 "$(readlink -f /lib64/ld-linux-x86-64.so.2)" "$DEST/lib/ld-linux-x86-64.so.2"
mkdir -p "$OUT/usr/lib64"
ln -sf "$APP/lib/ld-linux-x86-64.so.2" "$OUT/usr/lib64/ld-linux-x86-64.so.2"

cp ffmpeg/COPYING.GPLv2 "$DEST/licenses/ffmpeg-COPYING.GPLv2"
cp x264/COPYING "$DEST/licenses/x264-COPYING"
cat > "$DEST/licenses/SOURCES" <<TXT
$APP/ffmpeg is a minimal build of ffmpeg linked with x264, both under the
GNU GPL version 2 or later. It was built, unmodified, from:

  $FFMPEG_URL
  sha256 $FFMPEG_SHA256

  $X264_URL
  sha256 $X264_SHA256

with scripts/build-encoder.sh from the TapoNVR repository. The libraries in
$APP/lib and the Intel media driver are unmodified Debian packages; their
sources are on https://snapshot.debian.org/ under these versions:

$(dpkg-query -W -f='  ${source:Package} ${source:Version}\n' libc6 libgcc-s1 libstdc++6 libva2 libdrm2 libigdgmm12 intel-media-va-driver | sort -u)
TXT
du -sh "$OUT"
