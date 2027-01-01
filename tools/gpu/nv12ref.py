#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
#
# nv12ref.py — the NV12 the cores make from a developed picture (camera FullNV12, the ThinkSmart View's
# H.264 stream), to check techo5-gpu's OP_DEVELOP_NV12 against it byte for byte.
#
#   nv12ref.py gen RAW TABLES W H BPL [SEED]
#       a random packed RAW10 frame (BPL bytes a row) and tone tables (3 x 2048; one for each channel, that show a sample's lowest bit) to feed
#       `techo5-gpu --develop-nv12`.
#   nv12ref.py check RGBA W H X0 Y0 CW CH OW OH NV12
#       RGBA: the developed picture `techo5-gpu --develop-nv12 ... OUT.nv12 OUT.rgba` wrote; NV12: its
#       OUT.nv12 (packed: OW x OH Y, then OW x OH/2 CbCr). Computes the cores' NV12 from RGBA and
#       reports the bytes that differ. Exit 0 when none do.
#
# The conversion is FullNV12's: output (ox, oy) from source (x0 + ox*cw//ow, y0 + oy*ch//oh); BT.601
# limited range, Y = ((66r + 129g + 25b + 128) >> 8) + 16; a chroma pair from the even output row, the
# two pixels' r, g, b averaged (// 2), Cb = ((-38r - 74g + 112b + 128) >> 8) + 128, Cr = ((112r - 94g -
# 18b + 128) >> 8) + 128 (>> of a negative number is floor, as Go's is).
import random
import sys


def gen(raw, tables, w, h, bpl, seed=1):
    rnd = random.Random(seed)
    with open(raw, "wb") as f:
        f.write(bytes(rnd.getrandbits(8) for _ in range(bpl * h)))
    with open(tables, "wb") as f:
        f.write(bytes((v >> 1) * k + c & 255 for k, c in ((1, 0), (3, 17), (5, 90)) for v in range(2048)))


def nv12_of(rgba, w, h, x0, y0, cw, ch, ow, oh):
    xs = [x0 + ox * cw // ow for ox in range(ow)]
    y_plane = bytearray(ow * oh)
    uv_plane = bytearray(ow * (oh // 2))
    for oy in range(oh):
        sy = y0 + oy * ch // oh
        row = rgba[sy * w * 4:(sy + 1) * w * 4]
        for ox, sx in enumerate(xs):
            r, g, b = row[sx * 4], row[sx * 4 + 1], row[sx * 4 + 2]
            y_plane[oy * ow + ox] = ((66 * r + 129 * g + 25 * b + 128) >> 8) + 16
        if oy % 2 == 0:
            for ox in range(0, ow, 2):
                j0, j1 = xs[ox] * 4, xs[ox + 1] * 4
                r = (row[j0] + row[j1]) // 2
                g = (row[j0 + 1] + row[j1 + 1]) // 2
                b = (row[j0 + 2] + row[j1 + 2]) // 2
                uv_plane[(oy // 2) * ow + ox] = ((-38 * r - 74 * g + 112 * b + 128) >> 8) + 128
                uv_plane[(oy // 2) * ow + ox + 1] = ((112 * r - 94 * g - 18 * b + 128) >> 8) + 128
    return bytes(y_plane) + bytes(uv_plane)


def check(rgba_path, w, h, x0, y0, cw, ch, ow, oh, nv12_path):
    rgba = open(rgba_path, "rb").read()
    got = open(nv12_path, "rb").read()
    if len(rgba) != w * h * 4 or len(got) != ow * oh * 3 // 2:
        print(f"sizes: rgba {len(rgba)} (want {w * h * 4}), nv12 {len(got)} (want {ow * oh * 3 // 2})")
        return 2
    want = nv12_of(rgba, w, h, x0, y0, cw, ch, ow, oh)
    bad = [i for i in range(len(want)) if want[i] != got[i]]
    ysize = ow * oh
    print(f"{len(bad)} of {len(want)} bytes differ (Y {sum(1 for i in bad if i < ysize)}, CbCr {sum(1 for i in bad if i >= ysize)})")
    for i in bad[:10]:
        plane, k = ("Y", i) if i < ysize else ("CbCr", i - ysize)
        print(f"  {plane} x={k % ow} y={k // ow}: cores {want[i]}, gpu {got[i]}")
    return 0 if not bad else 1


def main(a):
    if len(a) >= 6 and a[0] == "gen":
        gen(a[1], a[2], int(a[3]), int(a[4]), int(a[5]), int(a[6]) if len(a) > 6 else 1)
        return 0
    if len(a) == 11 and a[0] == "check":
        n = [int(x) for x in a[2:10]]
        return check(a[1], *n, a[10])
    print(__doc__ if __doc__ else "usage: see the header", file=sys.stderr)
    print("usage: nv12ref.py gen RAW TABLES W H BPL [SEED] | check RGBA W H X0 Y0 CW CH OW OH NV12", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
