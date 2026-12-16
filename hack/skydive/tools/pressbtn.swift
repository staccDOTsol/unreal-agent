import Cocoa
import ApplicationServices
let pid = pid_t(CommandLine.arguments[1])!
let idx = Int(CommandLine.arguments[2])!
let app = AXUIElementCreateApplication(pid)
AXUIElementSetMessagingTimeout(app, 4)
func attr(_ el: AXUIElement, _ key: String) -> Any? { var v: CFTypeRef?; return AXUIElementCopyAttributeValue(el, key as CFString, &v) == .success ? v : nil }
func kids(_ el: AXUIElement) -> [AXUIElement] { attr(el, kAXChildrenAttribute) as? [AXUIElement] ?? [] }
var found: [AXUIElement] = []
func walk(_ el: AXUIElement, _ d: Int) {
    if d > 12 { return }
    if (attr(el, kAXRoleAttribute) as? String) == "AXButton", ((attr(el, kAXDescriptionAttribute) as? String) ?? "") == "Expand voice input" { found.append(el) }
    for k in kids(el) { walk(k, d+1) }
}
if let wins = attr(app, kAXWindowsAttribute) as? [AXUIElement] { for w in wins { walk(w, 0) } }
print("found", found.count)
if idx < found.count {
    print("value", attr(found[idx], kAXValueAttribute) ?? "nil")
    print("press", AXUIElementPerformAction(found[idx], kAXPressAction as CFString).rawValue)
}
