import Cocoa
import ApplicationServices
let pid = pid_t(CommandLine.arguments[1])!
let text = CommandLine.arguments[2]
let app = AXUIElementCreateApplication(pid)
AXUIElementSetMessagingTimeout(app, 5)
NSRunningApplication(processIdentifier: pid)?.activate(options: [.activateAllWindows])
AXUIElementSetAttributeValue(app, "AXFrontmost" as CFString, kCFBooleanTrue)
usleep(400000)
func attr(_ el: AXUIElement, _ key: String) -> Any? { var v: CFTypeRef?; return AXUIElementCopyAttributeValue(el, key as CFString, &v) == .success ? v : nil }
func kids(_ el: AXUIElement) -> [AXUIElement] { attr(el, kAXChildrenAttribute) as? [AXUIElement] ?? [] }
func find(_ el: AXUIElement, _ pred: (AXUIElement) -> Bool, _ depth: Int = 0) -> AXUIElement? {
    if pred(el) { return el }
    if depth > 14 { return nil }
    for k in kids(el) { if let hit = find(k, pred, depth + 1) { return hit } }
    return nil
}
guard let wins = attr(app, kAXWindowsAttribute) as? [AXUIElement] else { exit(1) }
var area: AXUIElement?
for w in wins { if area == nil { area = find(w, { (attr($0, kAXRoleAttribute) as? String) == "AXTextArea" && (attr($0, kAXDescriptionAttribute) as? String) == "Instructions" }) } }
guard let a = area else { print("no area"); exit(1) }
AXUIElementSetAttributeValue(a, kAXFocusedAttribute as CFString, kCFBooleanTrue)
usleep(200000)
let src = CGEventSource(stateID: .hidSystemState)
// cmd+a delete
for (code, flags) in [(CGKeyCode(0), CGEventFlags.maskCommand), (CGKeyCode(51), CGEventFlags())] {
    let kd = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: true)!; kd.flags = flags; kd.post(tap: .cghidEventTap); usleep(40000)
    let ku = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: false)!; ku.flags = flags; ku.post(tap: .cghidEventTap); usleep(40000)
}
let kd = CGEvent(keyboardEventSource: src, virtualKey: 0, keyDown: true)!
kd.keyboardSetUnicodeString(stringLength: text.utf16.count, unicodeString: Array(text.utf16))
kd.post(tap: .cghidEventTap); usleep(100000)
let ku = CGEvent(keyboardEventSource: src, virtualKey: 0, keyDown: false)!; ku.post(tap: .cghidEventTap); usleep(200000)
print("value:", attr(a, kAXValueAttribute) ?? "nil")
