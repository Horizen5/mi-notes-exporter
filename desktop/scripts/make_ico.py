#!/usr/bin/env python3
"""把一张正方形 PNG 转成多尺寸 Windows .ico。

build_local.ps1 在 .local-assets 里只放了 PNG、没放 ico 时调用这个脚本。
尺寸覆盖 Windows 从任务栏到 Alt+Tab 的常见档位。
"""

import os
import sys

from PIL import Image

SIZES = [(16, 16), (20, 20), (24, 24), (32, 32), (40, 40),
         (48, 48), (64, 64), (96, 96), (128, 128), (256, 256)]


def main():
    if len(sys.argv) != 3:
        print("用法: make_ico.py <源.png> <目标.ico>", file=sys.stderr)
        return 2
    src, dst = sys.argv[1], sys.argv[2]
    if not os.path.isfile(src):
        print("源文件不存在: %s" % src, file=sys.stderr)
        return 2
    with Image.open(src) as im:
        im = im.convert("RGBA")
        if im.width != im.height:
            print("源图必须是正方形，当前 %dx%d" % (im.width, im.height), file=sys.stderr)
            return 2
        im.save(dst, format="ICO", sizes=SIZES)
    print("wrote %s (%d layers)" % (dst, len(SIZES)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
