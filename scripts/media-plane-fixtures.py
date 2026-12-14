#!/usr/bin/env python3
"""Build local, disposable comparison, derived-media and sparse MP4 fixtures."""
import argparse
import os
import shutil
import struct
import subprocess
from pathlib import Path


def ffmpeg(*args):
    subprocess.run(['ffmpeg', '-nostdin', '-v', 'error', '-xerror', '-n', *args], check=True)


def atoms(data):
    pos = 0
    while pos < len(data):
        length, kind = struct.unpack_from('>I4s', data, pos)
        if length < 8 or pos + length > len(data):
            raise ValueError('unexpected MP4 box')
        yield kind, data[pos + 8:pos + length]
        pos += length


def relocate(data, shift):
    # Expand stco to co64 recursively. moov is *after* mdat so its growth does
    # not change any payload addresses. Only used on our own short FFmpeg file.
    result = bytearray()
    for kind, payload in atoms(data):
        if kind in (b'trak', b'mdia', b'minf', b'stbl'):
            payload = relocate(payload, shift)
        elif kind == b'stco':
            kind = b'co64'
            payload = payload[:8] + b''.join(struct.pack('>Q', v + shift)
                                             for v, in struct.iter_unpack('>I', payload[8:]))
        result.extend(struct.pack('>I4s', len(payload) + 8, kind))
        result.extend(payload)
    return result


def sparse_mp4(source, target):
    shift = 32 << 30
    moved = False
    with target.open('xb') as stream:
        for kind, payload in atoms(source.read_bytes()):
            if kind == b'mdat':
                stream.write(struct.pack('>I4sQ', 1, b'free', shift))
                stream.seek(shift - 16, os.SEEK_CUR)
                moved = True
            elif kind == b'moov':
                if not moved:
                    raise ValueError('expected a tail moov')
                payload = relocate(payload, shift)
            stream.write(struct.pack('>I4s', len(payload) + 8, kind))
            stream.write(payload)
    ffmpeg('-i', target, '-f', 'null', '-')


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('root', type=Path, help='new directory on a sparse-capable local filesystem')
    parser.add_argument('--movies', type=int, default=512)
    parser.add_argument('--rich', type=int, default=128)
    parser.add_argument('--feature', action='store_true', help='also generate a two-hour index workload (~2.3 GB)')
    parser.add_argument('--font', type=Path, default=Path('/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf'))
    args = parser.parse_args()
    root = args.root
    root.mkdir()
    for subdir in ['common', 'rich', 'sparse']:
        (root / subdir).mkdir()
    movie = root / 'sample.mp4'
    ffmpeg('-f', 'lavfi', '-i', 'testsrc2=size=1920x1080:rate=24:duration=16',
           '-f', 'lavfi', '-i', 'sine=frequency=440:sample_rate=48000:duration=16',
           '-c:v', 'libx264', '-threads', '4', '-preset', 'veryfast', '-g', '48',
           '-b:v', '2400k', '-bf', '0', '-c:a', 'aac', '-ac', '2', movie)
    ffmpeg('-stream_loop', '9', '-i', movie, '-c', 'copy', '-t', '160', root / 'long.mp4')
    sparse_mp4(movie, root / 'sparse' / 'High Offset (2025).mp4')
    if args.feature:
        (root / 'feature').mkdir()
        feature = root / 'feature' / 'Long Timeline (2025).mp4'
        ffmpeg('-stream_loop', '-1', '-i', movie, '-c', 'copy', '-t', '7200', feature)
        ffmpeg('-ss', '7195', '-i', feature, '-f', 'null', '-')
    subs = root / 'demo.srt'
    subs.write_text('1\n00:00:00,500 --> 00:00:04,000\nSynthetic captions\n', encoding='utf-8')
    rich = root / 'sample.mkv'
    ffmpeg('-i', movie, '-i', subs, '-map', '0', '-map', '1', '-c', 'copy', '-c:s', 'ass',
           '-attach', args.font, '-metadata:s:t', 'mimetype=font/ttf', rich)
    for folder, count, src in [('common', args.movies, movie), ('rich', args.rich, rich)]:
        for i in range(count):
            shutil.copyfile(src, root / folder / f'Fixture {i:05d} (2025){src.suffix}')
    print('movies', args.movies, 'rich', args.rich, 'mp4_bytes', movie.stat().st_size)


if __name__ == '__main__':
    main()
