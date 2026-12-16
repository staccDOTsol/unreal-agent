import Foundation
import AppKit
import CoreGraphics
var out: [[String: Any]] = []
if let list = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] {
    for w in list {
        guard let layer = w[kCGWindowLayer as String] as? Int, layer == 0 else { continue }
        guard let owner = w[kCGWindowOwnerName as String] as? String else { continue }
        let title = (w[kCGWindowName as String] as? String) ?? ""
        let num = (w[kCGWindowNumber as String] as? Int) ?? 0
        var x = 0.0, y = 0.0, ww = 0.0, hh = 0.0
        if let b = w[kCGWindowBounds as String] as? [String: Any] {
            x = (b["X"] as? Double) ?? 0; y = (b["Y"] as? Double) ?? 0
            ww = (b["Width"] as? Double) ?? 0; hh = (b["Height"] as? Double) ?? 0
        }
        if ww < 40 || hh < 40 { continue }
        out.append(["id": num, "app": owner, "title": title, "x": x, "y": y, "w": ww, "h": hh])
    }
}
let screens: [[String: Any]] = NSScreen.screens.map { s in
    let f = s.frame
    let h = NSScreen.screens.first?.frame.height ?? 0
    return ["x": f.origin.x, "y": h - f.origin.y - f.height, "w": f.width, "h": f.height, "main": s == NSScreen.main]
}
let data = try! JSONSerialization.data(withJSONObject: ["windows": out, "screens": screens])
print(String(data: data, encoding: .utf8)!)
