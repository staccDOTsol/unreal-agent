import Cocoa
import ApplicationServices
import Foundation

setbuf(stdout, nil)

// skydive-local computer control: direct CGEvent mouse/keyboard fallback when
// the Skydive WebRTC data channel is down/unfocused. Picture coordinates are
// top-left normalized to picW x picH, mapped to the main display's point box.

func fail(_ msg: String) -> Never {
    let d: [String: Any] = ["ok": false, "error": msg]
    if let data = try? JSONSerialization.data(withJSONObject: d), let s = String(data: data, encoding: .utf8) { print(s) }
    exit(1)
}

func success(_ d: [String: Any]) {
    if let data = try? JSONSerialization.data(withJSONObject: d), let s = String(data: data, encoding: .utf8) { print(s) }
}

let args = CommandLine.arguments
guard args.count >= 2 else { fail("usage: skyctl <info|click|move|drag|scroll|type|key|hotkey> ...") }
let cmd = args[1].lowercased()
let screen = NSScreen.main?.frame ?? CGRect(x: 0, y: 0, width: 1728, height: 1117)
let src = CGEventSource(stateID: .hidSystemState)

func toScreen(_ px: Double, _ py: Double, _ pw: Double, _ ph: Double) -> CGPoint {
    let sx = screen.minX + (pw > 0 ? px / pw : 0) * screen.width
    let sy = screen.maxY - (ph > 0 ? py / ph : 0) * screen.height
    return CGPoint(x: sx, y: sy)
}

func postMouse(_ type: CGEventType, _ pt: CGPoint, _ button: String, _ count: Int64 = 1) {
    let e = CGEvent(mouseEventSource: src, mouseType: type, mouseCursorPosition: pt, mouseButton: button == "right" ? .right : (button == "middle" ? .center : .left))!
    if count > 1 { e.setIntegerValueField(.mouseEventClickState, value: count) }
    e.post(tap: .cghidEventTap)
}

func keyCode(for key: String) -> CGKeyCode? {
    let k = key.lowercased()
    let map: [String: CGKeyCode] = [
        "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9,
        "b": 11, "q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19,
        "3": 20, "4": 21, "6": 22, "5": 23, "=": 24, "9": 25, "7": 26, "-": 27, "8": 28,
        "0": 29, "]": 30, "o": 31, "u": 32, "[": 33, "i": 34, "p": 35, "return": 36, "enter": 36,
        "l": 37, "j": 38, "'": 39, "k": 40, ";": 41, "\\": 42, ",": 43, "/": 44, "n": 45,
        "m": 46, ".": 47, "tab": 48, "space": 49, "`": 50, "delete": 51, "backspace": 51,
        "escape": 53, "esc": 53, "home": 115, "end": 119, "pageup": 116, "pagedown": 121,
        "forwarddelete": 117, "left": 123, "right": 124, "down": 125, "up": 126,
        "f1": 122, "f2": 120, "f3": 99, "f4": 118, "f5": 96, "f6": 97, "f7": 98,
        "f8": 100, "f9": 101, "f10": 109, "f11": 103, "f12": 111,
    ]
    return map[k]
}

func modifierMask(_ parts: [String]) -> (CGEventFlags, [String]) {
    var flags: CGEventFlags = []
    var rest: [String] = []
    for p in parts {
        switch p.lowercased() {
        case "cmd", "command", "⌘": flags.insert(.maskCommand)
        case "shift", "⇧": flags.insert(.maskShift)
        case "opt", "option", "alt", "⌥": flags.insert(.maskAlternate)
        case "ctrl", "control", "⌃": flags.insert(.maskControl)
        case "fn": flags.insert(.maskSecondaryFn)
        default: rest.append(p)
        }
    }
    return (flags, rest)
}

func pressKey(_ key: String, flags: CGEventFlags = []) {
    guard let code = keyCode(for: key) else { fail("unknown key \(key)") }
    let kd = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: true)!
    kd.flags = flags
    kd.post(tap: .cghidEventTap)
    usleep(35000)
    let ku = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: false)!
    ku.flags = flags
    ku.post(tap: .cghidEventTap)
    usleep(25000)
}

func typeText(_ text: String) {
    let chars = Array(text.utf16)
    var i = 0
    while i < chars.count {
        if chars[i] == 10 || chars[i] == 13 {
            pressKey("return")
            i += 1
            continue
        }
        let n = min(16, chars.count - i)
        let chunk = Array(chars[i..<(i+n)])
        let kd = CGEvent(keyboardEventSource: src, virtualKey: 0, keyDown: true)!
        kd.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
        kd.post(tap: .cghidEventTap)
        usleep(12000)
        let ku = CGEvent(keyboardEventSource: src, virtualKey: 0, keyDown: false)!
        ku.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
        ku.post(tap: .cghidEventTap)
        usleep(12000)
        i += n
    }
}

func numArg(_ idx: Int, _ def: Double) -> Double {
    guard args.count > idx, let v = Double(args[idx]) else { return def }
    return v
}

switch cmd {
case "info":
    let mouse = NSEvent.mouseLocation
    success(["ok": true, "action": "info", "axTrusted": AXIsProcessTrusted(), "postEventAccess": CGPreflightPostEventAccess(),
             "screen": ["w": screen.width, "h": screen.height, "x": screen.minX, "y": screen.minY],
             "mouse": ["x": mouse.x, "y": mouse.y]])
case "click":
    let pt = toScreen(numArg(2, screen.width/2), numArg(3, screen.height/2), numArg(4, screen.width), numArg(5, screen.height))
    let button = args.count > 6 ? args[6].lowercased() : "left"
    let count = max(1, Int(numArg(7, 1)))
    postMouse(.mouseMoved, pt, button)
    usleep(25000)
    let down: CGEventType = button == "right" ? .rightMouseDown : (button == "middle" ? .otherMouseDown : .leftMouseDown)
    let up: CGEventType = button == "right" ? .rightMouseUp : (button == "middle" ? .otherMouseUp : .leftMouseUp)
    for i in 1...count {
        postMouse(down, pt, button, Int64(i))
        usleep(30000)
        postMouse(up, pt, button, Int64(i))
        usleep(45000)
    }
    success(["ok": true, "action": "click", "x": pt.x, "y": pt.y, "button": button, "count": count])
case "move":
    let pt = toScreen(numArg(2, screen.width/2), numArg(3, screen.height/2), numArg(4, screen.width), numArg(5, screen.height))
    postMouse(.mouseMoved, pt, "left")
    success(["ok": true, "action": "move", "x": pt.x, "y": pt.y])
case "moverel":
    let cur = NSEvent.mouseLocation
    let pt = CGPoint(x: cur.x + numArg(2, 0), y: cur.y - numArg(3, 0))
    postMouse(.mouseMoved, pt, "left")
    success(["ok": true, "action": "moverel", "x": pt.x, "y": pt.y])
case "drag":
    let from = toScreen(numArg(2, 0), numArg(3, 0), numArg(6, screen.width), numArg(7, screen.height))
    let to = toScreen(numArg(4, 0), numArg(5, 0), numArg(6, screen.width), numArg(7, screen.height))
    let button = args.count > 8 ? args[8].lowercased() : "left"
    let down: CGEventType = button == "right" ? .rightMouseDown : (button == "middle" ? .otherMouseDown : .leftMouseDown)
    let dragType: CGEventType = button == "right" ? .rightMouseDragged : (button == "middle" ? .otherMouseDragged : .leftMouseDragged)
    let up: CGEventType = button == "right" ? .rightMouseUp : (button == "middle" ? .otherMouseUp : .leftMouseUp)
    postMouse(.mouseMoved, from, button)
    usleep(30000)
    postMouse(down, from, button)
    usleep(40000)
    let steps = 12
    for i in 1...steps {
        let t = Double(i) / Double(steps)
        let p = CGPoint(x: from.x + (to.x - from.x) * t, y: from.y + (to.y - from.y) * t)
        postMouse(dragType, p, button)
        usleep(15000)
    }
    postMouse(up, to, button)
    success(["ok": true, "action": "drag", "from": [from.x, from.y], "to": [to.x, to.y]])
case "scroll":
    let dy = Int32(numArg(2, 0))
    let dx = Int32(numArg(3, 0))
    if let e = CGEvent(scrollWheelEvent2Source: src, units: .pixel, wheelCount: 2, wheel1: dy, wheel2: dx, wheel3: 0) {
        e.post(tap: .cghidEventTap)
    }
    success(["ok": true, "action": "scroll", "dy": dy, "dx": dx])
case "type":
    let text = args.dropFirst(2).joined(separator: " ")
    typeText(text)
    success(["ok": true, "action": "type", "chars": text.count])
case "key":
    guard args.count >= 3 else { fail("key missing") }
    let key = args[2]
    if key.count == 1, keyCode(for: key) == nil {
        typeText(key)
        success(["ok": true, "action": "key", "key": key])
    } else {
        pressKey(key)
        success(["ok": true, "action": "key", "key": key])
    }
case "hotkey":
    guard args.count >= 3 else { fail("hotkey missing") }
    let raw = args[2].lowercased()
    let parts = raw.replacingOccurrences(of: " ", with: "").split(separator: "+").map(String.init)
    let (flags, rest) = modifierMask(parts)
    if let key = rest.last, keyCode(for: key) != nil {
        pressKey(key, flags: flags)
        success(["ok": true, "action": "hotkey", "name": raw])
    } else {
        let symbolic: [String: (CGEventFlags, String)] = [
            "spotlight": (.maskCommand, "space"),
            "mission_control": (.maskControl, "up"),
            "show_desktop": ([.maskSecondaryFn], "f11"),
            "screenshot": ([.maskCommand, .maskShift], "3"),
            "screenshot_to_clipboard": ([.maskCommand, .maskShift, .maskControl], "3"),
            "screenshot_region": ([.maskCommand, .maskShift], "4"),
        ]
        if let (f, key) = symbolic[raw] {
            pressKey(key, flags: f)
            success(["ok": true, "action": "hotkey", "name": raw])
        } else {
            fail("unknown hotkey \(raw)")
        }
    }
default:
    fail("unknown command \(cmd)")
}
