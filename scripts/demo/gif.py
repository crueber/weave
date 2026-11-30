#!/usr/bin/env python3
"""Builds an optimized animated GIF from a Playwright recording's frames.

  # 1. record (scripts/demo/two-boards.mjs) and decode its WebM to PNG frames:
  #    ffmpeg -i $DEMO_DIR/two-boards/*.webm -vf scale=1120:-1 -vsync 0 $DEMO_DIR/frames/f%04d.png
  # 2. build:
  python3 scripts/demo/gif.py FRAMES_DIR OUT.gif [--width 1000] [--colors 160] [--step 2]

The source runs at 25 fps; --step 2 gives 12.5 fps. One palette is computed from a spread of frames
(flat UI colours stay exact and text keeps its antialiasing) and applied to every frame, which keeps
the file small. Requires Pillow.
"""
import argparse
import glob
import os

from PIL import Image


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument('frames')
    ap.add_argument('out')
    ap.add_argument('--width', type=int, default=1000)
    ap.add_argument('--colors', type=int, default=160)
    ap.add_argument('--step', type=int, default=2)
    ap.add_argument('--fps', type=float, default=25.0, help='frame rate of the source frames')
    ap.add_argument('--end', help='optional still (PNG) held as the last frame')
    ap.add_argument('--end-seconds', type=float, default=0.0)
    a = ap.parse_args()

    files = sorted(glob.glob(os.path.join(a.frames, '*.png')))
    if not files:
        raise SystemExit(f'no PNG frames in {a.frames}')

    def load(path):
        im = Image.open(path).convert('RGB')
        if im.width != a.width:
            im = im.resize((a.width, round(im.height * a.width / im.width)), Image.LANCZOS)
        return im

    sample = [load(f) for f in files[:: max(1, len(files) // 10)]][:10]
    sheet = Image.new('RGB', (sum(im.width for im in sample), max(im.height for im in sample)))
    x = 0
    for im in sample:
        sheet.paste(im, (x, 0))
        x += im.width
    pal = sheet.quantize(colors=a.colors, method=Image.MEDIANCUT)
    palette = pal.getpalette()

    frames = []
    for path in files[:: a.step]:
        im = load(path).quantize(palette=pal, dither=Image.FLOYDSTEINBERG)
        im.putpalette(palette)
        frames.append(im)

    delay = round(1000 * a.step / a.fps)
    durations = [delay] * len(frames)
    total = len(frames) * a.step / a.fps
    if a.end:
        end = Image.open(a.end).convert('RGB')
        if end.size != frames[0].size:
            end = end.resize(frames[0].size, Image.LANCZOS)
        end = end.quantize(palette=pal, dither=Image.FLOYDSTEINBERG)
        end.putpalette(palette)
        frames.append(end)
        hold = max(1, round(a.end_seconds * 1000)) if a.end_seconds else 3000
        durations.append(hold)
        total += hold / 1000

    frames[0].save(a.out, save_all=True, append_images=frames[1:], duration=durations,
                   loop=0, optimize=True, disposal=1)
    print(f'{a.out}: {len(frames)} frames, {os.path.getsize(a.out) / 1e6:.1f} MB, {total:.1f}s')


if __name__ == '__main__':
    main()
