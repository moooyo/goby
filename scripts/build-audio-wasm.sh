#!/usr/bin/env bash
set -euo pipefail

# Builds the trimmed LGPL FFmpeg WebAssembly audio decoder+FLAC encoder module
# (truehd, mlp, dca/DTS, ac3, eac3 -> 16/24-bit FLAC and planar Float32 PCM)
# into web/player/src/assets/wasm/.
#
# Usage:
#   GOBY_FFMPEG_WASM_SHA256=<verified-sha256> ./scripts/build-audio-wasm.sh
#   ./scripts/build-audio-wasm.sh --allow-unverified   # local ad-hoc build without SHA-256 verification
#
# Requires Docker (uses emscripten/emsdk) and downloads FFmpeg ${GOBY_FFMPEG_WASM_VERSION:-7.1.1}
# into a temporary build directory that is removed automatically on exit.

ALLOW_UNVERIFIED=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --allow-unverified)
      ALLOW_UNVERIFIED=1
      shift
      ;;
    -h|--help)
      sed -n '4,14p' "$0"
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FFMPEG_VERSION="${GOBY_FFMPEG_WASM_VERSION:-7.1.1}"
FFMPEG_SHA256="${GOBY_FFMPEG_WASM_SHA256:-}"
EMSDK_IMAGE="${GOBY_EMSDK_IMAGE:-emscripten/emsdk:7.0.5}"
OUT_DIR="${ROOT_DIR}/web/player/src/assets/wasm"

if [[ -n "$FFMPEG_SHA256" ]]; then
  if [[ ! "$FFMPEG_SHA256" =~ ^[0-9a-fA-F]{64}$ ]]; then
    echo "ERROR: GOBY_FFMPEG_WASM_SHA256 must be a 64-character hex SHA-256 digest" >&2
    exit 2
  fi
elif [[ "$ALLOW_UNVERIFIED" -ne 1 ]]; then
  cat >&2 <<EOF
ERROR: GOBY_FFMPEG_WASM_SHA256 is required to verify ffmpeg-${FFMPEG_VERSION}.tar.xz before extracting.
Obtain the official SHA-256 checksum from https://ffmpeg.org/download.html#releases (or verify
ffmpeg-${FFMPEG_VERSION}.tar.xz.asc with the FFmpeg release signing key), then re-run:
  GOBY_FFMPEG_WASM_SHA256=<64-hex-sha256> $0
To explicitly bypass checksum verification for a local ad-hoc build, pass --allow-unverified.
EOF
  exit 1
else
  echo "WARNING: proceeding without SHA-256 verification for ffmpeg-${FFMPEG_VERSION}.tar.xz (--allow-unverified)" >&2
fi

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/goby-audio-wasm-XXXXXX")"
trap 'rm -rf "$WORK_DIR"' EXIT

cp "${ROOT_DIR}/web/player/wasm/goby_audio_wasm.c" "${WORK_DIR}/goby_audio_wasm.c"
mkdir -p "${OUT_DIR}"

VERIFY_BLOCK=""
if [[ -n "$FFMPEG_SHA256" ]]; then
  VERIFY_BLOCK="printf '%s  ffmpeg.tar.xz\n' '${FFMPEG_SHA256}' | sha256sum -c -"
fi

cat > "${WORK_DIR}/compile.sh" <<EOF
#!/usr/bin/env bash
set -euo pipefail
curl -fsSL "https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz" -o ffmpeg.tar.xz
${VERIFY_BLOCK}
tar -xf ffmpeg.tar.xz
cd "ffmpeg-${FFMPEG_VERSION}"
emconfigure ./configure \
  --prefix=/work/ff \
  --target-os=none --arch=x86_32 --enable-cross-compile \
  --disable-x86asm --disable-inline-asm --disable-asm \
  --disable-stripping --disable-programs --disable-doc \
  --disable-debug --disable-avdevice --disable-avformat \
  --disable-swscale --disable-postproc --disable-avfilter \
  --disable-network --disable-pthreads --disable-w32threads --disable-os2threads \
  --disable-everything \
  --enable-avcodec --enable-avutil --enable-swresample \
  --enable-decoder=truehd,mlp,dca,ac3,eac3 \
  --enable-encoder=flac \
  --enable-small \
  --cc=emcc --cxx=em++ --ar=emar --ranlib=emranlib --nm=emnm \
  --extra-cflags="-O3 -flto -msimd128"
emmake make -j"\$(nproc)"
emmake make install
cd /work
emcc -O3 -flto -msimd128 goby_audio_wasm.c \
  -I/work/ff/include /work/ff/lib/libavcodec.a /work/ff/lib/libswresample.a /work/ff/lib/libavutil.a \
  -sMODULARIZE=1 -sEXPORT_ES6=1 -sALLOW_MEMORY_GROWTH=1 \
  -sFILESYSTEM=0 -sSUPPORT_ERRNO=0 -sMALLOC=emmalloc -sASSERTIONS=0 \
  -sENVIRONMENT=web,worker,node \
  -sEXPORTED_FUNCTIONS='["_goby_audio_create","_goby_audio_reset","_goby_audio_destroy","_goby_audio_init_ptr","_goby_audio_init_len","_goby_audio_media_ptr","_goby_audio_media_len","_goby_audio_build_flac_init","_goby_audio_transcode_gbra","_goby_audio_stream_begin","_goby_audio_feed_gbra_chunk","_goby_audio_stream_finish","_goby_audio_decode_gbra_pcm","_goby_audio_pcm_stream_reset","_goby_audio_feed_gbra_pcm_chunk","_goby_audio_pcm_stream_flush","_goby_audio_pcm_ptr","_goby_audio_pcm_channel_ptr","_goby_audio_pcm_frames","_goby_audio_pcm_channels","_goby_audio_pcm_sample_rate","_goby_audio_pcm_first_pts_ms","_malloc","_free"]' \
  -sEXPORTED_RUNTIME_METHODS='["HEAPU8","HEAPF32"]' \
  -o /work/goby_audio.mjs
EOF
chmod +x "${WORK_DIR}/compile.sh"

docker run --rm -v "${WORK_DIR}:/work" -w /work "${EMSDK_IMAGE}" /work/compile.sh

cp "${WORK_DIR}/goby_audio.mjs" "${OUT_DIR}/goby_audio.mjs"
cp "${WORK_DIR}/goby_audio.wasm" "${OUT_DIR}/goby_audio.wasm"
ls -lh "${OUT_DIR}/goby_audio.mjs" "${OUT_DIR}/goby_audio.wasm"
