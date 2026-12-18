import Foundation
import CoreGraphics
setbuf(stdout, nil)

// skydim: dim/wake the built-in display without sleeping it so Skydive
// video/AX/computer-use capture keeps working while the screen is dark.

let h = dlopen("/System/Library/PrivateFrameworks/DisplayServices.framework/DisplayServices", RTLD_NOW)
typealias GetB = @convention(c) (CGDirectDisplayID, UnsafeMutablePointer<Float>) -> Int32
typealias SetB = @convention(c) (CGDirectDisplayID, Float) -> Int32

func getBrightness(_ id: CGDirectDisplayID) -> Float? {
    guard let h, let sym = dlsym(h, "DisplayServicesGetBrightness") else { return nil }
    let f = unsafeBitCast(sym, to: GetB.self)
    var b: Float = -1
    return f(id, &b) == 0 ? b : nil
}

func setBrightness(_ id: CGDirectDisplayID, _ v: Float) -> Bool {
    guard let h, let sym = dlsym(h, "DisplayServicesSetBrightness") else { return false }
    let f = unsafeBitCast(sym, to: SetB.self)
    return f(id, max(0, min(1, v))) == 0
}

func json(_ d: [String: Any]) {
    if let data = try? JSONSerialization.data(withJSONObject: d), let s = String(data: data, encoding: .utf8) {
        print(s)
    }
}

let args = CommandLine.arguments
let cmd = args.count > 1 ? args[1].lowercased() : "status"
let did = CGMainDisplayID()
let prevPath = "/Users/stacc/.unreal-agent/.brightness_before_dim"
let home = FileManager.default.homeDirectoryForCurrentUser.path
let prevFile = home + "/.unreal-agent/.brightness_before_dim"

switch cmd {
case "dim":
    let target: Float
    if args.count > 2, let v = Float(args[2]) { target = v } else { target = 0.0 }
    if let cur = getBrightness(did), cur > 0.01 {
        try? String(format: "%.3f", cur).write(toFile: prevFile, atomically: true, encoding: .utf8)
    }
    let ok = setBrightness(did, target)
    json(["ok": ok, "action": "dim", "brightness": Double(getBrightness(did) ?? -1)])
case "wake":
    var target: Float = 0.5
    if args.count > 2, let v = Float(args[2]) {
        target = v
    } else if let s = try? String(contentsOfFile: prevFile, encoding: .utf8), let v = Float(s.trimmingCharacters(in: .whitespacesAndNewlines)) {
        target = v
    }
    let ok = setBrightness(did, target)
    json(["ok": ok, "action": "wake", "brightness": Double(getBrightness(did) ?? -1)])
case "set":
    let v: Float = args.count > 2 ? (Float(args[2]) ?? 0.5) : 0.5
    let ok = setBrightness(did, v)
    json(["ok": ok, "action": "set", "brightness": Double(getBrightness(did) ?? -1)])
default:
    json(["ok": true, "brightness": Double(getBrightness(did) ?? -1), "display": did])
}
