#!/usr/bin/env python3
"""Composites the split-screen ending for docs/card-two-boards.gif.

  python3 scripts/demo/two-boards-ending.py \
    support.png support.json engineering.png engineering.json end.png

Each board still comes from scripts/demo/two-boards.mjs (the same card is ringed, and the JSON carries the
column and viewport boxes). The output is a 1000x562 card: a label per side, a "same card" chip, the card's
column from each board side by side, and the closing caption. Set FONT to a bold TTF; otherwise a few common
paths are tried and Pillow's default is the fallback.
"""
import json
import os
import sys

from PIL import Image, ImageDraw, ImageFont

W, H = 1000, 562
IMG_W, IMG_H = 480, 470
TOP = 44
LEFT_X, RIGHT_X = 8, W - 8 - IMG_W
ACCENT = (62, 99, 221)
INK = (31, 28, 24)
MUTED = (96, 90, 82)


def bold(size: int):
    for p in (os.environ.get('FONT'),
              '/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf',
              '/tmp/opencode/fonts/Roboto-Bold.ttf',
              '/var/tmp/weave-review-01a1dd62/fonts/Roboto-Bold.ttf'):
        if p and os.path.exists(p):
            return ImageFont.truetype(p, size)
    try:
        return ImageFont.load_default(size)
    except TypeError:
        return ImageFont.load_default()


def crop(path: str, meta: str) -> Image.Image:
    im = Image.open(path).convert('RGB')
    m = json.load(open(meta))
    col, tile = m['col'], m['tile']
    cx = col['x'] + col['width'] / 2
    x0 = int(min(max(cx - IMG_W / 2, 0), im.width - IMG_W))
    # keep the whole card in the crop, but never include the clipped filter row above the columns
    y0 = int(min(max(tile['y'] + tile['height'] + 16 - IMG_H, 110), im.height - IMG_H))
    return im.crop((x0, y0, x0 + IMG_W, y0 + IMG_H))


def main() -> None:
    if len(sys.argv) != 6:
        raise SystemExit(__doc__)
    sup = crop(sys.argv[1], sys.argv[2])
    eng = crop(sys.argv[3], sys.argv[4])
    bg = Image.open(sys.argv[1]).convert('RGB').getpixel((640, 700))

    out = Image.new('RGB', (W, H), bg)
    out.paste(sup, (LEFT_X, TOP))
    out.paste(eng, (RIGHT_X, TOP))
    d = ImageDraw.Draw(out)
    for x in (LEFT_X, RIGHT_X):
        d.rectangle((x - 1, TOP - 1, x + IMG_W, TOP + IMG_H), outline=(227, 222, 213))

    d.text((LEFT_X + 2, 12), 'Support Desk', font=bold(18), fill=INK)
    label = 'Platform Sprint'
    f = bold(18)
    d.text((RIGHT_X + IMG_W - 2 - d.textlength(label, font=f), 12), label, font=f, fill=INK)

    chip, cf = 'SAME CARD', bold(11)
    cw = d.textlength(chip, font=cf)
    x, y, pad, h = W / 2 - (cw + 20) / 2, 10, 10, 24
    d.rounded_rectangle((x, y, x + cw + 20, y + h), radius=12, fill=ACCENT)
    d.text((x + pad, y + 4), chip, font=cf, fill=(255, 255, 255))

    cap, capf = 'One card. Both teams. No copies.', bold(18)
    d.text(((W - d.textlength(cap, font=capf)) / 2, 524), cap, font=capf, fill=INK)

    out.save(sys.argv[5])
    print(sys.argv[5], out.size)


if __name__ == '__main__':
    main()
