import Cocoa
import ApplicationServices
let pid = pid_t(CommandLine.arguments[1])!
let want = CommandLine.arguments[2]
let app = AXUIElementCreateApplication(pid)
AXUIElementSetAttributeValue(app, "AXFrontmost" as CFString, kCFBooleanTrue)
usleep(200000)
func attr(_ el: AXUIElement, _ key: String) -> Any? { var v: CFTypeRef?; return AXUIElementCopyAttributeValue(el, key as CFString, &v) == .success ? v : nil }
func kids(_ el: AXUIElement) -> [AXUIElement] { attr(el, kAXChildrenAttribute) as? [AXUIElement] ?? [] }
var found: AXUIElement?
func walk(_ el: AXUIElement, _ d: Int) {
    if d > 14 || found != nil { return }
    if (attr(el, kAXRoleAttribute) as? String) == "AXButton" {
        let t = (attr(el, kAXDescriptionAttribute) as? String) ?? (attr(el, kAXTitleAttribute) as? String) ?? ""
        if t.contains(want) { found = el; return }
    }
    for k in kids(el) { walk(k, d+1) }
}
if let wins = attr(app, kAXWindowsAttribute) as? [AXUIElement] { for w in wins { walk(w, 0) } }
if let b = found { print("press", want, AXUIElementPerformAction(b, kAXPressAction as CFString).rawValue) } else { print("not found") }
