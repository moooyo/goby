#!/usr/bin/env bash
# Local synthetic inputs only. Use an empty output directory, separate from
# compiler scratch. Import only media/ into the disposable movie library.
set -euo pipefail
root=${1:?usage: browser-release-fixtures.sh OUTPUT_DIRECTORY}
mkdir -p "$root"
mkdir "$root/media" "$root/audio"
for part in 1 2; do
  color=red; hz=440
  if [[ $part == 2 ]]; then color=lime; hz=880; fi
  ffmpeg -nostdin -loglevel error -n -f lavfi -i "color=c=$color:s=640x360:r=24:d=6" \
    -f lavfi -i "sine=frequency=$hz:sample_rate=48000:duration=6" \
    -c:v libx264 -preset veryfast -threads 2 -g 48 -bf 0 -c:a aac -ac 2 -movflags +faststart \
    "$root/media/Ordered Demo (2024) CD$part.mp4"
done
for codec in truehd dca; do
  format=$codec
  if [[ $codec == dca ]]; then format=dts; fi
  ffmpeg -nostdin -loglevel error -n -f lavfi \
    -i 'aevalsrc=0.25*sin(2*PI*440*t)|0.25*sin(2*PI*880*t):s=48000:d=4' \
    -c:a "$codec" -strict -2 -f "$format" "$root/audio/$format.bin"
  ffprobe -loglevel error -f "$format" -show_packets -show_entries packet=size,pos,duration_time \
    -of json "$root/audio/$format.bin" > "$root/audio/$format.json"
  ffmpeg -nostdin -loglevel error -n -i "$root/media/Ordered Demo (2024) CD1.mp4" \
    -f "$format" -i "$root/audio/$format.bin" -map 0:v -map 1:a -c copy -shortest -strict -2 \
    "$root/media/Audio $format (2024).mkv"
done
