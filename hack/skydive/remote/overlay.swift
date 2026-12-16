import AppKit

let inkPath = ("~/.unreal-agent/ink.json" as NSString).expandingTildeInPath

struct Stroke: Codable { var tool: String?; var points: [String]?; var color: String?; var size: Double?; var text: String? }

final class OverlayView: NSView {
    var strokes: [Stroke] = []
    override var isOpaque: Bool { false }
    override func draw(_ dirtyRect: NSRect) {
        guard let ctx = NSGraphicsContext.current?.cgContext else { return }
        ctx.clear(bounds)
        let picW = 1024.0, picH = 660.0
        let sx = bounds.width / picW, sy = bounds.height / picH
        for s in strokes {
            let tool = s.tool ?? "pen"
            if tool == "clear" { continue }
            let color = NSColor(hex: s.color ?? "#22ccff")
            let width = CGFloat((s.size ?? 6) * sx)
            if let text = s.text, !text.isEmpty {
                let font = NSFont.systemFont(ofSize: CGFloat((s.size ?? 24) * sy), weight: .semibold)
                let attrs: [NSAttributedString.Key: Any] = [.font: font, .foregroundColor: color]
                let pt = (s.points?.first.flatMap { parsePt($0) }) ?? (100, 300)
                (text as NSString).draw(at: NSPoint(x: pt.0 * sx, y: bounds.height - pt.1 * sy - CGFloat((s.size ?? 24) * sy)), withAttributes: attrs)
                continue
            }
            let pts = (s.points ?? []).compactMap { parsePt($0) }
            if pts.count < 2 { continue }
            ctx.setStrokeColor(color.cgColor)
            ctx.setLineWidth(width)
            ctx.setLineCap(.round)
            ctx.setLineJoin(.round)
            ctx.beginPath()
            ctx.move(to: CGPoint(x: pts[0].0 * sx, y: bounds.height - pts[0].1 * sy))
            for p in pts.dropFirst() { ctx.addLine(to: CGPoint(x: p.0 * sx, y: bounds.height - p.1 * sy)) }
            ctx.strokePath()
        }
    }
}

func parsePt(_ s: String) -> (Double, Double)? {
    let parts = s.split(separator: ",")
    guard parts.count == 2, let x = Double(parts[0]), let y = Double(parts[1]) else { return nil }
    return (x, y)
}

extension NSColor {
    convenience init(hex: String) {
        var h = hex.trimmingCharacters(in: .whitespacesAndNewlines)
        if h.hasPrefix("#") { h.removeFirst() }
        if h.count == 3 { h = h.map { "\($0)\($0)" }.joined() }
        var v: UInt64 = 0x22ccff
        Scanner(string: h).scanHexInt64(&v)
        self.init(calibratedRed: CGFloat((v >> 16) & 0xff) / 255.0, green: CGFloat((v >> 8) & 0xff) / 255.0, blue: CGFloat(v & 0xff) / 255.0, alpha: 1)
    }
}

final class AppDelegate: NSObject, NSApplicationDelegate {
    var windows: [NSWindow] = []
    var views: [OverlayView] = []
    func applicationDidFinishLaunching(_ n: Notification) {
        for screen in NSScreen.screens {
            let w = NSWindow(contentRect: screen.frame, styleMask: [.borderless], backing: .buffered, defer: false)
            w.level = .screenSaver
            w.isOpaque = false
            w.backgroundColor = .clear
            w.ignoresMouseEvents = true
            w.hasShadow = false
            w.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .stationary]
            let v = OverlayView(frame: NSRect(origin: .zero, size: screen.frame.size))
            w.contentView = v
            w.orderFrontRegardless()
            windows.append(w); views.append(v)
        }
        Timer.scheduledTimer(withTimeInterval: 0.12, repeats: true) { _ in
            if let data = FileManager.default.contents(atPath: inkPath),
               let arr = try? JSONDecoder().decode([Stroke].self, from: data) {
                if arr.count == 0 || (arr.last?.tool == "clear") {
                    for v in self.views { v.strokes = arr.count == 0 ? [] : (arr.last?.tool == "clear" ? [] : arr); v.needsDisplay = true }
                    return
                }
                for v in self.views { v.strokes = arr; v.needsDisplay = true }
            }
        }
    }
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory)
let delegate = AppDelegate()
app.delegate = delegate
app.run()
