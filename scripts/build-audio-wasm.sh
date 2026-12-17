#!/usr/bin/env bash
set -euo pipefail

# Builds the trimmed LGPL FFmpeg WebAssembly audio decoder+FLAC encoder module
# (truehd, mlp, dca/DTS, ac3, eac3 -> 16/24-bit FLAC) into web/player/src/assets/wasm/.
#
# Usage:
#   ./scripts/build-audio-wasm.sh
#
# Requires Docker (uses emscripten/emsdk) and downloads FFmpeg 7.1.1 into a
# temporary build directory that is removed automatically on exit.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FFMPEG_VERSION="${GOBY_FFMPEG_WASM_VERSION:-7.1.1}"
EMSDK_IMAGE="${GOBY_EMSDK_IMAGE:-emscripten/emsdk:7.0.5}"
OUT_DIR="${ROOT_DIR}/web/player/src/assets/wasm"

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/goby-audio-wasm-XXXXXX")"
trap 'rm -rf "$WORK_DIR"' EXIT

cp "${ROOT_DIR}/web/player/wasm/goby_audio_wasm.c" "${WORK_DIR}/goby_audio_wasm.c"
mkdir -p "${OUT_DIR}"

cat > "${WORK_DIR}/compile.sh" <<EOF
#!/usr/bin/env bash
set -euo pipefail
curl -fsSL "https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz" -o ffmpeg.tar.xz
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
