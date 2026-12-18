import Foundation
import AppKit
import ApplicationServices
import CoreGraphics

// skyax: accessibility-tree alternative to framewise OCR. Dumps the exact
// text/roles/bounds of on-screen UI elements per app/window for every app with
// a layer-0 onscreen window. Forces Chromium/Electron accessibility trees on
// (AXManualAccessibility / AXEnhancedUserInterface) so OpenCode/Brave expose
// their real text instead of relying on screenshots.

let mainScreenH = NSScreen.screens.first?.frame.height ?? 0

func axAttr(_ el: AXUIElement, _ key: String) -> Any? {
    var v: CFTypeRef?
    let r = AXUIElementCopyAttributeValue(el, key as CFString, &v)
    return r == .success ? v : nil
}

func axPoint(_ el: AXUIElement, _ key: String) -> CGPoint? {
    guard let v = axAttr(el, key) else { return nil }
    guard CFGetTypeID(v as CFTypeRef) == AXValueGetTypeID() else { return nil }
    let axv = v as! AXValue
    var pt = CGPoint.zero
    if AXValueGetValue(axv, .cgPoint, &pt) { return pt }
    return nil
}

func axSize(_ el: AXUIElement, _ key: String) -> CGSize? {
    guard let v = axAttr(el, key) else { return nil }
    guard CFGetTypeID(v as CFTypeRef) == AXValueGetTypeID() else { return nil }
    let axv = v as! AXValue
    var sz = CGSize.zero
    if AXValueGetValue(axv, .cgSize, &sz) { return sz }
    return nil
}

func clip(_ s: String, _ maxLen: Int) -> String {
    let t = s.trimmingCharacters(in: .whitespacesAndNewlines)
    if t.count <= maxLen { return t }
    return String(t.prefix(maxLen)) + "…"
}

struct AxItem {
    var text: String
    var role: String
    var x: Double
    var y: Double
    var w: Double
    var h: Double
    var hasBounds: Bool
}

// Gather candidate onscreen PIDs/windows from CGWindowList (layer 0 only).
var cgByPID: [pid_t: [[String: Any]]] = [:]
var cgPids: [pid_t] = []
struct CgStackWin { let pid: pid_t; let x: Double; let y: Double; let w: Double; let h: Double }
var cgStack: [CgStackWin] = []
if let list = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] {
    for w in list {
        guard let layer = w[kCGWindowLayer as String] as? Int, layer == 0 else { continue }
        guard let pidNum = w[kCGWindowOwnerPID as String] as? Int else { continue }
        let pid = pid_t(pidNum)
        guard let b = w[kCGWindowBounds as String] as? [String: Any] else { continue }
        let x = (b["X"] as? Double) ?? 0
        let y = (b["Y"] as? Double) ?? 0
        let ww = (b["Width"] as? Double) ?? 0
        let hh = (b["Height"] as? Double) ?? 0
        if ww < 40 || hh < 40 { continue }
        if ww < 200 && hh < 120 { continue }
        let owner = (w[kCGWindowOwnerName as String] as? String) ?? ""
        let entry: [String: Any] = ["owner": owner, "x": x, "y": y, "w": ww, "h": hh]
        cgStack.append(CgStackWin(pid: pid, x: x, y: y, w: ww, h: hh))
        if cgByPID[pid] == nil { cgPids.append(pid); cgByPID[pid] = [] }
        cgByPID[pid]!.append(entry)
    }
}


func coveredByOther(_ x: Double, _ y: Double, _ pid: pid_t) -> Bool {
    for cw in cgStack {
        if x >= cw.x && x <= cw.x + cw.w && y >= cw.y && y <= cw.y + cw.h {
            return cw.pid != pid
        }
    }
    return false
}

func rectMostlyVisible(_ r: CGRect, _ pid: pid_t) -> Bool {
    let pts: [(Double, Double)] = [
        (Double(r.midX), Double(r.midY)),
        (Double(r.minX + r.width * 0.2), Double(r.minY + r.height * 0.2)),
        (Double(r.minX + r.width * 0.8), Double(r.minY + r.height * 0.2)),
        (Double(r.minX + r.width * 0.2), Double(r.minY + r.height * 0.8)),
        (Double(r.minX + r.width * 0.8), Double(r.minY + r.height * 0.8)),
    ]
    for (x, y) in pts {
        if !coveredByOther(x, y, pid) { return true }
    }
    return false
}

var appsOut: [[String: Any]] = []
let appsLock = NSLock()
let group = DispatchGroup()
for pid in cgPids {
    group.enter()
    DispatchQueue.global(qos: .userInitiated).async {
    // Skip apps whose windows are entirely covered by higher-z windows.
    var appRects: [CGRect] = []
    for cw in cgStack where cw.pid == pid {
        appRects.append(CGRect(x: cw.x, y: cw.y, width: cw.w, height: cw.h))
    }
    if !appRects.isEmpty {
        var anyVisible = false
        for r in appRects { if rectMostlyVisible(r, pid) { anyVisible = true; break } }
        if !anyVisible {
            appsLock.lock()
            appsOut.append(["app": NSRunningApplication(processIdentifier: pid)?.localizedName ?? "", "pid": Int(pid), "windows": [], "items": []])
            appsLock.unlock()
            group.leave()
            return
        }
    }
    let appEl = AXUIElementCreateApplication(pid)
    AXUIElementSetMessagingTimeout(appEl, 0.5)
    AXUIElementSetAttributeValue(appEl, "AXManualAccessibility" as CFString, kCFBooleanTrue)
    AXUIElementSetAttributeValue(appEl, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
    let appName = NSRunningApplication(processIdentifier: pid)?.localizedName ?? (cgByPID[pid]?.first?["owner"] as? String) ?? ""
    var windowsOut: [[String: Any]] = []
    var items: [AxItem] = []
    var seen = Set<String>()
    var nodeCount = 0
    let maxNodes = 1400
    let maxItems = 260

    func addItem(_ el: AXUIElement, _ role: String, _ text: String, _ winRect: CGRect?) {
        let t = clip(text, 240)
        if t.isEmpty || t == "<AXUIElement>" { return }
        var x = 0.0, y = 0.0, w = 0.0, h = 0.0
        var hasBounds = false
        if let p = axPoint(el, kAXPositionAttribute) {
            x = Double(p.x); y = Double(p.y); hasBounds = true
            if let s = axSize(el, kAXSizeAttribute) { w = Double(s.width); h = Double(s.height) }
        } else if let wr = winRect {
            x = Double(wr.origin.x); y = Double(wr.origin.y); w = Double(wr.width); h = Double(wr.height)
        }
        // Only keep elements actually visible on screen: if a higher-z window
        // from another app covers the element center, drop it (occluded app).
        if hasBounds && w > 0 && h > 0 {
            let cx = x + w / 2, cy = y + h / 2
            for cw in cgStack {
                if cx >= cw.x && cx <= cw.x + cw.w && cy >= cw.y && cy <= cw.y + cw.h {
                    if cw.pid != pid { return }
                    break
                }
            }
        }
        let key = "\(role)|\(t)|\(Int(x/10))|\(Int(y/10))"
        if seen.contains(key) { return }
        seen.insert(key)
        items.append(AxItem(text: t, role: role, x: x, y: y, w: w, h: h, hasBounds: hasBounds))
    }

    func walk(_ el: AXUIElement, _ depth: Int, _ winRect: CGRect?) {
        if depth > 22 || nodeCount >= maxNodes || items.count >= maxItems { return }
        nodeCount += 1
        let role = (axAttr(el, kAXRoleAttribute) as? String) ?? ""
        let title = (axAttr(el, kAXTitleAttribute) as? String) ?? ""
        let desc = (axAttr(el, kAXDescriptionAttribute) as? String) ?? ""
        let placeholder = (axAttr(el, kAXPlaceholderValueAttribute) as? String) ?? ""
        var valueText = ""
        if let v = axAttr(el, kAXValueAttribute) {
            if let s = v as? String {
                valueText = s
            } else if CFGetTypeID(v as CFTypeRef) != AXValueGetTypeID() {
                let s = String(describing: v)
                if !s.hasPrefix("<AX") { valueText = s }
            }
        }
        // Prefer actual value for text-ish roles, otherwise title/description/placeholder.
        var best = valueText
        if best.isEmpty { best = title }
        if best.isEmpty { best = desc }
        if best.isEmpty { best = placeholder }
        if !best.isEmpty && best != role {
            addItem(el, role, best, winRect)
        }
        // A text field/area can have both a value and a title; record title too if distinct.
        if !title.isEmpty && title != best && title != role && (role == "AXButton" || role == "AXLink" || role == "AXRadioButton" || role == "AXMenuItem") {
            addItem(el, role, title, winRect)
        }
        if let children = axAttr(el, kAXChildrenAttribute) as? [AXUIElement] {
            for c in children.prefix(120) {
                if nodeCount >= maxNodes || items.count >= maxItems { break }
                walk(c, depth + 1, winRect)
            }
        }
    }

    if let wins = axAttr(appEl, kAXWindowsAttribute) as? [AXUIElement] {
        for w in wins {
            let title = (axAttr(w, kAXTitleAttribute) as? String) ?? ""
            var rect = CGRect.null
            if let p = axPoint(w, kAXPositionAttribute), let s = axSize(w, kAXSizeAttribute) {
                rect = CGRect(x: p.x, y: p.y, width: s.width, height: s.height)
                windowsOut.append(["title": clip(title, 160), "x": p.x, "y": p.y, "w": s.width, "h": s.height])
            } else {
                windowsOut.append(["title": clip(title, 160)])
            }
            if !rect.isNull && !rectMostlyVisible(rect, pid) { continue }
            walk(w, 1, rect.isNull ? nil : rect)
        }
    }
    // If AX returned almost nothing, note that so callers can fall back to OCR.
    let outApp: [String: Any] = [
        "app": appName,
        "pid": Int(pid),
        "windows": windowsOut,
        "items": items.map { ["text": $0.text, "role": $0.role, "x": $0.x, "y": $0.y, "w": $0.w, "h": $0.h, "has_bounds": $0.hasBounds] as [String: Any] },
    ]
    appsLock.lock()
    appsOut.append(outApp)
    appsLock.unlock()
    group.leave()
    }
}
group.wait()

let screenInfo: [[String: Any]] = NSScreen.screens.map { s in
    let f = s.frame
    return ["x": f.origin.x, "y": mainScreenH - f.origin.y - f.height, "w": f.width, "h": f.height, "main": s == NSScreen.main]
}
let data = try! JSONSerialization.data(withJSONObject: ["screens": screenInfo, "apps": appsOut])
print(String(data: data, encoding: .utf8)!)
