import AppKit
import CoreGraphics
import Foundation

// Telegram Uploader icon (方案 A · 疾飞队列):
// A crisp 3D rounded paper plane flying across a blue-violet superellipse with
// three capsule queue trails (mint main trail + two translucent white companions).
//
// Usage:
//   swift packaging/icon/AppIcon.swift [output-path]   (default: icon-1024.png)

let outPath = CommandLine.arguments.count > 1 ? CommandLine.arguments[1] : "icon-1024.png"
let size: CGFloat = 1024
// sRGB keeps icon assets compact without dual P3 copies.
let cs = CGColorSpace(name: CGColorSpace.sRGB)!
let ctx = CGContext(
    data: nil,
    width: Int(size),
    height: Int(size),
    bitsPerComponent: 8,
    bytesPerRow: 0,
    space: cs,
    bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
)!

func color(_ hex: UInt32, _ a: CGFloat = 1.0) -> CGColor {
    CGColor(
        colorSpace: cs,
        components: [
            CGFloat((hex >> 16) & 0xFF) / 255.0,
            CGFloat((hex >> 8) & 0xFF) / 255.0,
            CGFloat(hex & 0xFF) / 255.0,
            a,
        ]
    )!
}

/// Apple-style continuous corner (superellipse) inside rect.
func squircle(_ rect: CGRect, n: CGFloat = 5.0) -> CGPath {
    let path = CGMutablePath()
    let a = rect.width / 2
    let b = rect.height / 2
    let cx = rect.midX
    let cy = rect.midY
    for i in 0...720 {
        let t = CGFloat(i) / 720.0 * 2.0 * .pi
        let c = cos(t)
        let s = sin(t)
        let x = cx + a * (c >= 0 ? 1 : -1) * pow(abs(c), 2.0 / n)
        let y = cy + b * (s >= 0 ? 1 : -1) * pow(abs(s), 2.0 / n)
        if i == 0 {
            path.move(to: CGPoint(x: x, y: y))
        } else {
            path.addLine(to: CGPoint(x: x, y: y))
        }
    }
    path.closeSubpath()
    return path
}

/// Smooth rounded polygon using addArc(tangent1End:tangent2End:radius:).
/// Radii are clamped below half the shorter adjacent edge length.
func roundedPolygon(_ pts: [CGPoint], radii: [CGFloat]) -> CGPath {
    precondition(pts.count >= 3 && pts.count == radii.count)
    let n = pts.count
    let path = CGMutablePath()

    func dist(_ a: CGPoint, _ b: CGPoint) -> CGFloat {
        hypot(b.x - a.x, b.y - a.y)
    }

    var safeRadii = [CGFloat](repeating: 0, count: n)
    for i in 0..<n {
        let prev = pts[(i - 1 + n) % n]
        let cur = pts[i]
        let next = pts[(i + 1) % n]
        let maxR = min(dist(prev, cur), dist(cur, next)) * 0.45
        safeRadii[i] = min(radii[i], maxR)
    }

    let firstMid = CGPoint(x: (pts[n - 1].x + pts[0].x) / 2, y: (pts[n - 1].y + pts[0].y) / 2)
    path.move(to: firstMid)
    for i in 0..<n {
        let cur = pts[i]
        let next = pts[(i + 1) % n]
        path.addArc(tangent1End: cur, tangent2End: next, radius: safeRadii[i])
    }
    path.closeSubpath()
    return path
}

func fillShadedMint(_ ctx: CGContext, path: CGPath, topPt: CGPoint, botPt: CGPoint) {
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: -10), blur: 22, color: color(0x160A50, 0.30))
    ctx.addPath(path)
    ctx.setFillColor(color(0x5FF5C8))
    ctx.fillPath()
    ctx.restoreGState()

    ctx.saveGState()
    ctx.addPath(path)
    ctx.clip()
    let g = CGGradient(
        colorsSpace: cs,
        colors: [color(0xB4FFE9, 0.58), color(0x1FC9A0, 0.42)] as CFArray,
        locations: [0, 1]
    )!
    ctx.drawLinearGradient(g, start: topPt, end: botPt, options: [])
    ctx.restoreGState()
}

// macOS icon grid: 824 pt body centred in 1024, leaving room for the drop shadow.
let body = CGRect(x: 100, y: 100, width: 824, height: 824)
let shape = squircle(body)

// Outer drop shadow.
ctx.saveGState()
ctx.setShadow(offset: CGSize(width: 0, height: -12), blur: 24, color: color(0x0A0A2A, 0.30))
ctx.addPath(shape)
ctx.setFillColor(color(0x4F5FF6))
ctx.fillPath()
ctx.restoreGState()

// Background gradient: sky blue (top-left) to violet (bottom-right).
ctx.saveGState()
ctx.addPath(shape)
ctx.clip()
let bg = CGGradient(
    colorsSpace: cs,
    colors: [color(0x3695FF), color(0x4F5FF6), color(0x7E42EA)] as CFArray,
    locations: [0, 0.52, 1]
)!
ctx.drawLinearGradient(bg, start: CGPoint(x: 140, y: 924), end: CGPoint(x: 884, y: 100), options: [])

// Soft overhead sheen.
let sheen = CGGradient(
    colorsSpace: cs,
    colors: [color(0xFFFFFF, 0.22), color(0xFFFFFF, 0.0)] as CFArray,
    locations: [0, 1]
)!
ctx.drawRadialGradient(
    sheen,
    startCenter: CGPoint(x: 370, y: 890),
    startRadius: 0,
    endCenter: CGPoint(x: 370, y: 890),
    endRadius: 620,
    options: []
)

// Subtle deeper floor for vertical depth.
let floor = CGGradient(
    colorsSpace: cs,
    colors: [color(0x0B1045, 0.0), color(0x0B1045, 0.24)] as CFArray,
    locations: [0, 1]
)!
ctx.drawLinearGradient(floor, start: CGPoint(x: 512, y: 500), end: CGPoint(x: 512, y: 100), options: [])
ctx.restoreGState()

// Hairline inner border for definition on dark docks.
ctx.saveGState()
ctx.addPath(shape)
ctx.clip()
ctx.addPath(shape)
ctx.setStrokeColor(color(0xFFFFFF, 0.20))
ctx.setLineWidth(4)
ctx.strokePath()
ctx.restoreGState()

// Flight axis rotated +36 degrees (pointing upper-right).
ctx.saveGState()
ctx.translateBy(x: 562, y: 552)
ctx.rotate(by: 36.0 * .pi / 180.0)

// Three parallel queue capsule trails behind the tail.
let upperTrail = CGPath(roundedRect: CGRect(x: -316, y: 61, width: 132, height: 38), cornerWidth: 19, cornerHeight: 19, transform: nil)
ctx.saveGState()
ctx.setShadow(offset: CGSize(width: -4, height: -8), blur: 16, color: color(0x160A50, 0.20))
ctx.addPath(upperTrail)
ctx.setFillColor(color(0xFFFFFF, 0.78))
ctx.fillPath()
ctx.restoreGState()

let lowerTrail = CGPath(roundedRect: CGRect(x: -292, y: -99, width: 110, height: 38), cornerWidth: 19, cornerHeight: 19, transform: nil)
ctx.saveGState()
ctx.setShadow(offset: CGSize(width: -4, height: -8), blur: 16, color: color(0x160A50, 0.20))
ctx.addPath(lowerTrail)
ctx.setFillColor(color(0xFFFFFF, 0.72))
ctx.fillPath()
ctx.restoreGState()

// Center mint main queue capsule.
let centerTrail = CGPath(roundedRect: CGRect(x: -368, y: -24, width: 224, height: 48), cornerWidth: 24, cornerHeight: 24, transform: nil)
fillShadedMint(
    ctx,
    path: centerTrail,
    topPt: CGPoint(x: -144, y: 24),
    botPt: CGPoint(x: -368, y: -24)
)

// Paper plane silhouette.
let nose = CGPoint(x: 236, y: 0)
let topWing = CGPoint(x: -174, y: 178)
let notch = CGPoint(x: -78, y: 0)
let botWing = CGPoint(x: -174, y: -178)
let planePath = roundedPolygon([nose, topWing, notch, botWing], radii: [20, 28, 16, 28])

// Soft shadow & base white ceramic fill.
ctx.saveGState()
ctx.setShadow(offset: CGSize(width: 2, height: -14), blur: 24, color: color(0x14084D, 0.32))
ctx.addPath(planePath)
ctx.setFillColor(color(0xFFFFFF))
ctx.fillPath()
ctx.restoreGState()

ctx.saveGState()
ctx.addPath(planePath)
ctx.clip()

// Subtle overall top-wing sheen.
let upperG = CGGradient(
    colorsSpace: cs,
    colors: [color(0xFFFFFF), color(0xEDF2FF)] as CFArray,
    locations: [0, 1]
)!
ctx.drawLinearGradient(upperG, start: CGPoint(x: -174, y: 178), end: CGPoint(x: 236, y: 0), options: [])

// Lower wing cool ice-blue shading for origami volume.
let lowerWing = CGMutablePath()
lowerWing.move(to: nose)
lowerWing.addLine(to: notch)
lowerWing.addLine(to: botWing)
lowerWing.closeSubpath()
ctx.saveGState()
ctx.addPath(lowerWing)
ctx.clip()
let lowerG = CGGradient(
    colorsSpace: cs,
    colors: [color(0xDCE5FF, 0.56), color(0xB3C6FF, 0.72)] as CFArray,
    locations: [0, 1]
)!
ctx.drawLinearGradient(lowerG, start: CGPoint(x: 120, y: 0), end: CGPoint(x: -160, y: -170), options: [])
ctx.restoreGState()

// Inner fold crease shadow wedge (extended smoothly past the notch to avoid seam clipping).
let crease = CGMutablePath()
crease.move(to: nose)
crease.addLine(to: CGPoint(x: -118, y: -38))
crease.addLine(to: CGPoint(x: -118, y: 0))
crease.closeSubpath()
let creaseG = CGGradient(
    colorsSpace: cs,
    colors: [color(0x748BF0, 0.14), color(0x6379E6, 0.36)] as CFArray,
    locations: [0, 1]
)!
ctx.saveGState()
ctx.addPath(crease)
ctx.clip()
ctx.drawLinearGradient(creaseG, start: nose, end: CGPoint(x: -108, y: -26), options: [])
ctx.restoreGState()

// Crisp faint highlight along top spine.
ctx.saveGState()
ctx.move(to: nose)
ctx.addLine(to: notch)
ctx.setStrokeColor(color(0xFFFFFF, 0.85))
ctx.setLineWidth(3)
ctx.strokePath()
ctx.restoreGState()

ctx.restoreGState() // end plane clip
ctx.restoreGState() // end rotated context

let outURL = URL(fileURLWithPath: outPath)
try! FileManager.default.createDirectory(at: outURL.deletingLastPathComponent(), withIntermediateDirectories: true)
let image = ctx.makeImage()!
let rep = NSBitmapImageRep(cgImage: image)
let data = rep.representation(using: .png, properties: [:])!
try! data.write(to: outURL)
print("wrote \(outPath)")
