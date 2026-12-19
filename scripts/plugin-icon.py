#!/usr/bin/env python3
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

"""Write the plugin's listing icon from the app icon (make plugin-icon).

Anthropic's plugin directory screens the printable bytes of an image for
shell patterns. A compressed PNG is arbitrary bytes, so a 200 KiB icon
carries thousands of short readable runs, and the directory warned of a
download-and-run command in one. This writes the same picture so that its
bytes cannot spell anything:

- pixels are palette indices, and the palette uses only index values
  outside printable ASCII and whitespace (158 colours);
- the image data is stored, not compressed, so the file holds those index
  bytes as they are;
- the palette is ordered so that the remaining bytes (palette colours and
  checksums) leave no readable run of four characters besides the chunk
  names, which scripts/plugin-listing_test.sh then asserts.

Standard library only. Usage: plugin-icon.py SOURCE.png DEST.png
"""

import re
import struct
import sys
import zlib

INDEXES = [i for i in range(256) if not (32 <= i <= 126 or i in (9, 10, 13))]
BLOCK = 0xFF00  # stored-block length whose four header bytes are unprintable
CHUNK_NAMES = {b"IHDR", b"PLTE", b"IDAT", b"IEND"}


def read_rgb(path):
    """Decode an 8-bit RGB or RGBA non-interlaced PNG to rows of RGB bytes."""
    data = open(path, "rb").read()
    if data[:8] != b"\x89PNG\r\n\x1a\n":
        sys.exit(f"{path}: not a PNG")
    pos, idat, header = 8, b"", None
    while pos < len(data):
        (length,) = struct.unpack(">I", data[pos : pos + 4])
        kind = data[pos + 4 : pos + 8]
        body = data[pos + 8 : pos + 8 + length]
        if kind == b"IHDR":
            header = struct.unpack(">IIBBBBB", body)
        elif kind == b"IDAT":
            idat += body
        pos += 12 + length
    width, height, depth, colour, _, _, interlace = header
    if depth != 8 or colour not in (2, 6) or interlace:
        sys.exit(f"{path}: need 8-bit RGB or RGBA, not interlaced")
    bpp = 3 if colour == 2 else 4
    raw = zlib.decompress(idat)
    stride = width * bpp
    rows, prev = [], bytearray(stride)
    for y in range(height):
        start = y * (stride + 1)
        kind = raw[start]
        line = bytearray(raw[start + 1 : start + 1 + stride])
        for x in range(stride):
            a = line[x - bpp] if x >= bpp else 0
            b = prev[x]
            c = prev[x - bpp] if x >= bpp else 0
            if kind == 1:
                line[x] = (line[x] + a) & 255
            elif kind == 2:
                line[x] = (line[x] + b) & 255
            elif kind == 3:
                line[x] = (line[x] + ((a + b) >> 1)) & 255
            elif kind == 4:
                p = a + b - c
                pa, pb, pc = abs(p - a), abs(p - b), abs(p - c)
                pred = a if pa <= pb and pa <= pc else (b if pb <= pc else c)
                line[x] = (line[x] + pred) & 255
        prev = line
        if bpp == 4:
            line = bytearray(v for i, v in enumerate(line) if i % 4 != 3)
        rows.append(bytes(line))
    return width, height, rows


def median_cut(counts, size):
    """Split the colours into `size` boxes; return each box's mean colour."""
    boxes = [list(counts.items())]
    while len(boxes) < size:
        best, best_span, best_axis = None, 0, 0
        for i, box in enumerate(boxes):
            if len(box) < 2:
                continue
            for axis in range(3):
                values = [colour[axis] for colour, _ in box]
                span = (max(values) - min(values)) * sum(n for _, n in box) ** 0.5
                if span > best_span:
                    best, best_span, best_axis = i, span, axis
        if best is None:
            break
        box = sorted(boxes.pop(best), key=lambda item: item[0][best_axis])
        half, seen, cut = sum(n for _, n in box) / 2, 0, 1
        for cut, (_, n) in enumerate(box, 1):
            seen += n
            if seen >= half:
                break
        cut = min(max(cut, 1), len(box) - 1)
        boxes += [box[:cut], box[cut:]]
    palette = []
    for box in boxes:
        total = sum(n for _, n in box)
        palette.append(tuple(round(sum(c[a] * n for c, n in box) / total) for a in range(3)))
    return palette


def chunk(kind, body):
    return struct.pack(">I", len(body)) + kind + body + struct.pack(">I", zlib.crc32(kind + body))


def stored(raw):
    """A zlib stream of stored blocks: the bytes of `raw`, uncompressed."""
    out = bytearray(b"\x08\x1d")  # deflate, 256-byte window, no preset
    for start in range(0, len(raw), BLOCK):
        part = raw[start : start + BLOCK]
        last = start + BLOCK >= len(raw)
        out += struct.pack("<BHH", 1 if last else 0, len(part), len(part) ^ 0xFFFF) + part
    return bytes(out + struct.pack(">I", zlib.adler32(raw)))


def nearest_rows(rows, palette):
    """Each row as bytes of palette positions (0..len(palette)-1)."""
    nearest, out = {}, []
    for row in rows:
        line = bytearray()
        for x in range(0, len(row), 3):
            colour = row[x : x + 3]
            position = nearest.get(colour)
            if position is None:
                r, g, b = colour
                position = nearest[colour] = min(
                    range(len(palette)),
                    key=lambda i: (palette[i][0] - r) ** 2 + (palette[i][1] - g) ** 2 + (palette[i][2] - b) ** 2,
                )
            line.append(position)
        out.append(bytes(line))
    return out


def printable(value):
    return 32 <= value <= 126


def arrange(palette, start):
    """Give each colour an index value so that the palette's own bytes hold
    no run of four printable characters. Returns {position: index value}."""
    left = list(range(len(palette)))
    left = left[start:] + left[:start]
    order, run, previous = {}, 0, -1
    for index in INDEXES:
        if index != previous + 1:
            run = 0  # an unused slot (three zero bytes) lies between
        previous = index
        if not left:
            break
        for position in left:
            trail = run
            for value in palette[position]:
                trail = trail + 1 if printable(value) else 0
                if trail >= 4:
                    break
            else:
                break
        else:
            return None
        left.remove(position)
        order[position] = index
        run = trail
    return order


def encode(width, height, positions, palette, order):
    table = bytearray(256 * 3)
    for position, index in order.items():
        table[index * 3 : index * 3 + 3] = bytes(palette[position])
    remap = bytes(order.get(i, 0) for i in range(256))
    raw = b"".join(b"\x00" + line.translate(remap) for line in positions)
    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 3, 0, 0, 0))
        + chunk(b"PLTE", bytes(table))
        + chunk(b"IDAT", stored(raw))
        + chunk(b"IEND", b"")
    )


def readable_runs(data):
    """What scripts/plugin-listing_test.sh refuses: a run of four printable
    bytes besides the chunk names, or a fetch or shell word in all the
    printable bytes joined up."""
    runs = set(re.findall(rb"[\x20-\x7e]{4,}", data)) - CHUNK_NAMES
    joined = re.sub(rb"[^\x20-\x7e]", b"", data)
    words = rb"curl|wget|fetch|irm|iwr|iex|http|ftp|bash|zsh|\|\s*sh"
    return runs | set(re.findall(words, joined, re.I))


def main():
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    width, height, rows = read_rgb(sys.argv[1])
    counts = {}
    for row in rows:
        for x in range(0, len(row), 3):
            colour = (row[x], row[x + 1], row[x + 2])
            counts[colour] = counts.get(colour, 0) + 1
    palette = median_cut(counts, len(INDEXES))
    positions = nearest_rows(rows, palette)
    # Try palette orders until nothing readable is left, checksums included.
    for start in range(len(palette)):
        order = arrange(palette, start)
        if order is None:
            continue
        data = encode(width, height, positions, palette, order)
        if not readable_runs(data):
            open(sys.argv[2], "wb").write(data)
            print(f"plugin-icon: {sys.argv[2]}: {width}x{height}, {len(palette)} colours, {len(data)} bytes")
            return
    sys.exit("plugin-icon: no palette order leaves the file free of readable runs")


if __name__ == "__main__":
    main()
