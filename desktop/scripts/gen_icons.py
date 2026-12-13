#!/usr/bin/env python3
"""生成 MiNotes Offline 的应用图标（原创图形，MIT 授权）。

图形：橙色圆角方块 + 白色便签纸 + 折角 + 三条文本线 + 右下角小锁点，
和「离线笔记 + 私密笔记」的产品定位对应。4x 超采样后缩放，边缘不毛。
"""

from PIL import Image, ImageDraw, ImageFilter
import os

S = 1024
SUP = 4
SZ = S * SUP
HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
BUILD = os.path.join(ROOT, "build")


def rr(draw, box, radius, fill):
    draw.rounded_rectangle(box, radius=radius, fill=fill)


def main():
    img = Image.new("RGBA", (SZ, SZ), (0, 0, 0, 0))
    d = ImageDraw.Draw(img)

    # 底：橙色渐变圆角方块
    pad = 56 * SUP
    box = (pad, pad, SZ - pad, SZ - pad)
    grad = Image.new("RGBA", (SZ, SZ), (0, 0, 0, 0))
    gd = ImageDraw.Draw(grad)
    for y in range(SZ):
        t = y / SZ
        r = int(255 * (1 - 0.06 * t))
        g = int(138 * (1 - 0.25 * t) + 30 * t)
        b = int(61 * (1 - 0.55 * t) + 5 * t)
        gd.line([(0, y), (SZ, y)], fill=(r, g, b, 255))
    mask = Image.new("L", (SZ, SZ), 0)
    ImageDraw.Draw(mask).rounded_rectangle(box, radius=210 * SUP, fill=255)
    img.paste(grad, (0, 0), mask)

    # 便签纸
    paper = Image.new("RGBA", (SZ, SZ), (0, 0, 0, 0))
    pd = ImageDraw.Draw(paper)
    x0, y0, x1, y1 = 300 * SUP, 236 * SUP, 724 * SUP, 788 * SUP
    rr(pd, (x0, y0, x1, y1), 52 * SUP, (255, 255, 255, 255))
    # 折角
    fold = 132 * SUP
    pd.polygon([(x1 - fold, y0), (x1, y0 + fold), (x1 - fold, y0 + fold)], fill=(255, 233, 219, 255))
    pd.polygon([(x1 - fold, y0), (x1 - fold, y0 + fold), (x1, y0 + fold)], fill=(255, 214, 190, 255))
    # 文本线
    for i, w in enumerate([264, 212, 236]):
        yy = (360 + i * 92) * SUP
        rr(pd, (x0 + 66 * SUP, yy, x0 + 66 * SUP + w * SUP, yy + 30 * SUP), 15 * SUP, (232, 234, 239, 255))
    # 私密小锁点
    rr(pd, (x1 - 150 * SUP, y1 - 104 * SUP, x1 - 62 * SUP, y1 - 16 * SUP), 22 * SUP, (255, 106, 31, 255))
    pd.ellipse((x1 - 130 * SUP, y1 - 88 * SUP, x1 - 120 * SUP, y1 - 78 * SUP), fill=(255, 255, 255, 255))

    # 柔和投影
    shadow = Image.new("RGBA", (SZ, SZ), (0, 0, 0, 0))
    sd = ImageDraw.Draw(shadow)
    sd.rounded_rectangle((x0 + 6 * SUP, y0 + 18 * SUP, x1 + 6 * SUP, y1 + 18 * SUP), radius=52 * SUP,
                         fill=(120, 30, 0, 90))
    shadow = shadow.filter(ImageFilter.GaussianBlur(18 * SUP))
    img.alpha_composite(shadow)
    img.alpha_composite(paper)

    final = img.resize((S, S), Image.LANCZOS)
    os.makedirs(BUILD, exist_ok=True)
    final.save(os.path.join(BUILD, "appicon.png"))
    final.save(os.path.join(ROOT, "frontend", "dist", "appicon.png"))
    icons = [16, 20, 24, 32, 40, 48, 64, 96, 128, 256]
    final.save(os.path.join(BUILD, "windows", "icon.ico"), sizes=[(s, s) for s in icons])
    written = ["build/appicon.png", "build/windows/icon.ico", "frontend/dist/appicon.png"]

    # 浏览器扩展图标用同一套原创视觉，保证仓库里不出现第二套品牌图。
    # 仓库结构不完整（只拷了 desktop 目录）时跳过，不影响桌面端构建。
    ext = os.path.join(os.path.dirname(ROOT), "icons")
    if os.path.isdir(ext):
        for size in (16, 48, 128):
            final.resize((size, size), Image.LANCZOS).convert("RGBA").save(
                os.path.join(ext, "icon%d.png" % size))
            written.append("icons/icon%d.png" % size)
        final.resize((128, 128), Image.LANCZOS).convert("RGBA").save(
            os.path.join(ext, "mi_note.png"))
        written.append("icons/mi_note.png")

    print("wrote " + ", ".join(written))


if __name__ == "__main__":
    os.makedirs(os.path.join(BUILD, "windows"), exist_ok=True)
    main()
