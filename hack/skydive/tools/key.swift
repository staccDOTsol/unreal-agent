import Cocoa
import ApplicationServices
let pid = pid_t(CommandLine.arguments[1])!
let key = CGKeyCode(UInt16(CommandLine.arguments[2])!)
let flagsRaw = UInt64(CommandLine.arguments[3])!
let app = AXUIElementCreateApplication(pid)
AXUIElementSetAttributeValue(app, "AXFrontmost" as CFString, kCFBooleanTrue)
usleep(250000)
let src = CGEventSource(stateID: .hidSystemState)
let flags = CGEventFlags(rawValue: flagsRaw)
let kd = CGEvent(keyboardEventSource: src, virtualKey: key, keyDown: true)!; kd.flags = flags; kd.post(tap: .cghidEventTap); usleep(50000)
let ku = CGEvent(keyboardEventSource: src, virtualKey: key, keyDown: false)!; ku.flags = flags; ku.post(tap: .cghidEventTap)
print("key", key, flagsRaw)
