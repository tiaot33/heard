#!/usr/bin/env python3
"""Generate all Heard Desktop & Web brand icon assets (Dual-Reel Capsule).

Produces:
- apps/desktop/assets/AppIcon.icns           (macOS bundle icon, 16..1024px @1x/@2x)
- apps/desktop/assets/AppIcon-1024.png       (1024px master preview PNG)
- apps/desktop/assets/heard.ico              (Windows multi-size 16..256px RGBA ICO)
- apps/desktop/assets/tray-light.png         (36x36 @2x Windows light-bar idle)
- apps/desktop/assets/tray-dark.png          (36x36 @2x Windows dark-bar idle)
- apps/desktop/assets/tray-light-rec.png     (36x36 @2x Windows light-bar recording)
- apps/desktop/assets/tray-dark-rec.png      (36x36 @2x Windows dark-bar recording)
- apps/desktop/assets/tray-macos-template.png  (44x32 @2x macOS template idle, 22x16pt)
- apps/desktop/assets/tray-macos-light-rec.png (44x32 @2x macOS light-bar recording, 22x16pt)
- apps/desktop/assets/tray-macos-dark-rec.png  (44x32 @2x macOS dark-bar recording, 22x16pt)
- apps/desktop/assets/app-icon.svg           (vector source for Obsidian Dual-Reel Capsule)
- apps/server/internal/web/static/favicon.svg (matching Web console favicon)

Requires macOS built-in `swift` and `iconutil` (zero third-party dependencies).
"""

from __future__ import annotations

import shutil
import struct
import subprocess
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
DESKTOP_ASSETS = ROOT / "apps" / "desktop" / "assets"
WEB_STATIC = ROOT / "apps" / "server" / "internal" / "web" / "static"

SWIFT_RENDERER = r"""
import Foundation
import CoreGraphics
import ImageIO
import UniformTypeIdentifiers

struct Color {
    let r: CGFloat
    let g: CGFloat
    let b: CGFloat
    let a: CGFloat

    init(hex: UInt32, alpha: CGFloat = 1.0) {
        self.r = CGFloat((hex >> 16) & 0xFF) / 255.0
        self.g = CGFloat((hex >> 8) & 0xFF) / 255.0
        self.b = CGFloat(hex & 0xFF) / 255.0
        self.a = alpha
    }

    var cg: CGColor {
        CGColor(colorSpace: CGColorSpace(name: CGColorSpace.sRGB)!, components: [r, g, b, a])!
    }
}

func makeContext(width: Int, height: Int) -> CGContext {
    let cs = CGColorSpace(name: CGColorSpace.sRGB)!
    let ctx = CGContext(
        data: nil,
        width: width,
        height: height,
        bitsPerComponent: 8,
        bytesPerRow: width * 4,
        space: cs,
        bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
    )!
    ctx.setAllowsAntialiasing(true)
    ctx.setShouldAntialias(true)
    ctx.interpolationQuality = .high
    // Flip to top-left origin so coordinates match SVG / design grid.
    ctx.translateBy(x: 0, y: CGFloat(height))
    ctx.scaleBy(x: 1, y: -1)
    return ctx
}

func makeContext(size: Int) -> CGContext {
    makeContext(width: size, height: size)
}

func savePNG(_ ctx: CGContext, to path: String) {
    guard let image = ctx.makeImage() else {
        fputs("Failed to make CGImage for \(path)\n", stderr)
        exit(1)
    }
    let url = URL(fileURLWithPath: path)
    guard let dest = CGImageDestinationCreateWithURL(url as CFURL, UTType.png.identifier as CFString, 1, nil) else {
        fputs("Failed to create PNG destination for \(path)\n", stderr)
        exit(1)
    }
    CGImageDestinationAddImage(dest, image, nil)
    if !CGImageDestinationFinalize(dest) {
        fputs("Failed to finalize PNG \(path)\n", stderr)
        exit(1)
    }
}

func renderAppIcon(size: Int, marginRatio: CGFloat, includeShadow: Bool, outPath: String) {
    let ctx = makeContext(size: size)
    let s = CGFloat(size)
    let inset = s * marginRatio
    let bodySize = s - inset * 2.0
    let bodyRect = CGRect(x: inset, y: inset, width: bodySize, height: bodySize)
    let radius = bodySize * 0.225
    let squircle = CGPath(roundedRect: bodyRect, cornerWidth: radius, cornerHeight: radius, transform: nil)

    // 1. Subtle outer drop shadow (macOS HIG icon depth)
    if includeShadow && size >= 64 {
        ctx.saveGState()
        ctx.setShadow(
            offset: CGSize(width: 0, height: -bodySize * 0.018),
            blur: bodySize * 0.036,
            color: Color(hex: 0x000000, alpha: 0.30).cg
        )
        ctx.addPath(squircle)
        ctx.setFillColor(Color(hex: 0x12151B).cg)
        ctx.fillPath()
        ctx.restoreGState()
    }

    // 2. Obsidian metallic vertical gradient inside squircle
    ctx.saveGState()
    ctx.addPath(squircle)
    ctx.clip()

    let cs = CGColorSpace(name: CGColorSpace.sRGB)!
    let bgGrad = CGGradient(
        colorsSpace: cs,
        colors: [Color(hex: 0x252A34).cg, Color(hex: 0x161920).cg, Color(hex: 0x101217).cg] as CFArray,
        locations: [0.0, 0.55, 1.0]
    )!
    ctx.drawLinearGradient(
        bgGrad,
        start: CGPoint(x: bodyRect.midX, y: bodyRect.minY),
        end: CGPoint(x: bodyRect.midX, y: bodyRect.maxY),
        options: []
    )

    // Subtle top specular sheen
    let sheenGrad = CGGradient(
        colorsSpace: cs,
        colors: [Color(hex: 0xFFFFFF, alpha: 0.11).cg, Color(hex: 0xFFFFFF, alpha: 0.0).cg] as CFArray,
        locations: [0.0, 1.0]
    )!
    ctx.drawLinearGradient(
        sheenGrad,
        start: CGPoint(x: bodyRect.midX, y: bodyRect.minY),
        end: CGPoint(x: bodyRect.midX, y: bodyRect.minY + bodySize * 0.45),
        options: []
    )
    ctx.restoreGState()

    // 3. Crisp hairline rim
    ctx.saveGState()
    let rimWidth = max(1.0, bodySize * 0.012)
    let rimRect = bodyRect.insetBy(dx: rimWidth * 0.5, dy: rimWidth * 0.5)
    let rimPath = CGPath(roundedRect: rimRect, cornerWidth: max(1.0, radius - rimWidth * 0.5), cornerHeight: max(1.0, radius - rimWidth * 0.5), transform: nil)
    ctx.addPath(rimPath)
    ctx.setStrokeColor(Color(hex: 0xFFFFFF, alpha: 0.14).cg)
    ctx.setLineWidth(rimWidth)
    ctx.strokePath()
    ctx.restoreGState()

    // 4. Dual-Reel Capsule mark (coordinates normalized to bodyRect 0..100)
    func pt(_ nx: CGFloat, _ ny: CGFloat) -> CGPoint {
        CGPoint(x: bodyRect.minX + bodySize * (nx / 100.0), y: bodyRect.minY + bodySize * (ny / 100.0))
    }
    func dim(_ n: CGFloat) -> CGFloat {
        bodySize * (n / 100.0)
    }

    let fg = Color(hex: 0xF5F7FA)
    let fgMuted = Color(hex: 0xF5F7FA, alpha: 0.38)
    let recRed = Color(hex: 0xE5484D)

    // Slightly boost stroke at tiny icon sizes for crisp legibility
    let strokeScale: CGFloat = size <= 32 ? 1.18 : 1.0

    // Capsule body
    let capRect = CGRect(x: pt(17.0, 31.0).x, y: pt(17.0, 31.0).y, width: dim(66.0), height: dim(40.0))
    let capPath = CGPath(roundedRect: capRect, cornerWidth: dim(14.5), cornerHeight: dim(14.5), transform: nil)
    ctx.saveGState()
    ctx.addPath(capPath)
    ctx.setStrokeColor(fg.cg)
    ctx.setLineWidth(dim(6.6 * strokeScale))
    ctx.strokePath()
    ctx.restoreGState()

    // Connecting tape bridge under the two reels (shown cleanly at >= 32px)
    if size >= 32 {
        ctx.saveGState()
        ctx.move(to: pt(36.5, 59.5))
        ctx.addLine(to: pt(63.5, 59.5))
        ctx.setStrokeColor(fgMuted.cg)
        ctx.setLineWidth(dim(3.6))
        ctx.setLineCap(.round)
        ctx.strokePath()
        ctx.restoreGState()
    }

    // Stereo left & right reels
    let reelRadius = dim(8.6)
    let leftCenter = pt(36.5, 51.0)
    let rightCenter = pt(63.5, 51.0)
    for center in [leftCenter, rightCenter] {
        ctx.saveGState()
        ctx.setFillColor(fg.cg)
        ctx.fillEllipse(in: CGRect(x: center.x - reelRadius, y: center.y - reelRadius, width: reelRadius * 2, height: reelRadius * 2))
        // Precision inner spindle pinhole at large sizes (Braun / Teenage Engineering detail)
        if size >= 64 {
            let hubR = dim(2.3)
            ctx.setFillColor(Color(hex: 0x161920).cg)
            ctx.fillEllipse(in: CGRect(x: center.x - hubR, y: center.y - hubR, width: hubR * 2, height: hubR * 2))
        }
        ctx.restoreGState()
    }

    // Studio vermilion REC indicator LED at top-right above capsule
    let ledCenter = pt(72.0, 22.5)
    let ledR = dim(size <= 32 ? 5.2 : 4.6)
    if size >= 64 {
        ctx.saveGState()
        ctx.setShadow(offset: .zero, blur: dim(4.5), color: Color(hex: 0xEF4444, alpha: 0.45).cg)
        ctx.setFillColor(recRed.cg)
        ctx.fillEllipse(in: CGRect(x: ledCenter.x - ledR, y: ledCenter.y - ledR, width: ledR * 2, height: ledR * 2))
        ctx.restoreGState()
    } else {
        ctx.setFillColor(recRed.cg)
        ctx.fillEllipse(in: CGRect(x: ledCenter.x - ledR, y: ledCenter.y - ledR, width: ledR * 2, height: ledR * 2))
    }

    savePNG(ctx, to: outPath)
}

func renderTrayIcon(size: Int, fgHex: UInt32, rightReelHex: UInt32, outPath: String) {
    // Engineered on a 36x36 pixel grid (18x18pt @2x) for crisp Windows system tray rendering.
    let ctx = makeContext(size: size)
    let scale = CGFloat(size) / 36.0

    let fg = Color(hex: fgHex)
    let rightFg = Color(hex: rightReelHex)

    // Capsule outline: outer bounds land at [1..35] x [6..30] (34x24px) on 36x36.
    let capRect = CGRect(x: 2.7 * scale, y: 7.7 * scale, width: 30.6 * scale, height: 20.6 * scale)
    let capPath = CGPath(roundedRect: capRect, cornerWidth: 7.2 * scale, cornerHeight: 7.2 * scale, transform: nil)
    ctx.addPath(capPath)
    ctx.setStrokeColor(fg.cg)
    ctx.setLineWidth(3.4 * scale)
    ctx.strokePath()

    // Left reel (me) & right reel (remote / turns vermilion when recording)
    let reelR = 3.8 * scale
    let leftCenter = CGPoint(x: 12.2 * scale, y: 18.0 * scale)
    let rightCenter = CGPoint(x: 23.8 * scale, y: 18.0 * scale)

    ctx.setFillColor(fg.cg)
    ctx.fillEllipse(in: CGRect(x: leftCenter.x - reelR, y: leftCenter.y - reelR, width: reelR * 2, height: reelR * 2))

    ctx.setFillColor(rightFg.cg)
    ctx.fillEllipse(in: CGRect(x: rightCenter.x - reelR, y: rightCenter.y - reelR, width: reelR * 2, height: reelR * 2))

    savePNG(ctx, to: outPath)
}

func renderMacOSTrayIcon(fgHex: UInt32, rightReelHex: UInt32, outPath: String) {
    // Engineered on a 44x32 pixel grid (22x16pt @2x Retina) to optically match native
    // macOS menu bar items (outer capsule bounds snap to [1..43] x [2..30] = 21x14pt).
    let ctx = makeContext(width: 44, height: 32)

    let fg = Color(hex: fgHex)
    let rightFg = Color(hex: rightReelHex)

    let capRect = CGRect(x: 3.0, y: 4.0, width: 38.0, height: 24.0)
    let capPath = CGPath(roundedRect: capRect, cornerWidth: 8.5, cornerHeight: 8.5, transform: nil)
    ctx.addPath(capPath)
    ctx.setStrokeColor(fg.cg)
    ctx.setLineWidth(4.0)
    ctx.strokePath()

    let reelR: CGFloat = 4.5
    let leftCenter = CGPoint(x: 14.5, y: 16.0)
    let rightCenter = CGPoint(x: 29.5, y: 16.0)

    ctx.setFillColor(fg.cg)
    ctx.fillEllipse(in: CGRect(x: leftCenter.x - reelR, y: leftCenter.y - reelR, width: reelR * 2, height: reelR * 2))

    ctx.setFillColor(rightFg.cg)
    ctx.fillEllipse(in: CGRect(x: rightCenter.x - reelR, y: rightCenter.y - reelR, width: reelR * 2, height: reelR * 2))

    savePNG(ctx, to: outPath)
}

let args = CommandLine.arguments
if args.count < 2 {
    fputs("Usage: swift renderer <outDir>\n", stderr)
    exit(1)
}
let outDir = args[1]

// 1. macOS iconset sizes (Apple HIG ~10% margin + subtle drop shadow)
let iconsetDir = (outDir as NSString).appendingPathComponent("AppIcon.iconset")
try! FileManager.default.createDirectory(atPath: iconsetDir, withIntermediateDirectories: true)
let macSpecs: [(String, Int)] = [
    ("icon_16x16.png", 16),
    ("icon_16x16@2x.png", 32),
    ("icon_32x32.png", 32),
    ("icon_32x32@2x.png", 64),
    ("icon_128x128.png", 128),
    ("icon_128x128@2x.png", 256),
    ("icon_256x256.png", 256),
    ("icon_256x256@2x.png", 512),
    ("icon_512x512.png", 512),
    ("icon_512x512@2x.png", 1024),
]
for (name, px) in macSpecs {
    let margin: CGFloat = px <= 32 ? 0.06 : 0.09765625 // exact 100/1024 HIG margin
    renderAppIcon(size: px, marginRatio: margin, includeShadow: px >= 64, outPath: (iconsetDir as NSString).appendingPathComponent(name))
}

// 2. Windows ICO PNG layers (tighter 5.5% margin for native Win11 look)
let icoDir = (outDir as NSString).appendingPathComponent("win-ico")
try! FileManager.default.createDirectory(atPath: icoDir, withIntermediateDirectories: true)
for px in [16, 24, 32, 48, 64, 128, 256] {
    renderAppIcon(size: px, marginRatio: 0.055, includeShadow: false, outPath: (icoDir as NSString).appendingPathComponent("win_\(px).png"))
}

// 3. Status bar / system tray PNGs (36x36 @2x for Windows; 44x32 @2x = 22x16pt for macOS)
renderTrayIcon(size: 36, fgHex: 0x14171D, rightReelHex: 0x14171D, outPath: (outDir as NSString).appendingPathComponent("tray-light.png"))
renderTrayIcon(size: 36, fgHex: 0xF5F7FA, rightReelHex: 0xF5F7FA, outPath: (outDir as NSString).appendingPathComponent("tray-dark.png"))
renderTrayIcon(size: 36, fgHex: 0x14171D, rightReelHex: 0xDC4437, outPath: (outDir as NSString).appendingPathComponent("tray-light-rec.png"))
renderTrayIcon(size: 36, fgHex: 0xF5F7FA, rightReelHex: 0xEF4444, outPath: (outDir as NSString).appendingPathComponent("tray-dark-rec.png"))
renderMacOSTrayIcon(fgHex: 0x000000, rightReelHex: 0x000000, outPath: (outDir as NSString).appendingPathComponent("tray-macos-template.png"))
renderMacOSTrayIcon(fgHex: 0x14171D, rightReelHex: 0xDC4437, outPath: (outDir as NSString).appendingPathComponent("tray-macos-light-rec.png"))
renderMacOSTrayIcon(fgHex: 0xFFFFFF, rightReelHex: 0xFF453A, outPath: (outDir as NSString).appendingPathComponent("tray-macos-dark-rec.png"))
"""

APP_ICON_SVG = """<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <defs>
    <linearGradient id="bg" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%" stop-color="#252a34"/>
      <stop offset="55%" stop-color="#161920"/>
      <stop offset="100%" stop-color="#101217"/>
    </linearGradient>
    <linearGradient id="sheen" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%" stop-color="#ffffff" stop-opacity="0.11"/>
      <stop offset="45%" stop-color="#ffffff" stop-opacity="0"/>
    </linearGradient>
  </defs>
  <rect x="4" y="4" width="92" height="92" rx="21" fill="url(#bg)"/>
  <rect x="4" y="4" width="92" height="92" rx="21" fill="url(#sheen)"/>
  <rect x="4.6" y="4.6" width="90.8" height="90.8" rx="20.4" fill="none" stroke="#ffffff" stroke-opacity="0.14" stroke-width="1.2"/>
  <rect x="19.6" y="32.5" width="60.8" height="36.8" rx="13.3" fill="none" stroke="#f5f7fa" stroke-width="6.1"/>
  <line x1="37.6" y1="58.7" x2="62.4" y2="58.7" stroke="#f5f7fa" stroke-opacity="0.38" stroke-width="3.3" stroke-linecap="round"/>
  <circle cx="37.6" cy="50.9" r="7.9" fill="#f5f7fa"/>
  <circle cx="37.6" cy="50.9" r="2.1" fill="#161920"/>
  <circle cx="62.4" cy="50.9" r="7.9" fill="#f5f7fa"/>
  <circle cx="62.4" cy="50.9" r="2.1" fill="#161920"/>
  <circle cx="70.2" cy="24.7" r="4.2" fill="#e5484d"/>
</svg>
"""


def pack_ico(png_paths: list[tuple[int, Path]], out_path: Path) -> None:
    """Pack multiple PNG layers into a standard Windows .ico container."""
    images: list[tuple[int, bytes]] = []
    for size, path in png_paths:
        images.append((size, path.read_bytes()))

    count = len(images)
    header = struct.pack("<HHH", 0, 1, count)
    entries = bytearray()
    payload = bytearray()
    offset = 6 + 16 * count

    for size, raw in images:
        dim_byte = 0 if size >= 256 else size
        entries.extend(
            struct.pack(
                "<BBBBHHII",
                dim_byte,
                dim_byte,
                0,
                0,
                1,
                32,
                len(raw),
                offset,
            )
        )
        payload.extend(raw)
        offset += len(raw)

    out_path.write_bytes(header + bytes(entries) + bytes(payload))


def main() -> None:
    DESKTOP_ASSETS.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="heard-icons-") as tmp:
        tmp_dir = Path(tmp)
        swift_file = tmp_dir / "render.swift"
        swift_file.write_text(SWIFT_RENDERER, encoding="utf-8")

        subprocess.run(["swift", str(swift_file), str(tmp_dir)], check=True)

        iconset = tmp_dir / "AppIcon.iconset"
        icns_path = DESKTOP_ASSETS / "AppIcon.icns"
        subprocess.run(
            ["iconutil", "-c", "icns", str(iconset), "-o", str(icns_path)],
            check=True,
        )

        shutil.copy2(iconset / "icon_512x512@2x.png", DESKTOP_ASSETS / "AppIcon-1024.png")

        win_dir = tmp_dir / "win-ico"
        win_layers = [(sz, win_dir / f"win_{sz}.png") for sz in (16, 24, 32, 48, 64, 128, 256)]
        pack_ico(win_layers, DESKTOP_ASSETS / "heard.ico")

        for name in (
            "tray-light.png",
            "tray-dark.png",
            "tray-light-rec.png",
            "tray-dark-rec.png",
            "tray-macos-template.png",
            "tray-macos-light-rec.png",
            "tray-macos-dark-rec.png",
        ):
            shutil.copy2(tmp_dir / name, DESKTOP_ASSETS / name)

    (DESKTOP_ASSETS / "app-icon.svg").write_text(APP_ICON_SVG, encoding="utf-8")
    if WEB_STATIC.is_dir():
        (WEB_STATIC / "favicon.svg").write_text(APP_ICON_SVG, encoding="utf-8")

    for p in sorted(DESKTOP_ASSETS.iterdir()):
        print(f"generated: {p.relative_to(ROOT)} ({p.stat().st_size} bytes)")
    if (WEB_STATIC / "favicon.svg").exists():
        p = WEB_STATIC / "favicon.svg"
        print(f"generated: {p.relative_to(ROOT)} ({p.stat().st_size} bytes)")


if __name__ == "__main__":
    main()
